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

import (
	"slices"
	"testing"
)

var fps24 = FrameRate{24000, 1001}

func TestQuantize(t *testing.T) {
	tests := []struct {
		name string
		fps  FrameRate
		ms   int64
		want int64
	}{
		// 1001/24 ms per frame = 41.708 ms; 1000 ms rounds to frame 24 = 1001 ms.
		{"rounds to nearest frame", fps24, 1000, 1001},
		{"frame-aligned value unchanged", fps24, 1001, 1001},
		{"25 fps", FrameRate{25, 1}, 1010, 1000},
		{"invalid rate leaves ms unchanged", FrameRate{}, 1234, 1234},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.fps.quantize(tc.ms); got != tc.want {
				t.Errorf("%v.quantize(%d) = %d, want %d", tc.fps, tc.ms, got, tc.want)
			}
		})
	}
}

func TestPlanWindows(t *testing.T) {
	tests := []struct {
		name                           string
		contentLen, window, overlapSec int
		want                           []Window
	}{
		{"short media is one window", 350, 300, 60, []Window{{0, 350, 0, 350}}},
		{"exactly window+60 is one window", 360, 300, 60, []Window{{0, 360, 0, 360}}},
		{"window+61 splits in two", 361, 300, 60, []Window{{0, 300, 0, 270}, {240, 361, 270, 361}}},
		{"invalid window size", 1000, 0, 60, []Window{{0, 1000, 0, 1000}}},
		{"negative overlap", 1000, 300, -1, []Window{{0, 1000, 0, 1000}}},
		{"overlap >= window", 1000, 300, 300, []Window{{0, 1000, 0, 1000}}},
		{
			"long media: overlapping windows, cores split each overlap in the middle", 1000, 300, 60,
			[]Window{{0, 300, 0, 270}, {240, 540, 270, 510}, {480, 780, 510, 750}, {720, 1000, 750, 1000}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := planWindows(tc.contentLen, tc.window, tc.overlapSec)
			if !slices.Equal(got, tc.want) {
				t.Errorf("planWindows(%d, %d, %d) = %v, want %v", tc.contentLen, tc.window, tc.overlapSec, got, tc.want)
			}
		})
	}
}

func TestBuildCandidates(t *testing.T) {
	utts := []Utterance{{StartMs: 2000, EndMs: 5000}, {StartMs: 6000, EndMs: 9000}, {StartMs: 9200, EndMs: 12000}, {StartMs: 30000, EndMs: 31000}}
	tests := []struct {
		name     string
		cuts     []int64
		silences []Interval
		want     []Candidate
	}{
		{"pauses only", nil, nil, []Candidate{{5500, KindGap}, {21000, KindGap}}},
		{"cut inside speech is dropped", []int64{3000}, nil, []Candidate{{5500, KindGap}, {21000, KindGap}}},
		{"cut inside a pause replaces the pause midpoint", []int64{5500}, nil, []Candidate{{5500, KindCutGap}, {21000, KindGap}}},
		{"cut outside speech and outside pauses", []int64{45000}, nil, []Candidate{{5500, KindGap}, {21000, KindGap}, {45000, KindCut}}},
		{"silence inside speech is dropped", nil, []Interval{{7000, 7600}}, []Candidate{{5500, KindGap}, {21000, KindGap}}},
		{"silence outside speech", nil, []Interval{{40000, 41000}}, []Candidate{{5500, KindGap}, {21000, KindGap}, {40500, KindSilence}}},
		{"cut and cut+gap at the same point collapse to cut+gap", []int64{15400}, nil, []Candidate{{5500, KindGap}, {15400, KindCutGap}}},
		{"candidates within 1 s of the ends are dropped", []int64{500, 59500}, nil, []Candidate{{5500, KindGap}, {21000, KindGap}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Pauses: 5000-6000 (midpoint 5500), 9000-9200 (below minGapMs), 12000-30000 (midpoint 21000).
			got := buildCandidates(tc.cuts, tc.silences, utts, 300, 60000, FrameRate{})
			if !slices.Equal(got, tc.want) {
				t.Errorf("buildCandidates(cuts=%v, silences=%v) = %v, want %v", tc.cuts, tc.silences, got, tc.want)
			}
		})
	}
}

func TestSnapBoundary(t *testing.T) {
	cands := []Candidate{{9000, KindSilence}, {10200, KindGap}, {10600, KindGap}, {11400, KindCut}}
	tests := []struct {
		name      string
		ms, reach int64
		fps       FrameRate
		wantMs    int64
		wantKind  string
		wantDist  int64
	}{
		{"best kind wins over distance", 10000, 1500, FrameRate{}, 11400, KindCut, 1400},
		{"then nearest of the same kind", 10500, 800, FrameRate{}, 10600, KindGap, 100},
		{"silence when nothing better is in reach", 9100, 300, FrameRate{}, 9000, KindSilence, 100},
		{"no candidate: model time quantized to a frame", 30000, 1500, fps24, 29988, KindModel, 12},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ms, kind, dist := snapBoundary(tc.ms, cands, tc.reach, tc.fps)
			if ms != tc.wantMs || kind != tc.wantKind || dist != tc.wantDist {
				t.Errorf("snapBoundary(%d, reach=%d) = (%d, %q, %d), want (%d, %q, %d)", tc.ms, tc.reach, ms, kind, dist, tc.wantMs, tc.wantKind, tc.wantDist)
			}
		})
	}
}

func TestMergeBoundaries(t *testing.T) {
	const seam, minSeg, dur = 4000, 2000, 1_000_000
	tests := []struct {
		name string
		in   []Boundary
		want []int64
	}{
		{"unsorted input is sorted", []Boundary{{Ms: 500_000, Kind: KindCut}, {Ms: 100_000, Kind: KindCut}}, []int64{100_000, 500_000}},
		{"near the start or end is dropped", []Boundary{{Ms: 1999, Kind: KindCut}, {Ms: 2000, Kind: KindCut}, {Ms: dur - 2000, Kind: KindCut}, {Ms: dur - 1999, Kind: KindCut}}, []int64{2000, dur - 2000}},
		{"exact duplicate collapses", []Boundary{{Ms: 50_000, Window: 0, Kind: KindCut}, {Ms: 50_000, Window: 0, Kind: KindCut}}, []int64{50_000}},
		{"seam: neighbouring windows within 4 s, later better wins", []Boundary{{Ms: 268_000, Window: 0, Kind: KindModel}, {Ms: 271_000, Window: 1, Kind: KindCut}}, []int64{271_000}},
		{"seam: earlier better wins", []Boundary{{Ms: 268_000, Window: 0, Kind: KindCut}, {Ms: 271_000, Window: 1, Kind: KindGap}}, []int64{268_000}},
		{"seam: equal kind, smaller snap distance wins", []Boundary{{Ms: 268_000, Window: 0, Kind: KindGap, SnapDist: 900}, {Ms: 271_000, Window: 1, Kind: KindGap, SnapDist: 100}}, []int64{271_000}},
		{"same window 3 s apart: both kept", []Boundary{{Ms: 500_000, Window: 1, Kind: KindGap}, {Ms: 503_000, Window: 1, Kind: KindGap}}, []int64{500_000, 503_000}},
		{"shorter than min segment: better kept", []Boundary{{Ms: 400_000, Window: 1, Kind: KindGap}, {Ms: 401_000, Window: 1, Kind: KindCut}}, []int64{401_000}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []int64
			for _, b := range mergeBoundaries(slices.Clone(tc.in), seam, minSeg, dur) {
				got = append(got, b.Ms)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("mergeBoundaries(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestBuildTimeSpans(t *testing.T) {
	spans := buildTimeSpans([]Boundary{{Ms: 10_010, Kind: KindCut}, {Ms: 25_500, Kind: KindGap}}, 40_123)
	type span struct {
		start, end     string
		startMs, endMs int64
		src            string
	}
	var got []span
	for _, s := range spans {
		got = append(got, span{s.Start, s.End, s.StartMs, s.EndMs, s.Source})
	}
	want := []span{
		{"00:00:00", "00:00:10", 0, 10_010, KindStart},
		{"00:00:10", "00:00:25", 10_010, 25_500, KindCut},
		{"00:00:25", "00:00:40", 25_500, 40_123, KindGap},
	}
	if !slices.Equal(got, want) {
		t.Errorf("buildTimeSpans(2 boundaries, 40123) = %v, want %v", got, want)
	}

	spans = buildTimeSpans(nil, 5_000)
	if len(spans) != 1 || spans[0].StartMs != 0 || spans[0].EndMs != 5_000 {
		t.Errorf("buildTimeSpans(nil, 5000) = %+v, want one span [0, 5000]", spans)
	}
}
