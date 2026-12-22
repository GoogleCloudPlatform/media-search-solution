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
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/genai"
)

const (
	defaultDescribeEscalationMaxPerSegment = 5
	defaultDescribeEscalationFPS           = 4.0
	maxDescribeEscalationFPS               = 24.0

	defaultShotVideoEdgeInsetMs int64 = 80
	minShotVideoInsetSpanMs     int64 = 50

	maxPerShotScriptRunes = 1200
	maxPriorShotRunes     = 240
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

type singleShotVideoPrompt struct {
	seq             int
	sh              Shot
	videoURI        string
	startOff        time.Duration
	endOff          time.Duration
	fps             float64
	priorDraft      *ShotDescription
	segmentScript   string
	prevShotSummary string
	spokenExcerpt   string
	hasPrevShot     bool
}

func parseSingleShotDescription(raw string, expectedIndex int) (ShotDescription, int, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return ShotDescription{}, 0, fmt.Errorf("non-object JSON")
	}
	var d ShotDescription
	if err := json.Unmarshal([]byte(trimmed), &d); err != nil {
		return ShotDescription{}, 0, err
	}
	rejected := sanitizeShotDescription(&d, 0)
	d.Index = expectedIndex
	return d, rejected, nil
}

func buildSingleShotVideoParts(p singleShotVideoPrompt) []*genai.Part {
	startS := float64(p.sh.StartMs) / 1000.0
	endS := float64(p.sh.EndMs) / 1000.0
	durS := float64(max(int64(0), p.sh.EndMs-p.sh.StartMs)) / 1000.0

	var b strings.Builder
	if p.priorDraft != nil {
		fmt.Fprintf(&b, "Re-examine single shot %d of segment %d (media time %.2f-%.2f s, duration %.2f s) using the attached video clip.\n",
			p.sh.Index, p.seq, startS, endS, durS)
		if prev := strings.TrimSpace(p.priorDraft.Description); prev != "" {
			fmt.Fprintf(&b, "Prior still-frame draft (replace or refine based on what the video clip actually shows): %s\n", prev)
		}
		if p.priorDraft.NearBlack {
			b.WriteString("Note: the extracted still frames were near-black. Inspect closely for very dark visuals, fades, or faint text, and listen closely to the audio/SFX (such as footsteps, impacts, ambient cues, music, or voices).\n")
		}
	} else {
		fmt.Fprintf(&b, "Describe single shot %d of segment %d (media time %.2f-%.2f s, duration %.2f s) using the attached video clip.\n",
			p.sh.Index, p.seq, startS, endS, durS)
		if script := strings.TrimSpace(p.segmentScript); script != "" {
			fmt.Fprintf(&b, "Segment script (background context only; do not invent visuals not in this clip): %s\n",
				truncateRunes(script, maxPerShotScriptRunes))
		}
		if p.hasPrevShot {
			if prev := strings.TrimSpace(p.prevShotSummary); prev != "" {
				fmt.Fprintf(&b, "Previous shot (for continuity and same_shot_as_previous only): %s\n", prev)
			}
		}
		if spoken := strings.TrimSpace(p.spokenExcerpt); spoken != "" {
			fmt.Fprintf(&b, "Spoken excerpt overlapping this shot: %q\n", spoken)
		}
	}
	fmt.Fprintf(&b, "\nReturn a single JSON object describing ONLY shot %d:\n", p.sh.Index)
	fmt.Fprintf(&b, "- index: %d.\n", p.sh.Index)
	b.WriteString("- description: one or two concise, concrete sentences grounded in what is seen and heard in this shot.\n")
	b.WriteString("- people: visible people in this shot. Strict names rule: use a proper name (person, character, creature, or franchise) ONLY if shown on screen or spoken in this shot; otherwise describe visually by role, kind, and appearance (e.g. \"a giant reptilian monster\"). Keep inferred names in `inferred_names` only, never in `description` or `people`.\n")
	b.WriteString("- shot_size, camera_angle, camera_movement: choose from the schema's allowed MovieLabs Creative Vocabulary values, or null if none fits.\n")
	b.WriteString("- on_screen_text: verbatim text visible in this shot, or an empty string.\n")
	b.WriteString("- inferred_names: names known from background context that are NOT shown on screen or spoken in this shot. Never put them in `description` or `people`.\n")
	if p.priorDraft != nil && !p.hasPrevShot {
		b.WriteString("- same_shot_as_previous: no prior shot context is attached; the caller preserves Pass 2's value.\n")
	} else if p.priorDraft == nil && (p.sh.Index == 1 || !p.hasPrevShot) {
		b.WriteString("- same_shot_as_previous: must be false for this shot (no prior shot context or shot 1).\n")
	} else {
		b.WriteString("- same_shot_as_previous: true only if this shot continues the previous shot without a real cut; always false for shot 1.\n")
	}
	b.WriteString("- missed_transitions: any cut, dissolve, fade, or wipe INSIDE this shot, with `offset_s` in seconds (media time matching the interval above), `type` (CUT, DISSOLVE, FADE, WIPE, or OTHER), and optional `note`; empty array if none.\n")

	vm := &genai.VideoMetadata{
		StartOffset: p.startOff,
		EndOffset:   p.endOff,
		// Apply the requested FPS to all single-shot video requests, including
		// sub-second clips, so short shots are sampled densely instead of
		// falling back to the default 1 FPS rate.
		FPS: genai.Ptr(p.fps),
	}
	return []*genai.Part{
		genai.NewPartFromText(b.String()),
		{
			FileData: &genai.FileData{
				FileURI:  p.videoURI,
				MIMEType: common.GENAI_INPUT_FILE_TYPE,
			},
			VideoMetadata: vm,
		},
	}
}

func shouldEscalateFlaggedShots(descMode string, shotsCfg cloud.Shots, desc *SegmentShotDescriptions) bool {
	if descMode != describeModeFrames || desc == nil {
		return false
	}
	escalationMode, _ := normalizeDescribeEscalation(shotsCfg.DescribeEscalation)
	return escalationMode == describeEscalationFlagged
}

// escalateFlaggedShots re-runs up to maxPerSegment flagged shots from desc as
// targeted single-shot video requests when opts.mode is "flagged". It is
// fail-open: errors or invalid JSON leave Pass 2's description intact and
// increment stats.escalationErr. Because escalation does not pass a prior-shot
// summary, Pass 2's same_shot_as_previous value is preserved.
func escalateFlaggedShots(ctx context.Context, desc *SegmentShotDescriptions, segShots *SegmentShots, opts shotEscalationOptions) {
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
		if ctx != nil && ctx.Err() != nil {
			log.Printf("Warning: segment %d shot escalation stopped: %v", opts.seq, ctx.Err())
			break
		}
		prior := desc.Shots[pos]
		sh := structByIdx[prior.Index]
		startOff, endOff, ok := shotVideoInterval(sh.StartMs, sh.EndMs, opts.videoOriginMs, opts.videoMaxEndOffsetMs)
		if !ok {
			log.Printf("Warning: segment %d shot %d escalation interval [%d, %d] ms is outside video source (origin=%d ms, maxEnd=%d ms); keeping prior description",
				opts.seq, prior.Index, sh.StartMs, sh.EndMs, opts.videoOriginMs, opts.videoMaxEndOffsetMs)
			continue
		}
		priorCopy := prior
		parts := buildSingleShotVideoParts(singleShotVideoPrompt{
			seq:        opts.seq,
			sh:         sh,
			videoURI:   opts.videoURI,
			startOff:   startOff,
			endOff:     endOff,
			fps:        fps,
			priorDraft: &priorCopy,
		})

		raw, err := opts.generate(parts)
		if err != nil {
			log.Printf("Warning: segment %d shot %d escalation failed (%v); keeping prior description", opts.seq, prior.Index, err)
			opts.stats.incEscalationErr()
			continue
		}
		updated, rejected, err := parseSingleShotDescription(raw, prior.Index)
		if err != nil {
			log.Printf("Warning: segment %d shot %d escalation returned invalid JSON (%v); keeping prior description", opts.seq, prior.Index, err)
			opts.stats.incEscalationErr()
			continue
		}
		opts.stats.addRejectedGrammar(rejected)
		updated.NearBlack = prior.NearBlack
		updated.NeedsCloserLook = false
		updated.SameShotAsPrevious = prior.SameShotAsPrevious
		desc.Shots[pos] = updated
		opts.stats.incEscalated()
	}
}

type videoPerShotOptions struct {
	seq                 int
	originMs            int64
	videoURI            string
	videoOriginMs       int64
	videoMaxEndOffsetMs int64
	segmentScript       string
	utts                []Utterance
	fps                 float64
	concurrency         int
	stats               *shotDescStats
	generate            func([]*genai.Part) (string, error)
}

// describeSegmentShotsVideoPerShot describes each shot via its own short
// video+audio request using the segment clip, edge inset, and configured FPS.
// When concurrency <= 1 it runs sequentially, threading each succeeded shot's
// 1-line summary into the next shot for continuity and same_shot_as_previous.
// When concurrency > 1 it runs a bounded worker pool without prior-shot context
// and forces same_shot_as_previous to false. Individual shot failures are
// logged and skipped (fail-open); returns nil if no shots succeed.
func describeSegmentShotsVideoPerShot(ctx context.Context, shots []Shot, opts videoPerShotOptions) *SegmentShotDescriptions {
	if len(shots) == 0 || opts.videoURI == "" || opts.generate == nil {
		return nil
	}
	fps := describeEscalationFPS(opts.fps)
	results := make([]ShotDescription, len(shots))
	okFlags := make([]bool, len(shots))

	describeOne := func(sh Shot, prevSummary string, hasPrev bool) (ShotDescription, bool) {
		startOff, endOff, ok := shotVideoInterval(sh.StartMs, sh.EndMs, opts.videoOriginMs, opts.videoMaxEndOffsetMs)
		if !ok {
			log.Printf("Warning: segment %d shot %d interval [%d, %d] ms is outside video source (origin=%d ms, maxEnd=%d ms); skipping shot",
				opts.seq, sh.Index, sh.StartMs, sh.EndMs, opts.videoOriginMs, opts.videoMaxEndOffsetMs)
			opts.stats.incShotErr()
			return ShotDescription{}, false
		}
		parts := buildSingleShotVideoParts(singleShotVideoPrompt{
			seq:             opts.seq,
			sh:              sh,
			videoURI:        opts.videoURI,
			startOff:        startOff,
			endOff:          endOff,
			fps:             fps,
			segmentScript:   opts.segmentScript,
			prevShotSummary: prevSummary,
			spokenExcerpt:   shotSpokenExcerpt(opts.utts, sh.StartMs, sh.EndMs),
			hasPrevShot:     hasPrev,
		})
		raw, err := opts.generate(parts)
		if err != nil {
			log.Printf("Warning: segment %d shot %d video_per_shot call failed (%v); skipping shot", opts.seq, sh.Index, err)
			opts.stats.incShotErr()
			return ShotDescription{}, false
		}
		d, rejected, err := parseSingleShotDescription(raw, sh.Index)
		if err != nil {
			log.Printf("Warning: segment %d shot %d video_per_shot returned invalid JSON (%v); skipping shot", opts.seq, sh.Index, err)
			opts.stats.incShotErr()
			return ShotDescription{}, false
		}
		opts.stats.addRejectedGrammar(rejected)
		if sh.Index == 1 || !hasPrev {
			d.SameShotAsPrevious = false
		}
		return d, true
	}

	if opts.concurrency <= 1 {
		var prevSummary string
		hasPrev := false
		for i, sh := range shots {
			if ctx != nil && ctx.Err() != nil {
				break
			}
			d, ok := describeOne(sh, prevSummary, hasPrev)
			if ok {
				results[i] = d
				okFlags[i] = true
				if text := strings.TrimSpace(d.Description); text != "" {
					prevSummary = fmt.Sprintf("Shot %d: %s", d.Index, truncateRunes(text, maxPriorShotRunes))
					hasPrev = true
				} else {
					prevSummary = ""
					hasPrev = false
				}
			} else {
				prevSummary = ""
				hasPrev = false
			}
		}
	} else {
		workers := min(opts.concurrency, len(shots))
		jobs := make(chan int)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					if ctx != nil && ctx.Err() != nil {
						return
					}
					d, ok := describeOne(shots[i], "", false)
					if ok {
						results[i] = d
						okFlags[i] = true
					}
				}
			}()
		}
	dispatch:
		for i := range shots {
			if ctx != nil {
				select {
				case <-ctx.Done():
					break dispatch
				case jobs <- i:
				}
			} else {
				jobs <- i
			}
		}
		close(jobs)
		wg.Wait()
	}

	var all []ShotDescription
	for i, ok := range okFlags {
		if ok {
			all = append(all, results[i])
		}
	}
	if len(all) == 0 {
		return nil
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Index < all[j].Index })
	return &SegmentShotDescriptions{
		Sequence:     opts.seq,
		VocabVersion: model.ShotGrammarVocabVersion,
		TimeOriginMs: opts.originMs,
		Shots:        all,
	}
}
