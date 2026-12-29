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
			got := buildCandidates(cutCandidates(tc.cuts), tc.silences, utts, 300, 60000, FrameRate{}, false, false)
			if !slices.Equal(got, tc.want) {
				t.Errorf("buildCandidates(cuts=%v, silences=%v) = %v, want %v", tc.cuts, tc.silences, got, tc.want)
			}
		})
	}
}

func TestBuildCandidatesCollapseAndQuantize(t *testing.T) {
	pauseUtts := []Utterance{{StartMs: 10_000, EndMs: 15_000}, {StartMs: 16_000, EndMs: 20_000}} // pause 15000-16000
	tests := []struct {
		name     string
		cuts     []int64
		silences []Interval
		utts     []Utterance
		fps      FrameRate
		want     []Candidate
	}{
		{"earlier better kind kept over a silence 400 ms later", []int64{30_000}, []Interval{{30_200, 30_600}}, nil, FrameRate{}, []Candidate{{30_000, KindCut}}},
		{"later better kind replaces a silence 300 ms earlier", []int64{30_300}, []Interval{{29_800, 30_200}}, nil, FrameRate{}, []Candidate{{30_300, KindCut}}},
		{"points 500 ms apart are both kept", []int64{30_000}, []Interval{{30_300, 30_700}}, nil, FrameRate{}, []Candidate{{30_000, KindCut}, {30_500, KindSilence}}},
		{"cut+gap beats a plain cut 400 ms later in the same pause", []int64{15_200, 15_600}, nil, pauseUtts, FrameRate{}, []Candidate{{15_200, KindCutGap}}},
		// At 24000/1001 fps, 5000 and 5020 ms both round to frame 120 (5005 ms) and collapse.
		{"real frame rate: quantized before de-duplication", []int64{5_000, 5_020, 7_000}, nil, nil, fps24, []Candidate{{5_005, KindCut}, {7_007, KindCut}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildCandidates(cutCandidates(tc.cuts), tc.silences, tc.utts, 300, 60_000, tc.fps, false, false)
			if !slices.Equal(got, tc.want) {
				t.Errorf("buildCandidates(cuts=%v, silences=%v, fps=%v) = %v, want %v", tc.cuts, tc.silences, tc.fps, got, tc.want)
			}
		})
	}
}

func TestBuildCandidatesTransitions(t *testing.T) {
	utts := []Utterance{{StartMs: 2000, EndMs: 5000}, {StartMs: 6000, EndMs: 9000}} // pause 5000-6000

	t.Run("speech toggle tags +speech and leaves gap/silence outside speech", func(t *testing.T) {
		trans := []Candidate{{3000, KindCut}, {4000, KindDissolve}}
		sils := []Interval{{3200, 3800}} // midpoint 3500 inside utterance
		gotOn := buildCandidates(trans, sils, utts, 300, 60_000, FrameRate{}, true, true)
		wantOn := []Candidate{{3000, "cut+speech"}, {4000, "dissolve+speech"}, {5500, KindGap}}
		if !slices.Equal(gotOn, wantOn) {
			t.Errorf("allowInSpeech=true: got %v, want %v", gotOn, wantOn)
		}
		gotOff := buildCandidates(trans, sils, utts, 300, 60_000, FrameRate{}, false, true)
		wantOff := []Candidate{{5500, KindGap}}
		if !slices.Equal(gotOff, wantOff) {
			t.Errorf("allowInSpeech=false: got %v, want %v", gotOff, wantOff)
		}
		// 100 ms guard: 2100 ms is NOT strictly inside (2000+100, 5000-100).
		gotEdge := buildCandidates([]Candidate{{2100, KindCut}, {2101, KindCut}}, nil, utts, 300, 60_000, FrameRate{}, false, true)
		wantEdge := []Candidate{{2100, KindCut}, {5500, KindGap}}
		if !slices.Equal(gotEdge, wantEdge) {
			t.Errorf("100 ms guard: got %v, want %v", gotEdge, wantEdge)
		}
	})

	t.Run("pause promotion keeps cut+gap over fade in same pause", func(t *testing.T) {
		// Fade precedes cut by 300 ms inside the pause; both promote to +gap,
		// then 500 ms collapse keeps cut+gap.
		trans := []Candidate{{5200, KindFade}, {5500, KindCut}}
		got := buildCandidates(trans, nil, utts, 300, 60_000, FrameRate{}, true, true)
		want := []Candidate{{5500, KindCutGap}}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("promoteAllInPause=false preserves v1.2.0 single-promotion per pause even if unsorted", func(t *testing.T) {
		longPause := []Utterance{{StartMs: 2000, EndMs: 5000}, {StartMs: 10000, EndMs: 12000}}
		got := buildCandidates(cutCandidates([]int64{8000, 6000}), nil, longPause, 300, 60_000, FrameRate{}, false, false)
		want := []Candidate{{6000, KindCutGap}, {8000, KindCut}}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("tiePriority orders all transition kinds cleanly with soft_cut beating fade+gap", func(t *testing.T) {
		// Each group must strictly beat the next group; kinds inside a group tie.
		groups := [][]string{
			{KindCutGap},
			{KindCut},
			{"soft_cut+gap"},
			{KindSoftCut},
			{"fade+gap", "dissolve+gap"},
			{KindFade, KindDissolve},
			{"cut+speech"},
			{"soft_cut+speech"},
			{"fade+speech", "dissolve+speech"},
		}
		for i := range groups {
			for _, k := range groups[i][1:] {
				if tiePriority(k) != tiePriority(groups[i][0]) {
					t.Errorf("tiePriority(%q)=%d != tiePriority(%q)=%d", k, tiePriority(k), groups[i][0], tiePriority(groups[i][0]))
				}
			}
			if i > 0 && tiePriority(groups[i-1][0]) >= tiePriority(groups[i][0]) {
				t.Errorf("tiePriority(%q)=%d should be < tiePriority(%q)=%d", groups[i-1][0], tiePriority(groups[i-1][0]), groups[i][0], tiePriority(groups[i][0]))
			}
		}
	})

	t.Run("outside-speech transition beats inside-speech transition on collapse", func(t *testing.T) {
		// 1950 is outside speech (fade); 2200 is inside speech (cut+speech), 250 ms later.
		trans := []Candidate{{1950, KindFade}, {2200, KindCut}}
		got := buildCandidates(trans, nil, utts, 300, 60_000, FrameRate{}, true, true)
		want := []Candidate{{1950, KindFade}, {5500, KindGap}}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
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
			ms, kind, dist := snapBoundary(tc.ms, cands, tc.reach, tc.reach, tc.fps)
			if ms != tc.wantMs || kind != tc.wantKind || dist != tc.wantDist {
				t.Errorf("snapBoundary(%d, reach=%d) = (%d, %q, %d), want (%d, %q, %d)", tc.ms, tc.reach, ms, kind, dist, tc.wantMs, tc.wantKind, tc.wantDist)
			}
		})
	}
}

func TestSnapBoundaryTransitions(t *testing.T) {
	tests := []struct {
		name     string
		ms       int64
		cands    []Candidate
		transMs  int64
		fallback int64
		wantMs   int64
		wantKind string
		wantDist int64
	}{
		{
			"dissolve at +4 s beats gap at +0.1 s",
			10_000, []Candidate{{10_100, KindGap}, {14_000, KindDissolve}}, 5000, 1500,
			14_000, KindDissolve, 4000,
		},
		{
			"gap at +4 s is ignored past fallback reach",
			10_000, []Candidate{{14_000, KindGap}}, 5000, 1500,
			10_000, KindModel, 0,
		},
		{
			"dissolve at +0.3 s beats strong cut at +4 s",
			10_000, []Candidate{{10_300, KindDissolve}, {14_000, KindCut}}, 5000, 1500,
			10_300, KindDissolve, 300,
		},
		{
			"equal distance: cut beats dissolve even when later",
			10_000, []Candidate{{9_000, KindDissolve}, {11_000, KindCut}}, 5000, 1500,
			11_000, KindCut, 1000,
		},
		{
			"equal distance: cut+gap beats cut",
			10_000, []Candidate{{9_000, KindCut}, {11_000, KindCutGap}}, 5000, 1500,
			11_000, KindCutGap, 1000,
		},
		{
			"equal distance: cut beats cut+speech",
			10_000, []Candidate{{9_000, "cut+speech"}, {11_000, KindCut}}, 5000, 1500,
			11_000, KindCut, 1000,
		},
		{
			"equal distance: soft_cut beats fade+gap",
			10_000, []Candidate{{9_000, "fade+gap"}, {11_000, KindSoftCut}}, 5000, 1500,
			11_000, KindSoftCut, 1000,
		},
		{
			"equal distance: fade beats cut+speech",
			10_000, []Candidate{{9_000, "cut+speech"}, {11_000, KindFade}}, 5000, 1500,
			11_000, KindFade, 1000,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ms, kind, dist := snapBoundary(tc.ms, tc.cands, tc.transMs, tc.fallback, FrameRate{})
			if ms != tc.wantMs || kind != tc.wantKind || dist != tc.wantDist {
				t.Errorf("snapBoundary(%d) = (%d, %q, %d), want (%d, %q, %d)", tc.ms, ms, kind, dist, tc.wantMs, tc.wantKind, tc.wantDist)
			}
		})
	}
}

func TestMergeBoundaries(t *testing.T) {
	const seam, minSeg, dur = 4000, 2000, 1_000_000
	tests := []struct {
		name string
		in   []Boundary
		want []Boundary
	}{
		{
			"unsorted input is sorted",
			[]Boundary{{Ms: 500_000, Window: 1, Kind: KindCut, SnapDist: 10}, {Ms: 100_000, Window: 0, Kind: KindGap, SnapDist: 20}},
			[]Boundary{{Ms: 100_000, Window: 0, Kind: KindGap, SnapDist: 20}, {Ms: 500_000, Window: 1, Kind: KindCut, SnapDist: 10}},
		},
		{
			"near the start or end is dropped",
			[]Boundary{{Ms: 1999, Kind: KindCut}, {Ms: 2000, Kind: KindCut}, {Ms: dur - 2000, Kind: KindGap}, {Ms: dur - 1999, Kind: KindCut}},
			[]Boundary{{Ms: 2000, Kind: KindCut}, {Ms: dur - 2000, Kind: KindGap}},
		},
		{
			"exact duplicate collapses to the first",
			[]Boundary{{Ms: 50_000, Window: 0, Kind: KindCut, SnapDist: 5}, {Ms: 50_000, Window: 0, Kind: KindCut, SnapDist: 5}},
			[]Boundary{{Ms: 50_000, Window: 0, Kind: KindCut, SnapDist: 5}},
		},
		{
			"seam: neighbouring windows within 4 s, later better wins",
			[]Boundary{{Ms: 268_000, Window: 0, Kind: KindModel}, {Ms: 271_000, Window: 1, Kind: KindCut, SnapDist: 300}},
			[]Boundary{{Ms: 271_000, Window: 1, Kind: KindCut, SnapDist: 300}},
		},
		{
			"seam: earlier better wins",
			[]Boundary{{Ms: 268_000, Window: 0, Kind: KindCut, SnapDist: 700}, {Ms: 271_000, Window: 1, Kind: KindGap}},
			[]Boundary{{Ms: 268_000, Window: 0, Kind: KindCut, SnapDist: 700}},
		},
		{
			"seam: equal kind, smaller snap distance wins",
			[]Boundary{{Ms: 268_000, Window: 0, Kind: KindGap, SnapDist: 900}, {Ms: 271_000, Window: 1, Kind: KindGap, SnapDist: 100}},
			[]Boundary{{Ms: 271_000, Window: 1, Kind: KindGap, SnapDist: 100}},
		},
		{
			"seam: exactly 4 s apart is not merged",
			[]Boundary{{Ms: 268_000, Window: 0, Kind: KindGap}, {Ms: 272_000, Window: 1, Kind: KindCut}},
			[]Boundary{{Ms: 268_000, Window: 0, Kind: KindGap}, {Ms: 272_000, Window: 1, Kind: KindCut}},
		},
		{
			"same window 3 s apart: both kept",
			[]Boundary{{Ms: 500_000, Window: 1, Kind: KindGap}, {Ms: 503_000, Window: 1, Kind: KindSilence}},
			[]Boundary{{Ms: 500_000, Window: 1, Kind: KindGap}, {Ms: 503_000, Window: 1, Kind: KindSilence}},
		},
		{
			"shorter than min segment: better kept",
			[]Boundary{{Ms: 400_000, Window: 1, Kind: KindGap, SnapDist: 50}, {Ms: 401_000, Window: 1, Kind: KindCut, SnapDist: 400}},
			[]Boundary{{Ms: 401_000, Window: 1, Kind: KindCut, SnapDist: 400}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeBoundaries(slices.Clone(tc.in), seam, minSeg, dur)
			if !slices.Equal(got, tc.want) {
				t.Errorf("mergeBoundaries(%+v) = %+v, want %+v", tc.in, got, tc.want)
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
