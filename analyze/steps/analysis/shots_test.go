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
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

var fps2997 = FrameRate{30000, 1001}

func testShots(guard bool) cloud.Shots {
	return shotsDefaults(cloud.Shots{Enabled: true, MotionGuard: guard}, cloud.Segmentation{SceneThreshold: "0.3"})
}

// handheldRun is the scene-score scan of 6 s from a public-domain film (D.O.A.,
// 1949) where the camera follows a man running through a street. The copy repeats
// each frame five times, so every new frame (every 0.167 s) scores 0.15-0.21
// against the one before: camera motion, not cuts. A real cut follows at 2000.031 s.
var handheldRun = []CutScore{
	{1994192, 0.089}, {1994359, 0.097}, {1994526, 0.090}, {1994693, 0.115}, {1995026, 0.089}, {1995193, 0.089},
	{1995360, 0.084}, {1995527, 0.091}, {1995694, 0.091}, {1995861, 0.113}, {1996027, 0.128}, {1996194, 0.141},
	{1996361, 0.162}, {1996528, 0.174}, {1996695, 0.160}, {1996862, 0.162}, {1997028, 0.190}, {1997195, 0.198},
	{1997362, 0.210}, {1997529, 0.211}, {1997696, 0.186}, {1997863, 0.192}, {1998029, 0.180}, {1998196, 0.168},
	{1998363, 0.153}, {1998530, 0.132}, {1998697, 0.106}, {1998864, 0.091}, {1999030, 0.083},
	{2000031, 0.456}, {2000065, 0.186}, {2000198, 0.094},
}

func TestParseCutScores(t *testing.T) {
	stderr := strings.Join([]string{
		"[Parsed_metadata_2 @ 0x55] frame:0    pts:1001    pts_time:0.0333667",
		"[Parsed_metadata_2 @ 0x55] lavfi.scene_score=1.000000",
		"[Parsed_metadata_2 @ 0x55] frame:1    pts:120120  pts_time:4.004",
		"[Parsed_metadata_2 @ 0x55] lavfi.scene_score=0.413095",
		"frame=  300 fps=0.0 q=-0.0 size=N/A time=00:00:10.01 bitrate=N/A speed=20x",
		"[Parsed_metadata_2 @ 0x55] lavfi.scene_score=0.9", // no pts_time before it: ignored
		"[Parsed_metadata_2 @ 0x55] frame:2    pts:240240  pts_time:8.008",
		"[Parsed_metadata_2 @ 0x55] lavfi.scene_score=0.152000",
		// A progress line ends in a carriage return, so the next log line can
		// share its physical line (copied from a real run).
		"frame=    8 fps=8.0 q=-0.0 size=N/A time=00:00:45.28 bitrate=N/A speed=45.3x elapsed=0:00:01.00    \r" +
			"[Parsed_metadata_2 @ 0x7f6a80010800] frame:8    pts:640000  pts_time:50",
		"[Parsed_metadata_2 @ 0x7f6a80010800] lavfi.scene_score=0.351234\r",
	}, "\n")
	got := parseCutScores(stderr)
	want := []CutScore{{33, 1.0}, {4004, 0.413095}, {8008, 0.152}, {50000, 0.351234}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseCutScores() = %v, want %v", got, want)
	}
	// Snapping keeps the cuts the old select=gt(scene,0.3) pass found.
	if got, want := cutsAbove(got, 0.3), []int64{33, 4004, 50000}; !slices.Equal(got, want) {
		t.Errorf("cutsAbove(0.3) = %v, want %v", got, want)
	}
}

func TestShotsDefaults(t *testing.T) {
	got := shotsDefaults(cloud.Shots{}, cloud.Segmentation{SceneThreshold: "0.3"})
	want := cloud.Shots{ScoreFloor: 0.08, CutThreshold: 0.15, MinShotMs: 500, MotionNeighbours: 3, MotionWindowMs: 500, MotionScore: 0.12}
	if got != want {
		t.Errorf("shotsDefaults(zero) = %+v, want %+v", got, want)
	}
	// The floor never sits above a threshold that reads the stored scores, and the
	// guard can't count frames below the floor.
	got = shotsDefaults(cloud.Shots{ScoreFloor: 0.5, CutThreshold: 0.2, MotionScore: 0.05}, cloud.Segmentation{SceneThreshold: "0.3"})
	if got.ScoreFloor != 0.2 || got.MotionScore != 0.2 {
		t.Errorf("shotsDefaults(floor 0.5, cut 0.2, motion 0.05): floor %v, motion %v; want 0.2, 0.2", got.ScoreFloor, got.MotionScore)
	}
}

func TestShotCutsMotionGuard(t *testing.T) {
	// With the guard, the handheld run is one shot: only the real cut remains.
	if got, want := shotCuts(handheldRun, testShots(true), 0.3, fps2997), []int64{fps2997.quantize(2000031)}; !slices.Equal(got, want) {
		t.Errorf("guarded shotCuts(handheld run) = %v, want %v", got, want)
	}
	// Without it, the moving camera makes a "cut" every 0.5 s.
	unguarded := shotCuts(handheldRun, testShots(false), 0.3, fps2997)
	want := []int64{1996361, 1996862, 1997362, 1997863, 1998363, 2000031}
	for i := range want {
		want[i] = fps2997.quantize(want[i])
	}
	if !slices.Equal(unguarded, want) {
		t.Errorf("unguarded shotCuts(handheld run) = %v, want %v", unguarded, want)
	}
}

// charadeTheatre is the scene-score scan of 8 s from a public-domain film
// (Charade, 1963), the dark theatre scene near the end. It has four cuts
// (checked by eye on the frames either side); two of them score only 0.243 and
// 0.205 because both shots are dark, so a 0.3 threshold misses them. The
// frames 40 ms from a cut belong to it, and 6443.28 s (0.117) is not a cut.
var charadeTheatre = []CutScore{
	{6439760, 0.528302}, {6441480, 0.120025}, {6441520, 0.242686}, {6443280, 0.116942},
	{6444680, 0.204968}, {6447920, 0.458597}, {6447960, 0.125025},
}

func TestShotCutsKeepsSoftCuts(t *testing.T) {
	fps25 := FrameRate{25, 1}
	// Nothing else scores near the soft cuts, so the guard keeps them.
	if got, want := shotCuts(charadeTheatre, testShots(true), 0.3, fps25), []int64{6439760, 6441520, 6444680, 6447920}; !slices.Equal(got, want) {
		t.Errorf("shotCuts(Charade theatre) = %v, want %v", got, want)
	}
	// The snapping cuts (above 0.3) miss them.
	if got, want := cutsAbove(charadeTheatre, 0.3), []int64{6439760, 6447920}; !slices.Equal(got, want) {
		t.Errorf("cutsAbove(Charade theatre, 0.3) = %v, want %v", got, want)
	}
}

func TestShotCutsRules(t *testing.T) {
	frames := []CutScore{
		{700000, 0.200}, {700040, 0.160}, // two frames of one cut: counted once
		{705000, 0.140},                  // below the cut threshold
		{709000, 0.350}, {709200, 0.180}, // a strong cut, then a frame 0.2 s later: one cut
		{712000, 0.120}, {712167, 0.160}, {712334, 0.130}, {712501, 0.125}, // a weak frame in motion: dropped
	}
	got := shotCuts(frames, testShots(true), 0.3, FrameRate{})
	if want := []int64{700000, 709000}; !slices.Equal(got, want) {
		t.Errorf("shotCuts() = %v, want %v", got, want)
	}
}

func TestBuildShotList(t *testing.T) {
	spans := []*model.TimeSpan{
		{StartMs: 0, EndMs: 10_000, Source: KindStart},
		{StartMs: 10_000, EndMs: 20_000, Source: KindCut},
		{StartMs: 20_000, EndMs: 30_000, Source: KindGap},
		{StartMs: 30_000, EndMs: 31_000, Source: KindSilence},
	}
	// 9_800 and 10_300 sit within 500 ms of the segment boundary at 10_000, and
	// 20_000 is the boundary itself: none of them starts a shot.
	cuts := []int64{3_000, 9_800, 10_300, 15_000, 20_000, 25_000}
	got := buildShotList(spans, cuts, 500)
	want := []SegmentShots{
		{Sequence: 1, StartMs: 0, EndMs: 10_000, Shots: []Shot{
			{1, 0, 3_000, TransitionStart, TransitionCut},
			{2, 3_000, 10_000, TransitionCut, TransitionCut},
		}},
		{Sequence: 2, StartMs: 10_000, EndMs: 20_000, Shots: []Shot{
			{1, 10_000, 15_000, TransitionCut, TransitionCut},
			{2, 15_000, 20_000, TransitionCut, TransitionSegment},
		}},
		{Sequence: 3, StartMs: 20_000, EndMs: 30_000, Shots: []Shot{
			{1, 20_000, 25_000, TransitionSegment, TransitionCut},
			{2, 25_000, 30_000, TransitionCut, TransitionSegment},
		}},
		{Sequence: 4, StartMs: 30_000, EndMs: 31_000, Shots: []Shot{
			{1, 30_000, 31_000, TransitionSegment, TransitionEnd},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("buildShotList() =\n%+v\nwant\n%+v", got, want)
	}
	// Every shot lies inside its segment, and the shots tile it.
	for _, s := range got {
		if s.Shots[0].StartMs != s.StartMs || s.Shots[len(s.Shots)-1].EndMs != s.EndMs {
			t.Errorf("segment %d: shots don't tile [%d, %d)", s.Sequence, s.StartMs, s.EndMs)
		}
		for i := 1; i < len(s.Shots); i++ {
			if s.Shots[i].StartMs != s.Shots[i-1].EndMs {
				t.Errorf("segment %d: gap or overlap before shot %d", s.Sequence, s.Shots[i].Index)
			}
		}
	}
}
