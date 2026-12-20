// Copyright 2026 Google, LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

// Targeted single-shot escalation. When shots.describe_escalation is "flagged",
// shots marked near_black or needs_closer_look by Pass 2 are re-examined as
// individual video intervals against the segment clip URI when available (or
// the analyzed proxy GCS URI otherwise), with fail-open handling.

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"google.golang.org/genai"
)

const (
	defaultDescribeEscalationMaxPerSegment = 5
	defaultDescribeEscalationFPS           = 4.0
	maxDescribeEscalationFPS               = 24.0

	defaultShotVideoEdgeInsetMs int64 = 80
	minShotVideoInsetSpanMs     int64 = 50
)

type shotEscalationOptions struct {
	seq                 int
	mode                string
	videoURI            string
	videoOriginMs       int64
	videoMaxEndOffsetMs int64
	maxPerSegment       int
	fps                 float64
	stats               *shotDescStats
	generate            func([]*genai.Part) (string, error)
}

// shotVideoSource returns the GCS URI, physical time origin (media ms at t=0),
// and optional end offset bound for single-shot video requests. Call it after
// useClip and before trimClipLeadIn so originMs reflects the clip's physical
// start rather than the trimmed segment start.
func shotVideoSource(req *common.GenerateContentConfig, fallbackURI string) (uri string, originMs, maxEndOffsetMs int64) {
	if req != nil && req.FileURI != "" {
		return req.FileURI, req.TimeOriginMs, req.EndOffsetMs
	}
	return fallbackURI, 0, 0
}

// shotVideoInterval maps a shot's absolute media interval [startMs, endMs] into
// offsets relative to originMs, clamped to [0, maxEndOffsetMs] when
// maxEndOffsetMs > 0, and insets each edge slightly (up to 80 ms or duration/8)
// when enough span remains to avoid bleeding frames from neighboring cuts.
func shotVideoInterval(startMs, endMs, originMs, maxEndOffsetMs int64) (startOffset, endOffset time.Duration, ok bool) {
	relStart := max(int64(0), startMs-originMs)
	relEnd := endMs - originMs
	if maxEndOffsetMs > 0 && relEnd > maxEndOffsetMs {
		relEnd = maxEndOffsetMs
	}
	if relEnd <= relStart {
		return 0, 0, false
	}
	durMs := relEnd - relStart
	insetMs := min(defaultShotVideoEdgeInsetMs, durMs/8)
	if durMs > minShotVideoInsetSpanMs+2*insetMs {
		relStart += insetMs
		relEnd -= insetMs
	}
	return time.Duration(relStart) * time.Millisecond, time.Duration(relEnd) * time.Millisecond, true
}

func describeEscalationMaxPerSegment(n int) int {
	if n <= 0 {
		return defaultDescribeEscalationMaxPerSegment
	}
	return n
}

func describeEscalationFPS(fps float64) float64 {
	if fps <= 0 {
		return defaultDescribeEscalationFPS
	}
	if fps > maxDescribeEscalationFPS {
		return maxDescribeEscalationFPS
	}
	return fps
}

// selectShotsForEscalation returns positions in desc.Shots eligible for
// escalation (NearBlack or NeedsCloserLook, with a valid structural span),
// ordered by NearBlack first, then NeedsCloserLook, then shortest duration,
// then ascending Index, capped at maxPerSegment.
func selectShotsForEscalation(desc *SegmentShotDescriptions, structByIdx map[int]Shot, maxPerSegment int) []int {
	if desc == nil || len(desc.Shots) == 0 || maxPerSegment <= 0 {
		return nil
	}
	type candidate struct {
		pos             int
		index           int
		nearBlack       bool
		needsCloserLook bool
		durMs           int64
	}
	var cands []candidate
	for i, d := range desc.Shots {
		if !d.NearBlack && !d.NeedsCloserLook {
			continue
		}
		sh, ok := structByIdx[d.Index]
		if !ok || sh.EndMs <= sh.StartMs {
			continue
		}
		cands = append(cands, candidate{
			pos:             i,
			index:           d.Index,
			nearBlack:       d.NearBlack,
			needsCloserLook: d.NeedsCloserLook,
			durMs:           sh.EndMs - sh.StartMs,
		})
	}
	sort.Slice(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.nearBlack != b.nearBlack {
			return a.nearBlack
		}
		if a.needsCloserLook != b.needsCloserLook {
			return a.needsCloserLook
		}
		if a.durMs != b.durMs {
			return a.durMs < b.durMs
		}
		return a.index < b.index
	})
	if len(cands) > maxPerSegment {
		cands = cands[:maxPerSegment]
	}
	out := make([]int, len(cands))
	for i, c := range cands {
		out[i] = c.pos
	}
	return out
}

func buildSingleShotEscalationParts(seq int, sh Shot, prior ShotDescription, videoURI string, startOff, endOff time.Duration, escalationFPS float64) []*genai.Part {
	startS := float64(sh.StartMs) / 1000.0
	endS := float64(sh.EndMs) / 1000.0
	durMs := sh.EndMs - sh.StartMs
	durS := float64(durMs) / 1000.0

	var b strings.Builder
	fmt.Fprintf(&b, "Re-examine single shot %d of segment %d (media time %.2f-%.2f s, duration %.2f s) using the attached video clip.\n",
		sh.Index, seq, startS, endS, durS)
	if prev := strings.TrimSpace(prior.Description); prev != "" {
		fmt.Fprintf(&b, "Prior still-frame draft (replace or refine based on what the video clip actually shows): %s\n", prev)
	}
	if prior.NearBlack {
		b.WriteString("Note: the extracted still frames were near-black. Inspect closely for very dark visuals, fades, or faint text, and listen closely to the audio/SFX (such as footsteps, impacts, ambient cues, music, or voices).\n")
	}
	fmt.Fprintf(&b, "\nReturn a single JSON object describing ONLY shot %d:\n", sh.Index)
	fmt.Fprintf(&b, "- index: %d.\n", sh.Index)
	b.WriteString("- description: one or two concise, concrete sentences grounded in what is seen and heard in this shot.\n")
	b.WriteString("- people: visible people in this shot. Strict names rule: use a proper name (person, character, creature, or franchise) ONLY if shown on screen or spoken in this shot; otherwise describe visually by role, kind, and appearance (e.g. \"a giant reptilian monster\"). Keep inferred names in `inferred_names` only, never in `description` or `people`.\n")
	b.WriteString("- shot_size, camera_angle, camera_movement: choose from the schema's allowed MovieLabs Creative Vocabulary values, or null if none fits.\n")
	b.WriteString("- on_screen_text: verbatim text visible in this shot, or an empty string.\n")
	b.WriteString("- inferred_names: names known from background context that are NOT shown on screen or spoken in this shot. Never put them in `description` or `people`.\n")
	b.WriteString("- same_shot_as_previous: true only if this shot continues the previous shot without a real cut; always false for shot 1.\n")
	b.WriteString("- missed_transitions: any cut, dissolve, fade, or wipe INSIDE this shot, with `offset_s` in seconds (media time matching the interval above), `type` (CUT, DISSOLVE, FADE, WIPE, or OTHER), and optional `note`; empty array if none.\n")

	vm := &genai.VideoMetadata{
		StartOffset: startOff,
		EndOffset:   endOff,
		// Apply the requested FPS to all escalated shots, including sub-second
		// clips, so short shots are sampled densely instead of falling back to
		// the default 1 FPS rate.
		FPS: genai.Ptr(escalationFPS),
	}
	return []*genai.Part{
		genai.NewPartFromText(b.String()),
		{
			FileData: &genai.FileData{
				FileURI:  videoURI,
				MIMEType: common.GENAI_INPUT_FILE_TYPE,
			},
			VideoMetadata: vm,
		},
	}
}

// escalateFlaggedShots re-runs up to maxPerSegment flagged shots from desc as
// targeted single-shot video requests when opts.mode is "flagged". It is
// fail-open: errors or invalid JSON leave Pass 2's description intact and
// increment stats.escalationErr.
func escalateFlaggedShots(desc *SegmentShotDescriptions, segShots *SegmentShots, opts shotEscalationOptions) {
	if opts.mode != describeEscalationFlagged || desc == nil || segShots == nil || len(desc.Shots) == 0 || opts.videoURI == "" || opts.generate == nil {
		return
	}
	structByIdx := make(map[int]Shot, len(segShots.Shots))
	for _, sh := range segShots.Shots {
		if sh.EndMs > sh.StartMs {
			structByIdx[sh.Index] = sh
		}
	}
	maxPerSeg := describeEscalationMaxPerSegment(opts.maxPerSegment)
	fps := describeEscalationFPS(opts.fps)
	positions := selectShotsForEscalation(desc, structByIdx, maxPerSeg)

	for _, pos := range positions {
		prior := desc.Shots[pos]
		sh := structByIdx[prior.Index]
		startOff, endOff, ok := shotVideoInterval(sh.StartMs, sh.EndMs, opts.videoOriginMs, opts.videoMaxEndOffsetMs)
		if !ok {
			log.Printf("Warning: segment %d shot %d escalation interval [%d, %d] ms is outside video source (origin=%d ms, maxEnd=%d ms); keeping prior description",
				opts.seq, prior.Index, sh.StartMs, sh.EndMs, opts.videoOriginMs, opts.videoMaxEndOffsetMs)
			continue
		}
		parts := buildSingleShotEscalationParts(opts.seq, sh, prior, opts.videoURI, startOff, endOff, fps)

		raw, err := opts.generate(parts)
		if err != nil {
			log.Printf("Warning: segment %d shot %d escalation failed (%v); keeping prior description", opts.seq, prior.Index, err)
			opts.stats.incEscalationErr()
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if !strings.HasPrefix(trimmed, "{") {
			log.Printf("Warning: segment %d shot %d escalation returned non-object JSON; keeping prior description", opts.seq, prior.Index)
			opts.stats.incEscalationErr()
			continue
		}
		var updated ShotDescription
		if err := json.Unmarshal([]byte(trimmed), &updated); err != nil {
			log.Printf("Warning: segment %d shot %d escalation returned invalid JSON (%v); keeping prior description", opts.seq, prior.Index, err)
			opts.stats.incEscalationErr()
			continue
		}
		rejected := sanitizeShotDescription(&updated, 0)
		opts.stats.addRejectedGrammar(rejected)
		updated.Index = prior.Index
		updated.NearBlack = prior.NearBlack
		updated.NeedsCloserLook = false
		desc.Shots[pos] = updated
		opts.stats.incEscalated()
	}
}
