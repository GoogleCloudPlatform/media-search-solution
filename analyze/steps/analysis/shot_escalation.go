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

// Targeted single-shot escalation and experimental video_per_shot mode.
//
// When shots.describe_escalation is "flagged" in frames mode, shots marked
// near_black or needs_closer_look by Pass 2 are re-examined as individual video
// requests with fail-open handling. When shots.describe_mode is "video_per_shot"
// (experimental, for benchmarking), every shot is described individually.
//
// Because google.golang.org/genai v1.79.1 rounds VideoMetadata offsets with
// %.0fs (googleapis/go-genai#1160), single-shot requests cut a tiny re-encoded
// per-shot clip under _derived/clips/<file>/shot_<seq>_<index>.mp4, send it
// from time 0 with no start/end offsets, shift model-reported missed-transition
// offsets to absolute media time, and delete the clip immediately after the
// request. If clip creation is unavailable and a fallback video URI is used,
// any interval whose rounded whole-second endpoints collapse is skipped locally
// and counted in stats.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/genai"
)

const (
	defaultDescribeEscalationMaxPerSegment = 5
	defaultDescribeVideoFPS                = 4.0
	maxDescribeVideoFPS                    = 24.0
	maxDescribeConcurrency                 = 4
	maxConcurrentSingleShotVideo           = 8

	defaultShotVideoEdgeInsetMs int64 = 80
	minShotVideoInsetSpanMs     int64 = 50

	maxPerShotScriptRunes = 1200
	maxPriorShotRunes     = 240

	// Frame-accurate re-encoded cut of one shot's video and optional audio track.
	// -preset ultrafast disables B-frames so packet 0 is a keyframe with no MP4
	// edit list, and setpts/asetpts reset each stream's timestamps to 0 after the
	// seek (needed when a silent B-frame source is cut between frames; avoid
	// -avoid_negative_ts make_zero, which shifts A/V video by AAC priming delay).
	shotClipCutArgs = "-v error -y -ss %s -i %s -t %s -map 0:v:0 -map 0:a:0? -vf setpts=PTS-STARTPTS -af asetpts=PTS-STARTPTS -c:v libx264 -preset ultrafast -crf 28 -pix_fmt yuv420p -c:a aac -b:a 64k -movflags +faststart %s"
)

// shotClip is a temporary per-shot video clip uploaded to GCS for one
// single-shot Gemini request. cleanup removes the GCS object immediately after
// the request finishes.
type shotClip struct {
	URI      string
	OriginMs int64 // absolute media ms at clip time 0
	cleanup  func()
}

type shotClipMaker func(ctx context.Context, name string, startMs, endMs int64) (shotClip, error)

type shotEscalationOptions struct {
	seq                 int
	mode                string
	videoURI            string
	videoOriginMs       int64
	videoMaxEndOffsetMs int64
	utts                []Utterance
	maxPerSegment       int
	fps                 float64
	makeShotClip        shotClipMaker
	videoSem            chan struct{}
	stats               *shotDescStats
	generate            func([]*genai.Part) (string, error)
}

// shotVideoSource returns the GCS URI, physical time origin (media ms at t=0),
// and optional end offset bound for fallback offset-based video requests.
func shotVideoSource(req *common.GenerateContentConfig, fallbackURI string) (uri string, originMs, maxEndOffsetMs int64) {
	if req != nil && req.FileURI != "" {
		return req.FileURI, req.TimeOriginMs, req.EndOffsetMs
	}
	return fallbackURI, 0, 0
}

// insetShotSpanMs insets [startMs, endMs] on each edge by up to
// defaultShotVideoEdgeInsetMs (80 ms) or duration/8 when enough span remains,
// avoiding bleeding frames from neighboring cuts.
func insetShotSpanMs(startMs, endMs int64) (insetStartMs, insetEndMs int64, ok bool) {
	if endMs <= startMs {
		return 0, 0, false
	}
	durMs := endMs - startMs
	insetMs := min(defaultShotVideoEdgeInsetMs, durMs/8)
	if durMs > minShotVideoInsetSpanMs+2*insetMs {
		return startMs + insetMs, endMs - insetMs, true
	}
	return startMs, endMs, true
}

// shotVideoInterval maps a shot's absolute media interval [startMs, endMs] into
// offsets relative to originMs, clamped to [0, maxEndOffsetMs] when
// maxEndOffsetMs > 0, and insets each edge slightly when enough span remains.
func shotVideoInterval(startMs, endMs, originMs, maxEndOffsetMs int64) (startOffset, endOffset time.Duration, ok bool) {
	relStart := max(int64(0), startMs-originMs)
	relEnd := endMs - originMs
	if maxEndOffsetMs > 0 && relEnd > maxEndOffsetMs {
		relEnd = maxEndOffsetMs
	}
	insetStart, insetEnd, ok := insetShotSpanMs(relStart, relEnd)
	if !ok {
		return 0, 0, false
	}
	return time.Duration(insetStart) * time.Millisecond, time.Duration(insetEnd) * time.Millisecond, true
}

// intervalCollapsesOnWholeSeconds reports whether go-genai's whole-second
// VideoMetadata formatting (fmt.Sprintf("%.0fs", d.Seconds()), which uses
// round-half-to-even) would collapse [startOff, endOff] into an empty or
// inverted interval (googleapis/go-genai#1160).
func intervalCollapsesOnWholeSeconds(startOff, endOff time.Duration) bool {
	return math.RoundToEven(startOff.Seconds()) >= math.RoundToEven(endOff.Seconds())
}

// cutShotClip re-encodes the exact span [startMs, endMs) from src into dst.
func cutShotClip(ctx context.Context, src, dst string, startMs, endMs int64) error {
	if startMs < 0 || endMs <= startMs {
		return fmt.Errorf("invalid shot clip span %d-%d ms", startMs, endMs)
	}
	if _, se, err := runFFCtx(ctx, ffmpegPath(), shotClipCutArgs,
		formatMicros(startMs*1000), src, formatMicros((endMs-startMs)*1000), dst); err != nil {
		return fmt.Errorf("cut shot clip: %w: %s", err, tail(se, maxStoredErrorBytes))
	}
	st, err := os.Stat(dst)
	if err != nil {
		return err
	}
	if st.Size() == 0 {
		return fmt.Errorf("shot clip %s is empty", dst)
	}
	return nil
}

// newGCSPerShotClipMaker cuts a re-encoded clip for a single shot from the
// local proxy, uploads it under _derived/clips/<input_file>/<name>.mp4, and
// returns a cleanup closure that deletes the GCS object right after use.
func newGCSPerShotClipMaker(cfg *common.BasicRunConfig) shotClipMaker {
	return func(ctx context.Context, name string, startMs, endMs int64) (shotClip, error) {
		if ctx != nil && ctx.Err() != nil {
			return shotClip{}, ctx.Err()
		}
		src, err := inputPath(cfg)
		if err != nil {
			return shotClip{}, err
		}
		tmp, err := os.CreateTemp("", "shot-clip-*.mp4")
		if err != nil {
			return shotClip{}, err
		}
		local := tmp.Name()
		tmp.Close()
		defer os.Remove(local)

		if err := cutShotClip(ctx, src, local, startMs, endMs); err != nil {
			return shotClip{}, err
		}
		if ctx != nil && ctx.Err() != nil {
			return shotClip{}, ctx.Err()
		}
		object := clipObject(cfg, name)
		if err := uploadFile(cfg, local, object, common.GENAI_INPUT_FILE_TYPE); err != nil {
			return shotClip{}, fmt.Errorf("upload %s: %w", object, err)
		}
		return shotClip{
			URI:      "gs://" + cfg.InputBucket + "/" + object,
			OriginMs: startMs,
			cleanup:  func() { cleanupClip(cfg, name, clipSent) },
		}, nil
	}
}

func describeEscalationMaxPerSegment(n int) int {
	if n <= 0 {
		return defaultDescribeEscalationMaxPerSegment
	}
	return n
}

func describeVideoFPS(fps float64) float64 {
	if fps <= 0 {
		return defaultDescribeVideoFPS
	}
	if fps > maxDescribeVideoFPS {
		return maxDescribeVideoFPS
	}
	return fps
}

func describeConcurrency(n int) int {
	if n <= 1 {
		return 1
	}
	if n > maxDescribeConcurrency {
		return maxDescribeConcurrency
	}
	return n
}

func acquireVideoSlot(ctx context.Context, sem chan struct{}) (func(), error) {
	if sem == nil {
		return func() {}, nil
	}
	if ctx == nil {
		sem <- struct{}{}
		return func() { <-sem }, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	}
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
	useFullClip     bool
	clipDurationMs  int64
	startOff        time.Duration
	endOff          time.Duration
	fps             float64
	priorDraft      *ShotDescription
	segmentScript   string
	prevShotSummary string
	spokenExcerpt   string
	hasPrevShot     bool
}

// parseSingleShotDescription parses a single-shot JSON response, enforces
// expectedIndex, clears invalid grammar values, and converts missed-transition
// timestamps to absolute media time. When clipOriginMs > 0 (a per-shot clip
// sent from time 0), clipOriginMs is added so both OffsetS and MediaMs hold
// absolute media times matching TimeOriginMs = 0.
func parseSingleShotDescription(raw string, expectedIndex int, clipOriginMs int64) (ShotDescription, int, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return ShotDescription{}, 0, fmt.Errorf("non-object JSON")
	}
	var d ShotDescription
	if err := json.Unmarshal([]byte(trimmed), &d); err != nil {
		return ShotDescription{}, 0, err
	}
	rejected := sanitizeShotDescription(&d, clipOriginMs)
	if clipOriginMs != 0 {
		for j := range d.MissedTransitions {
			d.MissedTransitions[j].OffsetS = float64(d.MissedTransitions[j].MediaMs) / 1000.0
		}
	}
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
	}
	if spoken := strings.TrimSpace(p.spokenExcerpt); spoken != "" {
		fmt.Fprintf(&b, "Spoken excerpt for this shot: %q\n", spoken)
	}
	fmt.Fprintf(&b, "\nReturn a single JSON object describing ONLY shot %d:\n", p.sh.Index)
	fmt.Fprintf(&b, "- index: %d.\n", p.sh.Index)
	b.WriteString("- description: one or two concise, concrete sentences grounded in what is seen and heard in this shot.\n")
	b.WriteString("- people: visible people in this shot. Strict names rule: use a proper name (person, character, creature, or franchise) ONLY if shown on screen or spoken in this shot; otherwise describe visually by role, kind, and appearance (e.g. \"a giant reptilian monster\"). Keep inferred names in `inferred_names` only, never in `description` or `people`.\n")
	b.WriteString("- shot_size, camera_angle, camera_movement: choose from the schema's allowed MovieLabs Creative Vocabulary values, or null if none fits.\n")
	b.WriteString("- on_screen_text: verbatim text visible in this shot, or an empty string.\n")
	b.WriteString("- inferred_names: names from the supplied context (segment script, transcript, cast list, or credits) that are NOT shown on screen or spoken in this shot. Do not guess or identify people from appearance or outside background knowledge. Never put them in `description` or `people`.\n")
	if p.priorDraft != nil && !p.hasPrevShot {
		b.WriteString("- same_shot_as_previous: no prior shot context is attached; the caller preserves Pass 2's value.\n")
	} else if p.priorDraft == nil && (p.sh.Index == 1 || !p.hasPrevShot) {
		b.WriteString("- same_shot_as_previous: must be false for this shot (no prior shot context or shot 1).\n")
	} else {
		b.WriteString("- same_shot_as_previous: true only if this shot continues the previous shot without a real cut; always false for shot 1.\n")
	}
	if p.useFullClip {
		clipDurS := float64(max(int64(0), p.clipDurationMs)) / 1000.0
		fmt.Fprintf(&b, "- missed_transitions: any cut, dissolve, fade, or wipe INSIDE this shot, with `offset_s` in seconds from the start of the attached shot clip (0.00 to %.2f s), `type` (CUT, DISSOLVE, FADE, WIPE, or OTHER), and optional `note`; empty array if none.\n", clipDurS)
	} else {
		b.WriteString("- missed_transitions: any cut, dissolve, fade, or wipe INSIDE this shot, with `offset_s` in seconds (media time matching the interval above), `type` (CUT, DISSOLVE, FADE, WIPE, or OTHER), and optional `note`; empty array if none.\n")
	}

	vm := &genai.VideoMetadata{
		// Apply the requested FPS to all single-shot video requests, including
		// sub-second clips, so short shots are sampled densely instead of
		// falling back to the default 1 FPS rate.
		FPS: genai.Ptr(p.fps),
	}
	if !p.useFullClip {
		vm.StartOffset = p.startOff
		vm.EndOffset = p.endOff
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

func shouldEscalateFlaggedShots(descMode, escalationMode string, desc *SegmentShotDescriptions) bool {
	return descMode == describeModeFrames && escalationMode == describeEscalationFlagged && desc != nil
}

type singleShotSource struct {
	seq                 int
	videoURI            string
	videoOriginMs       int64
	videoMaxEndOffsetMs int64
	fps                 float64
	makeShotClip        shotClipMaker
	videoSem            chan struct{}
	stats               *shotDescStats
	generate            func([]*genai.Part) (string, error)
}

type singleShotOutcome int

const (
	singleShotOK singleShotOutcome = iota
	singleShotCollapsed
	singleShotOutOfRange
	singleShotFailed
)

func executeSingleShotVideo(ctx context.Context, src singleShotSource, sh Shot, p singleShotVideoPrompt, label string) (ShotDescription, singleShotOutcome, error) {
	if ctx != nil && ctx.Err() != nil {
		return ShotDescription{}, singleShotFailed, ctx.Err()
	}
	release, err := acquireVideoSlot(ctx, src.videoSem)
	if err != nil {
		return ShotDescription{}, singleShotFailed, err
	}
	defer release()

	var clipOriginMs int64
	if src.makeShotClip != nil {
		insetStart, insetEnd, ok := insetShotSpanMs(sh.StartMs, sh.EndMs)
		if !ok {
			log.Printf("Warning: segment %d shot %d %s invalid span [%d, %d] ms; skipping", src.seq, sh.Index, label, sh.StartMs, sh.EndMs)
			return ShotDescription{}, singleShotOutOfRange, nil
		}
		clipName := fmt.Sprintf("shot_%d_%d", src.seq, sh.Index)
		clip, err := src.makeShotClip(ctx, clipName, insetStart, insetEnd)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return ShotDescription{}, singleShotFailed, ctx.Err()
			}
			log.Printf("Warning: segment %d shot %d %s per-shot clip failed (%v); falling back to video offset interval", src.seq, sh.Index, label, err)
		} else {
			if clip.cleanup != nil {
				defer clip.cleanup()
			}
			p.videoURI = clip.URI
			p.useFullClip = true
			p.clipDurationMs = insetEnd - insetStart
			clipOriginMs = clip.OriginMs
		}
	}
	if !p.useFullClip {
		if src.videoURI == "" {
			log.Printf("Warning: segment %d shot %d %s has no fallback video source; skipping", src.seq, sh.Index, label)
			return ShotDescription{}, singleShotFailed, nil
		}
		startOff, endOff, ok := shotVideoInterval(sh.StartMs, sh.EndMs, src.videoOriginMs, src.videoMaxEndOffsetMs)
		if !ok {
			log.Printf("Warning: segment %d shot %d %s interval [%d, %d] ms is outside video source (origin=%d ms, maxEnd=%d ms); skipping",
				src.seq, sh.Index, label, sh.StartMs, sh.EndMs, src.videoOriginMs, src.videoMaxEndOffsetMs)
			return ShotDescription{}, singleShotOutOfRange, nil
		}
		if intervalCollapsesOnWholeSeconds(startOff, endOff) {
			log.Printf("Warning: segment %d shot %d %s offset interval %v-%v collapses under whole-second rounding; skipping",
				src.seq, sh.Index, label, startOff, endOff)
			src.stats.incCollapsedInterval()
			return ShotDescription{}, singleShotCollapsed, nil
		}
		p.videoURI = src.videoURI
		p.startOff = startOff
		p.endOff = endOff
	}
	p.seq = src.seq
	p.sh = sh
	p.fps = src.fps

	parts := buildSingleShotVideoParts(p)
	raw, err := src.generate(parts)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return ShotDescription{}, singleShotFailed, ctx.Err()
		}
		log.Printf("Warning: segment %d shot %d %s call failed (%v)", src.seq, sh.Index, label, err)
		return ShotDescription{}, singleShotFailed, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ShotDescription{}, singleShotFailed, ctx.Err()
	}
	d, rejected, err := parseSingleShotDescription(raw, sh.Index, clipOriginMs)
	if err != nil {
		log.Printf("Warning: segment %d shot %d %s returned invalid JSON (%v)", src.seq, sh.Index, label, err)
		return ShotDescription{}, singleShotFailed, nil
	}
	src.stats.addRejectedGrammar(rejected)
	return d, singleShotOK, nil
}

// escalateFlaggedShots re-runs up to maxPerSegment flagged shots from desc as
// targeted single-shot video requests when opts.mode is "flagged". It is
// fail-open on per-shot model or JSON errors (leaving Pass 2's description
// intact and incrementing stats.escalationErr), preserves Pass 2's
// same_shot_as_previous value, and returns ctx.Err() if ctx is cancelled so
// callers do not save partially escalated results.
func escalateFlaggedShots(ctx context.Context, desc *SegmentShotDescriptions, segShots *SegmentShots, opts shotEscalationOptions) error {
	if opts.mode != describeEscalationFlagged || desc == nil || segShots == nil || len(desc.Shots) == 0 || (opts.videoURI == "" && opts.makeShotClip == nil) || opts.generate == nil {
		return nil
	}
	structByIdx := make(map[int]Shot, len(segShots.Shots))
	for _, sh := range segShots.Shots {
		if sh.EndMs > sh.StartMs {
			structByIdx[sh.Index] = sh
		}
	}
	maxPerSeg := describeEscalationMaxPerSegment(opts.maxPerSegment)
	positions := selectShotsForEscalation(desc, structByIdx, maxPerSeg)
	src := singleShotSource{
		seq:                 opts.seq,
		videoURI:            opts.videoURI,
		videoOriginMs:       opts.videoOriginMs,
		videoMaxEndOffsetMs: opts.videoMaxEndOffsetMs,
		fps:                 describeVideoFPS(opts.fps),
		makeShotClip:        opts.makeShotClip,
		videoSem:            opts.videoSem,
		stats:               opts.stats,
		generate:            opts.generate,
	}

	for _, pos := range positions {
		if ctx != nil && ctx.Err() != nil {
			log.Printf("Warning: segment %d shot escalation stopped: %v", opts.seq, ctx.Err())
			return ctx.Err()
		}
		prior := desc.Shots[pos]
		sh := structByIdx[prior.Index]
		priorCopy := prior
		updated, outcome, err := executeSingleShotVideo(ctx, src, sh, singleShotVideoPrompt{
			priorDraft:    &priorCopy,
			spokenExcerpt: shotSpokenExcerpt(opts.utts, sh.StartMs, sh.EndMs),
		}, "escalation")
		if err != nil {
			log.Printf("Warning: segment %d shot escalation stopped: %v", opts.seq, err)
			return err
		}
		if outcome == singleShotFailed {
			opts.stats.incEscalationErr()
			continue
		}
		if outcome != singleShotOK {
			continue
		}
		updated.NearBlack = prior.NearBlack
		updated.NeedsCloserLook = false
		updated.SameShotAsPrevious = prior.SameShotAsPrevious
		desc.Shots[pos] = updated
		opts.stats.incEscalated()
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

type videoPerShotOptions struct {
	seq                 int
	videoURI            string
	videoOriginMs       int64
	videoMaxEndOffsetMs int64
	segmentScript       string
	utts                []Utterance
	fps                 float64
	concurrency         int
	makeShotClip        shotClipMaker
	videoSem            chan struct{}
	stats               *shotDescStats
	generate            func([]*genai.Part) (string, error)
}

// describeSegmentShotsVideoPerShot describes each shot via its own short
// video+audio request (experimental, for benchmarking). TimeOriginMs is 0 and
// missed-transition timestamps are stored as absolute media times. When
// concurrency <= 1 it runs sequentially, threading each succeeded shot's 1-line
// summary into the next shot for continuity and same_shot_as_previous. When
// concurrency > 1 it runs a bounded worker pool (capped at
// maxDescribeConcurrency = 4 per segment, and throttled job-wide by videoSem)
// without prior-shot context and forces same_shot_as_previous to false.
// Individual shot errors fail open; context cancellation returns ctx.Err() with
// nil descriptions so truncated segments are never saved.
func describeSegmentShotsVideoPerShot(ctx context.Context, shots []Shot, opts videoPerShotOptions) (*SegmentShotDescriptions, error) {
	if len(shots) == 0 || (opts.videoURI == "" && opts.makeShotClip == nil) || opts.generate == nil {
		return nil, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	src := singleShotSource{
		seq:                 opts.seq,
		videoURI:            opts.videoURI,
		videoOriginMs:       opts.videoOriginMs,
		videoMaxEndOffsetMs: opts.videoMaxEndOffsetMs,
		fps:                 describeVideoFPS(opts.fps),
		makeShotClip:        opts.makeShotClip,
		videoSem:            opts.videoSem,
		stats:               opts.stats,
		generate:            opts.generate,
	}
	results := make([]ShotDescription, len(shots))
	okFlags := make([]bool, len(shots))

	describeOne := func(sh Shot, prevSummary string, hasPrev bool) (ShotDescription, bool, error) {
		d, outcome, err := executeSingleShotVideo(ctx, src, sh, singleShotVideoPrompt{
			segmentScript:   opts.segmentScript,
			prevShotSummary: prevSummary,
			spokenExcerpt:   shotSpokenExcerpt(opts.utts, sh.StartMs, sh.EndMs),
			hasPrevShot:     hasPrev,
		}, "video_per_shot")
		if err != nil {
			return ShotDescription{}, false, err
		}
		if outcome == singleShotFailed || outcome == singleShotOutOfRange {
			opts.stats.incShotErr()
			return ShotDescription{}, false, nil
		}
		if outcome != singleShotOK {
			return ShotDescription{}, false, nil
		}
		if sh.Index == 1 || !hasPrev {
			d.SameShotAsPrevious = false
		}
		return d, true, nil
	}

	conc := describeConcurrency(opts.concurrency)
	if conc <= 1 {
		var prevSummary string
		hasPrev := false
		for i, sh := range shots {
			if ctx != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			d, ok, err := describeOne(sh, prevSummary, hasPrev)
			if err != nil {
				return nil, err
			}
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
		workers := min(conc, len(shots))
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
					d, ok, err := describeOne(shots[i], "", false)
					if err != nil {
						return
					}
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

	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var all []ShotDescription
	for i, ok := range okFlags {
		if ok {
			all = append(all, results[i])
		}
	}
	if len(all) == 0 {
		return nil, nil
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Index < all[j].Index })
	return &SegmentShotDescriptions{
		Sequence:     opts.seq,
		VocabVersion: model.ShotGrammarVocabVersion,
		TimeOriginMs: 0,
		Shots:        all,
	}, nil
}
