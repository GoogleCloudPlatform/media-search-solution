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
)

// Candidate kinds, best first. A boundary is snapped to the best kind within
// reach, then the nearest of that kind.
const (
	KindCutGap  = "cut+gap" // a shot cut inside a pause between utterances
	KindCut     = "cut"     // a shot cut outside speech
	KindGap     = "gap"     // midpoint of a pause between utterances
	KindSilence = "silence" // midpoint of a detected silence
	KindModel   = "model"   // no candidate in reach; model time kept
	KindStart   = "start"   // first segment
)

var kindPriority = map[string]int{KindCutGap: 0, KindCut: 0, KindGap: 1, KindSilence: 2, KindModel: 3}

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

// buildCandidates merges cuts outside speech, pauses between utterances and
// silences into one sorted list, quantized to frames. Points within 500 ms of
// each other collapse to the best kind. Candidates within 1 s of either end are dropped.
func buildCandidates(cuts []int64, silences []Interval, utts []Utterance, minGapMs, durationMs int64, fps FrameRate) []Candidate {
	var raw []Candidate
	for _, c := range cuts {
		if !insideUtterance(c, utts, 100) {
			raw = append(raw, Candidate{c, KindCut})
		}
	}
	for i := 1; i < len(utts); i++ {
		a, b := utts[i-1], utts[i]
		if b.StartMs-a.EndMs < minGapMs {
			continue
		}
		found := false
		for _, c := range cuts {
			if c >= a.EndMs && c <= b.StartMs {
				raw = append(raw, Candidate{c, KindCutGap})
				found = true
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
			// Keep the best kind; a cut inside a pause beats a plain cut at the same point.
			if kindPriority[c.Kind] < kindPriority[out[n-1].Kind] || (c.Kind == KindCutGap && out[n-1].Kind != KindCutGap) {
				out[n-1] = c
			}
			continue
		}
		out = append(out, c)
	}
	return out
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

// snapBoundary moves ms to the best candidate within reachMs (best kind first,
// then nearest); without one it keeps ms quantized to a frame.
func snapBoundary(ms int64, cands []Candidate, reachMs int64, fps FrameRate) (int64, string, int64) {
	lo := sort.Search(len(cands), func(i int) bool { return cands[i].Ms >= ms-reachMs })
	best := -1
	for i := lo; i < len(cands) && cands[i].Ms <= ms+reachMs; i++ {
		if best < 0 || closerToBest(cands[i], cands[best], ms) {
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
// a better kind first, then a smaller distance.
func closerToBest(a, b Candidate, ms int64) bool {
	pa, pb := kindPriority[a.Kind], kindPriority[b.Kind]
	if pa != pb {
		return pa < pb
	}
	return abs64(a.Ms-ms) < abs64(b.Ms-ms)
}

// better reports whether a is a better-placed boundary than b.
func better(a, b Boundary) bool {
	if kindPriority[a.Kind] != kindPriority[b.Kind] {
		return kindPriority[a.Kind] < kindPriority[b.Kind]
	}
	return a.SnapDist < b.SnapDist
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
