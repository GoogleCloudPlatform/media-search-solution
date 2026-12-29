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

// Pure shot-list helpers (no I/O): the cut pass's scene scores, which of them
// the shots are cut on, the motion guard, the minimum shot length and splitting
// shots at segment boundaries.

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

// CutScore is one frame from the cut pass with its ffmpeg scene score.
type CutScore struct {
	Ms    int64   `json:"ms"`
	Score float64 `json:"score"`
}

// Shot transitions.
const (
	TransitionStart    = "start"    // the media starts
	TransitionEnd      = "end"      // the media ends
	TransitionCut      = "cut"      // a detected cut
	TransitionFade     = "fade"     // a detected fade or dip through black/white
	TransitionDissolve = "dissolve" // a detected gradual transition (dissolve)
	TransitionSegment  = "segment"  // a segment boundary that isn't on a transition splits a longer shot
)

// ReasonNoTransition marks a segment edge where no visual transition was found
// within transition_snap_window_ms while snap_transitions is enabled.
const ReasonNoTransition = "no_transition_detected"

// Shot is one shot inside a segment. Times are absolute media milliseconds.
type Shot struct {
	Index               int    `json:"index"` // from 1 within its segment
	StartMs             int64  `json:"start_ms"`
	EndMs               int64  `json:"end_ms"`
	TransitionIn        string `json:"transition_in"`
	TransitionOut       string `json:"transition_out"`
	TransitionInReason  string `json:"transition_in_reason,omitempty"`
	TransitionOutReason string `json:"transition_out_reason,omitempty"`
}

// SegmentShots holds the shots of one segment, in order.
type SegmentShots struct {
	Sequence int    `json:"sequence"` // from 1, in segment order (as persisted)
	StartMs  int64  `json:"start_ms"`
	EndMs    int64  `json:"end_ms"`
	Shots    []Shot `json:"shots"`
}

// motionNearMs: frames this close to a candidate are part of the same cut (a
// two-frame spike), not neighbours, for the motion guard.
const motionNearMs = 70

// shotsDefaults fills in values a config may not set and keeps the score floor
// at or below every threshold that reads the stored scores.
func shotsDefaults(s cloud.Shots, seg cloud.Segmentation) cloud.Shots {
	if s.CutThreshold <= 0 {
		s.CutThreshold = 0.12
	}
	if s.ScoreFloor <= 0 {
		s.ScoreFloor = 0.08
	}
	if s.MinShotMs <= 0 {
		s.MinShotMs = 500
	}
	if s.MotionNeighbours <= 0 {
		s.MotionNeighbours = 3
	}
	if s.MotionWindowMs <= 0 {
		s.MotionWindowMs = 500
	}
	if s.MotionScore <= 0 {
		s.MotionScore = 0.12
	}
	if t, err := strconv.ParseFloat(seg.SceneThreshold, 64); err == nil && t > 0 {
		s.ScoreFloor = min(s.ScoreFloor, t)
	}
	s.ScoreFloor = min(s.ScoreFloor, s.CutThreshold)
	if seg.SnapTransitions {
		s.ScoreFloor = min(s.ScoreFloor, softCutThreshold(seg, dropRepeatedFrames(s)))
	}
	s.MotionScore = max(s.MotionScore, s.ScoreFloor) // frames below the floor aren't stored, so the guard can't count them
	return s
}

// dropRepeatedFrames reports whether shots are cut on the scores measured after
// repeated frames are dropped: [shots] drop_repeated_frames, true unless set to
// false.
func dropRepeatedFrames(s cloud.Shots) bool {
	return s.DropRepeatedFrames == nil || *s.DropRepeatedFrames
}

// shotListEnabled reports whether the analysis builds a shot list: [shots]
// enabled, with windowed segmentation.
func shotListEnabled(c *cloud.Config) bool {
	return c.Shots.Enabled && c.Segmentation.Mode == SegmentationModeWindowed
}

// Which scores a shot list was cut on (ShotSettings.Frames).
const (
	FramesDedup    = "dedup"    // scored after repeated frames were dropped (CandidateData.CutsDedup)
	FramesRaw      = "raw"      // every frame scored against the one before it (CandidateData.Cuts)
	FramesSnapping = "snapping" // boundary data from before scores were kept: only the snapping cuts
)

// shotFrames picks the scored frames to cut shots on: the de-duplicated scores
// when the cut pass measured them and dedup is set, then the raw scores, then,
// for boundary data from before scores were kept, the snapping cuts as frames
// scoring 1. It also returns which it picked.
func shotFrames(cand CandidateData, dedup bool) ([]CutScore, string) {
	if dedup && cand.CutsDedup != nil {
		return cand.CutsDedup, FramesDedup
	}
	if len(cand.Cuts) > 0 || len(cand.CutsMs) == 0 {
		return cand.Cuts, FramesRaw
	}
	frames := make([]CutScore, len(cand.CutsMs))
	for i, ms := range cand.CutsMs {
		frames[i] = CutScore{Ms: ms, Score: 1}
	}
	return frames, FramesSnapping
}

// parseCutScores reads a metadata=print file from the cut pass, where each
// selected frame's "frame:N pts:P pts_time:T" line is followed by its
// "lavfi.scene_score=S" line (the same lines it logs, with a "[Parsed_metadata_N
// @ 0x...] " prefix, when no file is set). Times are rounded to the millisecond
// (pts_time is printed in seconds, so 4.004 is 4003.999... before rounding);
// boundaries are quantized to frames later anyway.
func parseCutScores(text string) []CutScore {
	out := []CutScore{}
	t, haveT := 0.0, false
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "pts_time:") {
			haveT = false
			if m := ptsRe.FindStringSubmatch(line); m != nil {
				if v, err := strconv.ParseFloat(m[1], 64); err == nil && v >= 0 {
					t, haveT = v, true
				}
			}
			continue
		}
		if _, after, ok := strings.Cut(line, "lavfi.scene_score="); ok && haveT {
			if v, err := strconv.ParseFloat(strings.TrimSpace(after), 64); err == nil {
				out = append(out, CutScore{Ms: int64(math.Round(t * 1000)), Score: v})
			}
			haveT = false
		}
	}
	return out
}

// cutsAbove returns the frames scoring strictly more than threshold, the cuts
// the previous select=gt(scene,threshold) pass produced. ffmpeg prints scores
// with six decimals, so a frame within 0.0000005 of the threshold can differ.
func cutsAbove(frames []CutScore, threshold float64) []int64 {
	out := []int64{}
	for _, f := range frames {
		if f.Score > threshold {
			out = append(out, f.Ms)
		}
	}
	return out
}

// guardedCuts returns the frames scoring at least minScore, sorted by time,
// minus the weak ones (scoring below strong) dropped by the motion guard.
// Unlike shotCuts, it does not quantize or collapse frames closer than MinShotMs.
func guardedCuts(frames []CutScore, minScore float64, s cloud.Shots, strong float64) []CutScore {
	sorted := append([]CutScore(nil), frames...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Ms < sorted[j].Ms })
	var out []CutScore
	for i, f := range sorted {
		if f.Score < minScore {
			continue
		}
		if f.Score < strong && s.MotionGuard && busyFrame(sorted, i, s) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// shotCuts picks the shot cuts from the scored frames: every frame scoring at
// least s.CutThreshold, minus the weak ones the motion guard drops, with a cut
// less than s.MinShotMs after the previous one counted as the same cut (preferring
// the stronger frame within motionNearMs, or letting a strong cut supersede an
// earlier weak one). Frames scoring at least strong (segmentation.scene_threshold)
// are always cuts. Times are quantized to frame starts, like segment boundaries.
func shotCuts(frames []CutScore, s cloud.Shots, strong float64, fps FrameRate) []int64 {
	var out []int64
	var lastScore float64
	for _, f := range guardedCuts(frames, s.CutThreshold, s, strong) {
		ms := fps.quantize(f.Ms)
		if n := len(out); n > 0 && ms-out[n-1] < int64(s.MinShotMs) {
			if (ms-out[n-1] <= motionNearMs && f.Score > lastScore) || (lastScore < strong && f.Score >= strong) {
				out[n-1], lastScore = ms, f.Score
			}
			continue
		}
		out, lastScore = append(out, ms), f.Score
	}
	return out
}

// busyFrame reports whether frame i has s.MotionNeighbours or more distinct
// neighbouring events (separated by > motionNearMs) within s.MotionWindowMs
// either side scoring s.MotionScore or more, ignoring frames within motionNearMs
// of frame i (the same cut). frames must be sorted by time.
func busyFrame(frames []CutScore, i int, s cloud.Shots) bool {
	t, w := frames[i].Ms, int64(s.MotionWindowMs)
	lo := sort.Search(len(frames), func(k int) bool { return frames[k].Ms >= t-w })
	n, lastMs := 0, int64(math.MinInt64)
	for k := lo; k < len(frames) && frames[k].Ms <= t+w; k++ {
		if k != i && abs64(frames[k].Ms-t) > motionNearMs && frames[k].Score >= s.MotionScore {
			if lastMs == math.MinInt64 || frames[k].Ms-lastMs > motionNearMs {
				n++
				lastMs = frames[k].Ms
			}
		}
	}
	return n >= s.MotionNeighbours
}

// edgeTransition tells what a segment boundary is from what it was snapped to.
// When snapTransitions is true, fallback edges (gap, silence, model) return
// TransitionSegment with ReasonNoTransition.
func edgeTransition(source string, snapTransitions bool) (string, string) {
	switch baseKind(source) {
	case KindCut, KindSoftCut:
		return TransitionCut, ""
	case KindFade:
		return TransitionFade, ""
	case KindDissolve:
		return TransitionDissolve, ""
	default:
		if snapTransitions {
			return TransitionSegment, ReasonNoTransition
		}
		return TransitionSegment, ""
	}
}

// buildShotList splits each segment at the shot cuts inside it. A cut is kept
// only if it is at least minShotMs from the segment start (or the previous kept
// cut) and from the segment end, so no shot is shorter than minShotMs unless its
// whole segment is. A shot that crosses a segment boundary becomes two shots,
// so every shot belongs to exactly one segment. cuts must be sorted.
func buildShotList(spans []*model.TimeSpan, cuts []int64, minShotMs int64, snapTransitions bool) []SegmentShots {
	out := make([]SegmentShots, 0, len(spans))
	for i, sp := range spans {
		a, b := sp.StartMs, sp.EndMs
		in, last := TransitionStart, TransitionEnd
		var inReason, outReason string
		if i > 0 {
			in, inReason = edgeTransition(sp.Source, snapTransitions)
		}
		if i+1 < len(spans) {
			last, outReason = edgeTransition(spans[i+1].Source, snapTransitions)
		}
		edges := []int64{a}
		for k := sort.Search(len(cuts), func(k int) bool { return cuts[k] > a }); k < len(cuts) && cuts[k] < b; k++ {
			if c := cuts[k]; c-edges[len(edges)-1] >= minShotMs && b-c >= minShotMs {
				edges = append(edges, c)
			}
		}
		edges = append(edges, b)
		seg := SegmentShots{Sequence: i + 1, StartMs: a, EndMs: b, Shots: make([]Shot, 0, len(edges)-1)}
		for k := 0; k+1 < len(edges); k++ {
			sh := Shot{Index: k + 1, StartMs: edges[k], EndMs: edges[k+1], TransitionIn: TransitionCut, TransitionOut: TransitionCut}
			if k == 0 {
				sh.TransitionIn = in
				sh.TransitionInReason = inReason
			}
			if k+2 == len(edges) {
				sh.TransitionOut = last
				sh.TransitionOutReason = outReason
			}
			seg.Shots = append(seg.Shots, sh)
		}
		out = append(out, seg)
	}
	return out
}
