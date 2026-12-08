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

import "testing"

var fps24 = FrameRate{24000, 1001}

func TestQuantizeToFrames(t *testing.T) {
	// 1001/24 ms per frame = 41.708 ms; 1000 ms is frame 24 -> 1001 ms.
	if got := fps24.quantize(1000); got != 1001 {
		t.Fatalf("got %d", got)
	}
	if got := (FrameRate{}).quantize(1234); got != 1234 {
		t.Fatalf("invalid fps should not change ms, got %d", got)
	}
}

func TestPlanWindows(t *testing.T) {
	if w := planWindows(350, 300, 60); len(w) != 1 || w[0] != (Window{0, 350, 0, 350}) {
		t.Fatalf("short media: %v", w)
	}
	w := planWindows(1000, 300, 60)
	// 0-300, 240-540, 480-780, 720-1000 (last window absorbs <= 60 s).
	want := []Window{{0, 300, 0, 270}, {240, 540, 270, 510}, {480, 780, 510, 750}, {720, 1000, 750, 1000}}
	if len(w) != len(want) {
		t.Fatalf("got %v", w)
	}
	for i := range want {
		if w[i] != want[i] {
			t.Errorf("window %d = %v, want %v", i, w[i], want[i])
		}
	}
	// Cores tile the media without gaps or overlaps.
	for i := 1; i < len(w); i++ {
		if w[i].CoreStartSec != w[i-1].CoreEndSec {
			t.Errorf("core gap between %d and %d", i-1, i)
		}
	}
}

func TestBuildCandidates(t *testing.T) {
	utts := []Utterance{{StartMs: 2000, EndMs: 5000}, {StartMs: 6000, EndMs: 9000}, {StartMs: 9200, EndMs: 12000}}
	cuts := []int64{3000, 5500, 15000} // inside speech, inside a gap, outside speech
	sil := []Interval{{20000, 21000}, {7000, 7600}}
	got := buildCandidates(cuts, sil, utts, 300, 60000, FrameRate{})
	want := []Candidate{{5500, KindCutGap}, {15000, KindCut}, {20500, KindSilence}}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("candidate %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestSnapBoundaryPrefersBestKindThenNearest(t *testing.T) {
	c := []Candidate{{9000, KindSilence}, {10200, KindGap}, {11400, KindCut}}
	if ms, k, _ := snapBoundary(10000, c, 1500, FrameRate{}); ms != 11400 || k != KindCut {
		t.Fatalf("got %d %s, want cut at 11400", ms, k)
	}
	if ms, k, _ := snapBoundary(10000, c, 500, FrameRate{}); ms != 10200 || k != KindGap {
		t.Fatalf("got %d %s, want gap at 10200", ms, k)
	}
	if ms, k, _ := snapBoundary(30000, c, 1500, fps24); k != KindModel || ms != fps24.quantize(30000) {
		t.Fatalf("got %d %s, want model time quantized", ms, k)
	}
}

func TestMergeBoundariesSeamAndMinLength(t *testing.T) {
	bs := []Boundary{
		{Ms: 268_000, Window: 0, Kind: KindModel, SnapDist: 0},
		{Ms: 271_000, Window: 1, Kind: KindCut, SnapDist: 300}, // same change seen by the next window
		{Ms: 400_000, Window: 1, Kind: KindGap},
		{Ms: 401_000, Window: 1, Kind: KindCut}, // same window but < min length: keep the better one
		{Ms: 500_000, Window: 1, Kind: KindGap},
		{Ms: 503_000, Window: 1, Kind: KindGap}, // same window, 3 s apart: both kept
		{Ms: 500, Window: 0, Kind: KindCut},     // too close to the start
	}
	got := mergeBoundaries(bs, 4000, 2000, 1_000_000)
	var ms []int64
	for _, b := range got {
		ms = append(ms, b.Ms)
	}
	want := []int64{271_000, 401_000, 500_000, 503_000}
	if len(ms) != len(want) {
		t.Fatalf("got %v, want %v", ms, want)
	}
	for i := range want {
		if ms[i] != want[i] {
			t.Fatalf("got %v, want %v", ms, want)
		}
	}
}

func TestBuildTimeSpansCoverWholeMedia(t *testing.T) {
	spans := buildTimeSpans([]Boundary{{Ms: 10_010, Kind: KindCut}, {Ms: 25_500, Kind: KindGap}}, 40_123)
	if len(spans) != 3 || spans[0].StartMs != 0 || spans[0].Source != KindStart || spans[2].EndMs != 40_123 {
		t.Fatalf("got %+v", spans)
	}
	for i := 1; i < len(spans); i++ {
		if spans[i].StartMs != spans[i-1].EndMs {
			t.Fatalf("gap between spans %d and %d", i-1, i)
		}
	}
	if spans[1].Start != "00:00:10" || spans[2].End != "00:00:40" {
		t.Fatalf("strings %q %q", spans[1].Start, spans[2].End)
	}
}
