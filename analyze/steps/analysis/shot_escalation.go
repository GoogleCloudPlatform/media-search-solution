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
// individual video intervals against the analyzed proxy GCS URI (fail-open).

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
	minEscalationFPSDurationMs             = 1000
)

type shotEscalationOptions struct {
	seq           int
	mode          string
	videoURI      string
	maxPerSegment int
	fps           float64
	stats         *shotDescStats
	generate      func([]*genai.Part) (string, error)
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

func buildSingleShotEscalationParts(seq int, sh Shot, prior ShotDescription, videoURI string, escalationFPS float64) []*genai.Part {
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
	b.WriteString("- people: visible people in this shot. Strict names rule: use a name ONLY if shown on screen or spoken in this shot; otherwise describe by role and appearance. Never put inferred names in `description` or `people`.\n")
	b.WriteString("- shot_size, camera_angle, camera_movement: choose from the schema's allowed MovieLabs Creative Vocabulary values, or null if none fits.\n")
	b.WriteString("- on_screen_text: verbatim text visible in this shot, or an empty string.\n")
	b.WriteString("- inferred_names: names known from background context that are NOT shown on screen or spoken in this shot. Never put them in `description` or `people`.\n")
	b.WriteString("- same_shot_as_previous: true only if this shot continues the previous shot without a real cut; always false for shot 1.\n")
	b.WriteString("- missed_transitions: any cut, dissolve, fade, or wipe INSIDE this shot, with `offset_s` in seconds (media time matching the interval above), `type` (CUT, DISSOLVE, FADE, WIPE, or OTHER), and optional `note`; empty array if none.\n")

	vm := &genai.VideoMetadata{
		StartOffset: time.Duration(sh.StartMs) * time.Millisecond,
		EndOffset:   time.Duration(sh.EndMs) * time.Millisecond,
	}
	// Leave FPS unset on sub-second shots: setting an explicit FPS causes
	// sub-second clips to sample every frame.
	if durMs >= minEscalationFPSDurationMs {
		vm.FPS = genai.Ptr(escalationFPS)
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
		parts := buildSingleShotEscalationParts(opts.seq, sh, prior, opts.videoURI, fps)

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
