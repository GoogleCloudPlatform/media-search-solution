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

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

func TestSegmentationDefaults(t *testing.T) {
	got := segmentationDefaults(cloud.Segmentation{Mode: SegmentationModeWindowed})
	want := cloud.Segmentation{
		Mode: SegmentationModeWindowed, WindowSeconds: 300, OverlapSeconds: 60, SnapWindowMs: 1500, SeamMergeMs: 4000,
		MinSegmentMs: 2000, SceneThreshold: "0.3", SilenceNoiseDb: -35, SilenceMinMs: 300,
	}
	if got != want {
		t.Errorf("segmentationDefaults(empty) = %+v, want %+v", got, want)
	}
	custom := cloud.Segmentation{WindowSeconds: 600, OverlapSeconds: 90, SnapWindowMs: 1000, SeamMergeMs: 3000,
		MinSegmentMs: 1000, SceneThreshold: "0.4", SilenceNoiseDb: -40, SilenceMinMs: 500}
	if got := segmentationDefaults(custom); got != custom {
		t.Errorf("segmentationDefaults(%+v) = %+v, want it unchanged", custom, got)
	}
	if got := segmentationDefaults(cloud.Segmentation{WindowSeconds: 300, OverlapSeconds: 300, SilenceNoiseDb: 5}); got.OverlapSeconds != 60 || got.SilenceNoiseDb != -35 {
		t.Errorf("segmentationDefaults(overlap=window, noise=+5) = %+v, want overlap 60 and noise -35", got)
	}
}

func TestTranscriptionDefaults(t *testing.T) {
	got := transcriptionDefaults(cloud.Transcription{Enabled: true, OverlapSeconds: -1})
	want := cloud.Transcription{Enabled: true, Model: "gemini-3.5-transcribe", MaxChunkSeconds: 840, OverlapSeconds: 15, MaxConcurrentChunks: 1}
	if got.Model != want.Model || got.MaxChunkSeconds != want.MaxChunkSeconds || got.OverlapSeconds != want.OverlapSeconds || got.MaxConcurrentChunks != want.MaxConcurrentChunks {
		t.Errorf("transcriptionDefaults(enabled, overlap=-1) = %+v, want %+v", got, want)
	}
}

func TestMergeWindowSummaries(t *testing.T) {
	windows := planWindows(600, 300, 60) // [0,300) core [0,270); [240,600) core [270,600)
	summaries := []*model.MediaSummary{
		{
			Title: "Film", Summary: "first window",
			Cast: []*model.CastMember{{CharacterName: "Ann", ActorName: "A. Actor"}},
			SegmentTimeStamps: []*model.TimeSpan{
				{Start: "00:00:00", End: "00:01:40"},
				{Start: "00:01:40", End: "00:04:28"}, // 100 s: in core, snapped to the cut at 101.0 s
				{Start: "00:04:28", End: "00:05:00"}, // 268 s: in core; the next window sees the same change at 271 s
			},
		},
		{
			Title: "ignored", Summary: "second window",
			Cast: []*model.CastMember{{CharacterName: "ann", ActorName: "a. actor"}, {CharacterName: "Bob", ActorName: "B. Actor"}},
			SegmentTimeStamps: []*model.TimeSpan{
				{Start: "00:00:00", End: "00:00:20"}, // window start: never a boundary
				{Start: "00:00:20", End: "00:00:31"}, // 260 s: outside this window's core (starts at 270 s)
				{Start: "00:00:31", End: "00:03:00"}, // 271 s: seam duplicate of 268 s, snapped to the cut at 271.2 s
				{Start: "00:03:00", End: "00:06:00"}, // 420 s: no candidate in reach, keeps the model time
			},
		},
	}
	cands := []Candidate{{101_000, KindCut}, {271_200, KindCut}}
	seg := segmentationDefaults(cloud.Segmentation{})
	got, stats := mergeWindowSummaries(windows, []int64{0, 240_000}, summaries, cands, seg, FrameRate{}, 600_000, 600)

	if got.Title != "Film" || got.Summary != "first window" || got.LengthInSeconds != 600 {
		t.Errorf("mergeWindowSummaries(...) metadata = (%q, %q, %d), want (\"Film\", \"first window\", 600)", got.Title, got.Summary, got.LengthInSeconds)
	}
	var cast []string
	for _, c := range got.Cast {
		cast = append(cast, c.CharacterName)
	}
	if want := []string{"Ann", "Bob"}; !slices.Equal(cast, want) {
		t.Errorf("mergeWindowSummaries(...) cast = %v, want %v (de-duplicated case-insensitively)", cast, want)
	}
	type span struct {
		startMs, endMs int64
		src            string
	}
	var spans []span
	for _, s := range got.SegmentTimeStamps {
		spans = append(spans, span{s.StartMs, s.EndMs, s.Source})
	}
	want := []span{{0, 101_000, KindStart}, {101_000, 271_200, KindCut}, {271_200, 420_000, KindCut}, {420_000, 600_000, KindModel}}
	if !slices.Equal(spans, want) {
		t.Errorf("mergeWindowSummaries(...) spans = %v, want %v", spans, want)
	}
	if stats.raw != 4 {
		t.Errorf("mergeWindowSummaries(...) raw boundaries = %d, want 4 (100, 268, 271, 420 s)", stats.raw)
	}
}

// TestMergeWindowSummariesTimeOrigin merges a window sent as a range inside the
// whole file (model times from the window start) and the same window sent as a
// clip from a keyframe 3.5 s before it (model times from the keyframe): with
// each request's time origin, both give the same boundaries.
func TestMergeWindowSummariesTimeOrigin(t *testing.T) {
	windows := planWindows(600, 300, 60) // [0,300) core [0,270); [240,600) core [270,600)
	first := &model.MediaSummary{SegmentTimeStamps: []*model.TimeSpan{
		{Start: "00:00:00", End: "00:01:40"},
		{Start: "00:01:40", End: "00:05:00"}, // 100 s: snapped to the cut at 101.0 s
	}}
	wholeFile := []*model.TimeSpan{
		{Start: "00:00:00", End: "00:00:31"},
		{Start: "00:00:31", End: "00:03:00"}, // 271 s
		{Start: "00:03:00", End: "00:06:00"}, // 420 s
	}
	fromKeyframe := []*model.TimeSpan{
		{Start: "00:00:00", End: "00:00:02"},
		{Start: "00:00:02", End: "00:00:35"}, // 238.5 s: in the lead-in, before the core
		{Start: "00:00:35", End: "00:03:04"}, // 271.5 s
		{Start: "00:03:04", End: "00:06:04"}, // 420.5 s
	}
	cands := []Candidate{{101_000, KindCut}, {271_200, KindCut}, {420_000, KindSilence}}
	seg := segmentationDefaults(cloud.Segmentation{})
	starts := func(origin int64, second []*model.TimeSpan) []int64 {
		got, _ := mergeWindowSummaries(windows, []int64{0, origin}, []*model.MediaSummary{first, {SegmentTimeStamps: second}}, cands, seg, FrameRate{}, 600_000, 600)
		var out []int64
		for _, s := range got.SegmentTimeStamps {
			out = append(out, s.StartMs)
		}
		return out
	}
	want := []int64{0, 101_000, 271_200, 420_000}
	if got := starts(240_000, wholeFile); !slices.Equal(got, want) {
		t.Errorf("range inside the whole file (origin 240 s): segment starts %v, want %v", got, want)
	}
	if got := starts(236_500, fromKeyframe); !slices.Equal(got, want) {
		t.Errorf("clip from the keyframe (origin 236.5 s): segment starts %v, want %v", got, want)
	}
	// Timing the clip's answer from the window start instead puts its boundaries
	// 3.5 s late, out of reach of the cut at 271.2 s.
	if got := starts(240_000, fromKeyframe); slices.Equal(got, want) {
		t.Errorf("clip timed from the window start: segment starts %v, want them to differ from %v", got, want)
	}
}
