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

// Pure segmentation helpers (no I/O): boundary candidates, overlapping window
// planning, core filtering, snapping, seam merging and frame quantization.

import (
	"math"
	"sort"
	"strings"
)

// Candidate kinds. A boundary snaps to the best tier within reach (transitions
// first, then speech gaps, then silences), then nearest within that tier,
// breaking equal-distance ties by tiePriority and then earlier time.
const (
	KindCut      = "cut"      // a strong shot cut (> scene_threshold)
	KindCutGap   = "cut+gap"  // a strong shot cut inside a pause between utterances
	KindSoftCut  = "soft_cut" // a guarded soft cut (or step-classified gradual transition)
	KindFade     = "fade"     // midpoint of a black/white fade or dip
	KindDissolve = "dissolve" // alpha = 0.5 crossing of a gradual transition
	KindGap      = "gap"      // midpoint of a pause between utterances
	KindSilence  = "silence"  // midpoint of a detected silence
	KindModel    = "model"    // no candidate in reach; model time kept
	KindStart    = "start"    // first segment

	suffixGap    = "+gap"
	suffixSpeech = "+speech"
)

func baseKind(kind string) string {
	return strings.TrimSuffix(strings.TrimSuffix(kind, suffixGap), suffixSpeech)
}

func kindInGap(kind string) string    { return baseKind(kind) + suffixGap }
func kindInSpeech(kind string) string { return baseKind(kind) + suffixSpeech }

// tierPriority groups candidate kinds into snapping tiers (smaller wins):
// all visual transitions = 0, speech gap = 1, silence = 2, model = 3.
func tierPriority(kind string) int {
	switch baseKind(kind) {
	case KindCut, KindSoftCut, KindFade, KindDissolve:
		return 0
	case KindGap:
		return 1
	case KindSilence:
		return 2
	default:
		return 3
	}
}

func isTransitionKind(kind string) bool { return tierPriority(kind) == 0 }

// tiePriority ranks candidates within the same tier for 500 ms collapse and
// equal-distance ties (smaller wins). The speech offset ensures +gap beats
// plain of the same kind, soft_cut beats fade+gap/dissolve+gap on tie, and any
// outside-speech transition beats an inside-speech transition (+speech).
func tiePriority(kind string) int {
	offset := 1
	switch {
	case strings.HasSuffix(kind, suffixGap):
		offset = 0
	case strings.HasSuffix(kind, suffixSpeech):
		offset = 10
	}
	switch baseKind(kind) {
	case KindCut:
		return offset
	case KindSoftCut:
		return 2 + offset
	case KindFade, KindDissolve:
		return 4 + offset
	default:
		return 10 + offset
	}
}

// Candidate is a frame-aligned point where a segment may end without cutting speech.
type Candidate struct {
	Ms   int64  `json:"ms"`
	Kind string `json:"kind"`
}

// FrameRate is a rational frame rate such as 24000/1001.
type FrameRate struct {
	Num, Den int64
}

func (f FrameRate) valid() bool { return f.Num > 0 && f.Den > 0 }

// quantize rounds ms to the nearest frame start.
func (f FrameRate) quantize(ms int64) int64 {
	if !f.valid() {
		return ms
	}
	frame := math.Round(float64(ms) * float64(f.Num) / (float64(f.Den) * 1000))
	return int64(math.Round(frame * float64(f.Den) * 1000 / float64(f.Num)))
}

// buildCandidates merges visual transitions, pauses between utterances and
// silences into one sorted list, quantized to frames. Transitions inside an
// utterance (100 ms guard) are dropped unless allowInSpeech is true, in which
// case they are tagged "+speech". Inside each pause of at least minGapMs,
// transitions are promoted to "<base>+gap" (all of them when promoteAllInPause
// is true so a weaker transition cannot mask a stronger one; only the first
// otherwise, matching the pre-transition-snapping behaviour); pauses with no
// transition emit their midpoint as KindGap. Points within 500 ms of each other
// collapse to the best kind. Candidates within 1 s of either end are dropped.
func buildCandidates(transitions []Candidate, silences []Interval, utts []Utterance, minGapMs, durationMs int64, fps FrameRate, allowInSpeech, promoteAllInPause bool) []Candidate {
	sortedTrans := append([]Candidate(nil), transitions...)
	sort.SliceStable(sortedTrans, func(i, j int) bool { return sortedTrans[i].Ms < sortedTrans[j].Ms })
	var raw []Candidate
	for _, t := range sortedTrans {
		base := baseKind(t.Kind)
		if insideUtterance(t.Ms, utts, 100) {
			if allowInSpeech {
				raw = append(raw, Candidate{t.Ms, kindInSpeech(base)})
			}
			continue
		}
		raw = append(raw, Candidate{t.Ms, base})
	}
	for i := 1; i < len(utts); i++ {
		a, b := utts[i-1], utts[i]
		if b.StartMs-a.EndMs < minGapMs {
			continue
		}
		found := false
		lo := sort.Search(len(sortedTrans), func(k int) bool { return sortedTrans[k].Ms >= a.EndMs })
		for k := lo; k < len(sortedTrans) && sortedTrans[k].Ms <= b.StartMs; k++ {
			raw = append(raw, Candidate{sortedTrans[k].Ms, kindInGap(sortedTrans[k].Kind)})
			found = true
			if !promoteAllInPause {
				break
			}
		}
		if !found {
			raw = append(raw, Candidate{(a.EndMs + b.StartMs) / 2, KindGap})
		}
	}
	for _, s := range silences {
		m := (s.StartMs + s.EndMs) / 2
		if !insideUtterance(m, utts, 50) {
			raw = append(raw, Candidate{m, KindSilence})
		}
	}
	for i := range raw {
		raw[i].Ms = fps.quantize(raw[i].Ms)
	}
	sort.SliceStable(raw, func(i, j int) bool { return raw[i].Ms < raw[j].Ms })
	var out []Candidate
	for _, c := range raw {
		if c.Ms <= 1000 || c.Ms >= durationMs-1000 {
			continue
		}
		if n := len(out); n > 0 && c.Ms-out[n-1].Ms < 500 {
			if betterCandidate(c, out[n-1]) {
				out[n-1] = c
			}
			continue
		}
		out = append(out, c)
	}
	return out
}

func betterCandidate(a, b Candidate) bool {
	if pa, pb := tierPriority(a.Kind), tierPriority(b.Kind); pa != pb {
		return pa < pb
	}
	return tiePriority(a.Kind) < tiePriority(b.Kind)
}

// Window is one summary-model call: [StartSec, EndSec) of the media, with
// boundaries kept only from [CoreStartSec, CoreEndSec).
type Window struct {
	StartSec, EndSec         int
	CoreStartSec, CoreEndSec int
}

// planWindows tiles [0, contentLenSec) with overlapping windows. Media up to
// windowSec+60 s is one window (same short-media rule as the chunked mode).
// Neighbouring cores meet at the middle of each overlap, so every moment is
// owned by exactly one window and no window edge can create a boundary.
func planWindows(contentLenSec, windowSec, overlapSec int) []Window {
	if windowSec <= 0 || overlapSec < 0 || overlapSec >= windowSec || contentLenSec <= windowSec+60 {
		return []Window{{0, contentLenSec, 0, contentLenSec}}
	}
	var out []Window
	s := 0
	for {
		e := s + windowSec
		if e >= contentLenSec || contentLenSec-e <= 60 {
			e = contentLenSec
		}
		out = append(out, Window{StartSec: s, EndSec: e})
		if e == contentLenSec {
			break
		}
		s = e - overlapSec
	}
	for i := range out {
		if i == 0 {
			out[i].CoreStartSec = 0
		} else {
			out[i].CoreStartSec = (out[i-1].EndSec + out[i].StartSec) / 2
		}
		if i == len(out)-1 {
			out[i].CoreEndSec = contentLenSec
		} else {
			out[i].CoreEndSec = (out[i].EndSec + out[i+1].StartSec) / 2
		}
	}
	return out
}

// Boundary is a proposed segment start.
type Boundary struct {
	Ms       int64
	Window   int    // index of the window that proposed it
	Kind     string // what it was snapped to
	SnapDist int64  // how far it moved
}

// snapBoundary moves ms to the best candidate in reach: transitions use
// transitionReachMs and fallbacks (gap, silence) use fallbackReachMs. Best tier
// wins first, then nearest within that tier, breaking equal-distance ties by
// tiePriority and then earlier time. Without one it keeps ms quantized.
func snapBoundary(ms int64, cands []Candidate, transitionReachMs, fallbackReachMs int64, fps FrameRate) (int64, string, int64) {
	maxReach := max(transitionReachMs, fallbackReachMs)
	lo := sort.Search(len(cands), func(i int) bool { return cands[i].Ms >= ms-maxReach })
	best := -1
	for i := lo; i < len(cands) && cands[i].Ms <= ms+maxReach; i++ {
		c := cands[i]
		reach := fallbackReachMs
		if isTransitionKind(c.Kind) {
			reach = transitionReachMs
		}
		if abs64(c.Ms-ms) > reach {
			continue
		}
		if best < 0 || closerToBest(c, cands[best], ms) {
			best = i
		}
	}
	if best < 0 {
		q := fps.quantize(ms)
		return q, KindModel, abs64(q - ms)
	}
	return cands[best].Ms, cands[best].Kind, abs64(cands[best].Ms - ms)
}

// closerToBest reports whether candidate a beats b as a snap target for ms:
// a better tier first, then a smaller distance, then a better tiePriority.
func closerToBest(a, b Candidate, ms int64) bool {
	if pa, pb := tierPriority(a.Kind), tierPriority(b.Kind); pa != pb {
		return pa < pb
	}
	if da, db := abs64(a.Ms-ms), abs64(b.Ms-ms); da != db {
		return da < db
	}
	return tiePriority(a.Kind) < tiePriority(b.Kind)
}

// better reports whether a is a better-placed boundary than b.
func better(a, b Boundary) bool {
	if pa, pb := tierPriority(a.Kind), tierPriority(b.Kind); pa != pb {
		return pa < pb
	}
	if a.SnapDist != b.SnapDist {
		return a.SnapDist < b.SnapDist
	}
	return tiePriority(a.Kind) < tiePriority(b.Kind)
}

// mergeBoundaries sorts snapped boundaries, collapses duplicates, merges
// near-duplicates from neighbouring windows (the seam step: both windows saw
// the same scene change on either side of the core edge) and drops boundaries
// that would leave a segment shorter than minSegMs or touch the media ends.
func mergeBoundaries(bs []Boundary, seamMergeMs, minSegMs, durationMs int64) []Boundary {
	sort.SliceStable(bs, func(i, j int) bool { return bs[i].Ms < bs[j].Ms })
	var out []Boundary
	for _, b := range bs {
		if b.Ms < minSegMs || b.Ms > durationMs-minSegMs {
			continue
		}
		if n := len(out); n > 0 {
			prev := out[n-1]
			gap := b.Ms - prev.Ms
			if gap == 0 || (gap < seamMergeMs && prev.Window != b.Window) || gap < minSegMs {
				if better(b, prev) {
					out[n-1] = b
				}
				continue
			}
		}
		out = append(out, b)
	}
	return out
}
