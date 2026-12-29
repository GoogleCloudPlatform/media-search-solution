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
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

var fps2997 = FrameRate{30000, 1001}

func testShots(guard bool) cloud.Shots {
	return shotsDefaults(cloud.Shots{Enabled: true, MotionGuard: guard}, cloud.Segmentation{SceneThreshold: "0.3"})
}

// quantized returns the frame starts of times at fps.
func quantized(fps FrameRate, times ...int64) []int64 {
	out := make([]int64, len(times))
	for i, ms := range times {
		out[i] = fps.quantize(ms)
	}
	return out
}

// handheldRun is the raw scene-score scan (every frame scoring 0.08 or more) of
// 6 s from a public-domain film (D.O.A., 1949) where the camera follows a man
// running through a street. The copy is 24 fps film in 29.97 fps video, so it
// repeats one frame in every five. ffmpeg's scene score is the change in the
// difference between frames, and a repeat differs from the frame before it by
// almost nothing, so the frame after each repeat (every 0.167 s) scores its
// whole difference, 0.15-0.21 while the camera moves: camera motion, not cuts.
// The frames in between score below 0.08. At 2000.031 s a very fast dissolve
// (labelled by hand) changes the shot.
var handheldRun = []CutScore{
	{1994192, 0.089}, {1994359, 0.097}, {1994526, 0.090}, {1994693, 0.115}, {1995026, 0.089}, {1995193, 0.089},
	{1995360, 0.084}, {1995527, 0.091}, {1995694, 0.091}, {1995861, 0.113}, {1996027, 0.128}, {1996194, 0.141},
	{1996361, 0.162}, {1996528, 0.174}, {1996695, 0.160}, {1996862, 0.162}, {1997028, 0.190}, {1997195, 0.198},
	{1997362, 0.210}, {1997529, 0.211}, {1997696, 0.186}, {1997863, 0.192}, {1998029, 0.180}, {1998196, 0.168},
	{1998363, 0.153}, {1998530, 0.132}, {1998697, 0.106}, {1998864, 0.091}, {1999030, 0.083},
	{2000031, 0.456}, {2000065, 0.186}, {2000198, 0.094},
}

// handheldRunDedup is the same 6 s scanned after the repeated frames are
// dropped (dedupFilter), so every frame is scored against the previous frame
// kept: the camera's steady movement no longer spikes, and only the dissolve's
// two frames score 0.08 or more.
var handheldRunDedup = []CutScore{{2000031, 0.429439}, {2000065, 0.186398}}

func TestParseCutScores(t *testing.T) {
	// Lines from the de-duplicated metadata=print file of a real ffmpeg 7.0.2 run
	// on D.O.A. (frame: counts the frames printed). The handheld run between
	// 1990.2 and 2000.0 s scores below the floor once repeated frames are dropped.
	file := strings.Join([]string{
		"frame:284  pts:59700641 pts_time:1990.021367",
		"lavfi.scene_score=0.107327",
		"frame:285  pts:59705646 pts_time:1990.1882",
		"lavfi.scene_score=0.084747",
		"frame:286  pts:60000941 pts_time:2000.031367",
		"lavfi.scene_score=0.429439",
		"frame:287  pts:60001942 pts_time:2000.064733",
		"lavfi.scene_score=0.186398",
		"frame:288  pts:60468408 pts_time:2015.6136",
		"lavfi.scene_score=0.523755",
		"",
	}, "\n")
	got := parseCutScores(file)
	want := []CutScore{{1990021, 0.107327}, {1990188, 0.084747}, {2000031, 0.429439}, {2000065, 0.186398}, {2015614, 0.523755}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseCutScores(file) = %v, want %v", got, want)
	}
	// The same lines as logged without file= (with a prefix) parse the same,
	// and a score without a time before it is ignored.
	logged := strings.Join([]string{
		"[Parsed_metadata_2 @ 0x55] frame:0    pts:1001    pts_time:0.0333667",
		"[Parsed_metadata_2 @ 0x55] lavfi.scene_score=1.000000",
		"[Parsed_metadata_2 @ 0x55] lavfi.scene_score=0.9",
		"[Parsed_metadata_2 @ 0x55] frame:1    pts:120120  pts_time:4.004",
		"[Parsed_metadata_2 @ 0x55] lavfi.scene_score=0.413095\r",
	}, "\n")
	if got, want := parseCutScores(logged), []CutScore{{33, 1.0}, {4004, 0.413095}}; !reflect.DeepEqual(got, want) {
		t.Errorf("parseCutScores(logged lines) = %v, want %v", got, want)
	}
	if got := parseCutScores(""); got == nil || len(got) != 0 {
		t.Errorf("parseCutScores(empty file) = %#v, want an empty, non-nil list", got)
	}
	// Scientific notation, negative pre-roll PTS, and N/A headers.
	edge := strings.Join([]string{
		"frame:0 pts:1 pts_time:1e-05",
		"lavfi.scene_score=0.25",
		"frame:1 pts:-1 pts_time:-0.033367",
		"lavfi.scene_score=0.40",
		"frame:2 pts:2 pts_time:2.0",
		"frame:3 pts:N/A pts_time:N/A",
		"lavfi.scene_score=0.90",
	}, "\n")
	if got, want := parseCutScores(edge), []CutScore{{0, 0.25}}; !reflect.DeepEqual(got, want) {
		t.Errorf("parseCutScores(edge) = %v, want %v", got, want)
	}
}

func TestCutArgs(t *testing.T) {
	// All four combinations of (dedup, snapTransitions).
	media := "/mnt/bucket/My Film.mp4"
	thumb := "/tmp/cuts-1/thumbs.gray"
	cases := []struct {
		name      string
		dedup     bool
		snap      bool
		wantGraph string
		wantArgs  []string
	}{
		{
			"raw only", false, false,
			`[0:v]scale=320:-2,select=gte(scene\,0.08),metadata=print:file=/tmp/cuts-1/raw.txt[raw]`,
			[]string{"-v", "error", "-i", media, "-filter_complex", "", "-map", "[raw]", "-f", "null", "-"},
		},
		{
			"dedup only", true, false,
			`[0:v]scale=320:-2,split=2[r][d];[r]select=gte(scene\,0.08),metadata=print:file=/tmp/cuts-1/raw.txt[raw];[d]mpdecimate=max=1,select=gte(scene\,0.08),metadata=print:file=/tmp/cuts-1/dedup.txt[dedup]`,
			[]string{"-v", "error", "-i", media, "-filter_complex", "", "-map", "[raw]", "-f", "null", "-", "-map", "[dedup]", "-f", "null", "-"},
		},
		{
			"raw + thumbs", false, true,
			`[0:v]scale=320:-2,split=2[r][t];[r]select=gte(scene\,0.08),metadata=print:file=/tmp/cuts-1/raw.txt[raw];[t]fps=8:start_time=0,scale=32:24,format=gray[thb]`,
			[]string{"-v", "error", "-i", media, "-filter_complex", "", "-map", "[raw]", "-f", "null", "-", "-map", "[thb]", "-f", "rawvideo", thumb},
		},
		{
			"dedup + thumbs", true, true,
			`[0:v]scale=320:-2,split=3[r][d][t];[r]select=gte(scene\,0.08),metadata=print:file=/tmp/cuts-1/raw.txt[raw];[d]mpdecimate=max=1,select=gte(scene\,0.08),metadata=print:file=/tmp/cuts-1/dedup.txt[dedup];[t]fps=8:start_time=0,scale=32:24,format=gray[thb]`,
			[]string{"-v", "error", "-i", media, "-filter_complex", "", "-map", "[raw]", "-f", "null", "-", "-map", "[dedup]", "-f", "null", "-", "-map", "[thb]", "-f", "rawvideo", thumb},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dedupFile := ""
			if tc.dedup {
				dedupFile = "/tmp/cuts-1/dedup.txt"
			}
			graph := cutGraph(0.08, "/tmp/cuts-1/raw.txt", dedupFile, tc.snap)
			if graph != tc.wantGraph {
				t.Errorf("cutGraph(%v, %v) =\n%s\nwant\n%s", tc.dedup, tc.snap, graph, tc.wantGraph)
			}
			vals := []string{media, graph}
			if tc.snap {
				vals = append(vals, thumb)
			}
			args, err := common.BuildCommandArgs(cutPassArgs(tc.dedup, tc.snap), vals...)
			if err != nil {
				t.Fatal(err)
			}
			tc.wantArgs[5] = tc.wantGraph
			if !slices.Equal(args, tc.wantArgs) {
				t.Errorf("cutPassArgs(%v, %v) = %q, want %q", tc.dedup, tc.snap, args, tc.wantArgs)
			}
		})
	}
}

func TestDetectCutsRejectsUnsafeTempDir(t *testing.T) {
	// The score files are named inside the filter graph, so a temporary
	// directory with filter graph syntax in it is refused before ffmpeg runs.
	dir := filepath.Join(t.TempDir(), "a b")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", dir)
	t.Setenv("FFMPEG_PATH", filepath.Join(dir, "no-ffmpeg"))
	if _, err := detectCuts("/mnt/bucket/video.mp4", 0.08, true, nil); err == nil || !strings.Contains(err.Error(), "filter graph") {
		t.Errorf("detectCuts with TMPDIR %q: error %v, want one about the filter graph", dir, err)
	}
}

func TestShotsDefaults(t *testing.T) {
	got := shotsDefaults(cloud.Shots{}, cloud.Segmentation{SceneThreshold: "0.3"})
	want := cloud.Shots{ScoreFloor: 0.08, CutThreshold: 0.12, MinShotMs: 500, MotionNeighbours: 3, MotionWindowMs: 500, MotionScore: 0.12}
	if got != want {
		t.Errorf("shotsDefaults(zero) = %+v, want %+v", got, want)
	}
	// The floor never sits above a threshold that reads the stored scores, and the
	// guard can't count frames below the floor.
	got = shotsDefaults(cloud.Shots{ScoreFloor: 0.5, CutThreshold: 0.2, MotionScore: 0.05}, cloud.Segmentation{SceneThreshold: "0.3"})
	if got.ScoreFloor != 0.2 || got.MotionScore != 0.2 {
		t.Errorf("shotsDefaults(floor 0.5, cut 0.2, motion 0.05): floor %v, motion %v; want 0.2, 0.2", got.ScoreFloor, got.MotionScore)
	}
	// Non-positive scene_threshold must not clamp ScoreFloor <= 0, and NewConfig defaults MotionGuard to true.
	got = shotsDefaults(cloud.Shots{}, cloud.Segmentation{SceneThreshold: "0"})
	if got.ScoreFloor != 0.08 {
		t.Errorf("shotsDefaults(scene_threshold=0): ScoreFloor %v, want 0.08", got.ScoreFloor)
	}
	if !cloud.NewConfig().Shots.MotionGuard {
		t.Errorf("NewConfig().Shots.MotionGuard = false, want true")
	}
	// With snap_transitions enabled, score_floor also stays at or below soft_cut_threshold.
	got = shotsDefaults(cloud.Shots{ScoreFloor: 0.2, CutThreshold: 0.2}, cloud.Segmentation{SceneThreshold: "0.3", SnapTransitions: true, SoftCutThreshold: 0.10})
	if got.ScoreFloor != 0.10 {
		t.Errorf("shotsDefaults(snap_transitions, soft 0.10): floor %v, want 0.10", got.ScoreFloor)
	}
}

func TestDropRepeatedFrames(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		setting *bool
		want    bool
	}{{nil, true}, {&on, true}, {&off, false}} {
		if got := dropRepeatedFrames(cloud.Shots{DropRepeatedFrames: tc.setting}); got != tc.want {
			t.Errorf("dropRepeatedFrames(drop_repeated_frames=%v) = %v, want %v", tc.setting, got, tc.want)
		}
	}
}

func TestShotListEnabled(t *testing.T) {
	for _, tc := range []struct {
		enabled bool
		mode    string
		want    bool
	}{{true, SegmentationModeWindowed, true}, {true, "chunked", false}, {true, "", false}, {false, SegmentationModeWindowed, false}} {
		c := &cloud.Config{Shots: cloud.Shots{Enabled: tc.enabled}, Segmentation: cloud.Segmentation{Mode: tc.mode}}
		if got := shotListEnabled(c); got != tc.want {
			t.Errorf("shotListEnabled(enabled %v, mode %q) = %v, want %v", tc.enabled, tc.mode, got, tc.want)
		}
	}
}

func TestSetCutsSnapsOnRawScores(t *testing.T) {
	// Two real frames whose scores cross 0.3 one way or the other when repeated
	// frames are dropped. Snapping reads only the raw scores, so segment
	// boundaries stay where they were.
	tests := []struct {
		name       string
		raw, dedup []CutScore
		want       []int64
	}{
		// D.O.A. 2045.243 s, a hand-labelled cut: 0.388 raw, 0.265 de-duplicated.
		{"cut below 0.3 after dedup", []CutScore{{2045243, 0.388349}, {2045277, 0.150607}}, []CutScore{{2045243, 0.264636}, {2045277, 0.150607}}, []int64{2045243}},
		// Charade 4398.76 s: 0.299 raw, 0.300 de-duplicated.
		{"frame above 0.3 only after dedup", []CutScore{{4398760, 0.298679}}, []CutScore{{4398760, 0.30024}}, []int64{}},
	}
	for _, tc := range tests {
		var d CandidateData
		d.setCuts(tc.raw, tc.dedup, 0.3)
		if !slices.Equal(d.CutsMs, tc.want) || !reflect.DeepEqual(d.Cuts, tc.raw) || !reflect.DeepEqual(d.CutsDedup, tc.dedup) {
			t.Errorf("%s: setCuts() = cuts_ms %v, cuts %v, cuts_dedup %v; want cuts_ms %v and both lists as given", tc.name, d.CutsMs, d.Cuts, d.CutsDedup, tc.want)
		}
	}
}

func TestShotFrames(t *testing.T) {
	raw := []CutScore{{1000, 0.5}, {5000, 0.13}}
	dedup := []CutScore{{1000, 0.5}}
	tests := []struct {
		name       string
		boundaries string // _derived/boundaries/<file>.json
		dedup      bool   // drop_repeated_frames
		want       []CutScore
		wantFrames string
	}{
		{"de-duplicated scores", `{"cuts_ms":[1000],"silences":[],"cuts":[{"ms":1000,"score":0.5},{"ms":5000,"score":0.13}],"cuts_dedup":[{"ms":1000,"score":0.5}]}`, true, dedup, FramesDedup},
		// Measured, but no frame reached the floor: no cuts, not the raw scores.
		{"empty de-duplicated scores", `{"cuts_ms":[],"silences":[],"cuts":[{"ms":5000,"score":0.13}],"cuts_dedup":[]}`, true, []CutScore{}, FramesDedup},
		{"drop_repeated_frames off", `{"cuts_ms":[1000],"silences":[],"cuts":[{"ms":1000,"score":0.5},{"ms":5000,"score":0.13}],"cuts_dedup":[{"ms":1000,"score":0.5}]}`, false, raw, FramesRaw},
		{"not measured", `{"cuts_ms":[1000],"silences":[],"cuts":[{"ms":1000,"score":0.5},{"ms":5000,"score":0.13}],"cuts_dedup":null}`, true, raw, FramesRaw},
		// Written by the first version of the shot list: raw scores only.
		{"no cuts_dedup", `{"cuts_ms":[1000],"silences":[],"cuts":[{"ms":1000,"score":0.5},{"ms":5000,"score":0.13}]}`, true, raw, FramesRaw},
		// Written before scores were kept: only the snapping cuts.
		{"snapping cuts only", `{"cuts_ms":[1000,9000],"silences":[]}`, true, []CutScore{{1000, 1}, {9000, 1}}, FramesSnapping},
		{"no cuts at all", `{"cuts_ms":[],"silences":[]}`, true, nil, FramesRaw},
	}
	for _, tc := range tests {
		var cand CandidateData
		if err := json.Unmarshal([]byte(tc.boundaries), &cand); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got, frames := shotFrames(cand, tc.dedup)
		if !reflect.DeepEqual(got, tc.want) || frames != tc.wantFrames {
			t.Errorf("%s: shotFrames() = %#v, %q; want %#v, %q", tc.name, got, frames, tc.want, tc.wantFrames)
		}
	}
	// The boundary data keeps "not measured" (null) apart from "measured, none" ([]).
	for _, d := range []CandidateData{{CutsMs: []int64{}, Silences: []Interval{}}, {CutsMs: []int64{}, Silences: []Interval{}, CutsDedup: []CutScore{}}} {
		b, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		var back CandidateData
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		if (back.CutsDedup == nil) != (d.CutsDedup == nil) {
			t.Errorf("%s: cuts_dedup nil after a round trip = %v, want %v", b, back.CutsDedup == nil, d.CutsDedup == nil)
		}
	}
}

func TestShotCutsHandheldRun(t *testing.T) {
	at := func(threshold float64, guard bool) cloud.Shots {
		s := testShots(guard)
		s.CutThreshold = threshold
		return s
	}
	dissolve := quantized(fps2997, 2000031)
	tests := []struct {
		name   string
		frames []CutScore
		shots  cloud.Shots
		want   []int64
	}{
		// On the raw scores the motion guard keeps the run one shot at 0.15...
		{"raw 0.15 + guard", handheldRun, at(0.15, true), dissolve},
		// ...where without it the moving camera makes a "cut" every 0.5 s.
		{"raw 0.15", handheldRun, at(0.15, false), quantized(fps2997, 1996361, 1996862, 1997362, 1997863, 1998363, 2000031)},
		// At 0.12 the run's first and last spikes count only two neighbours (the
		// third is 0.501 s away), so the guard lets them through.
		{"raw 0.12 + guard", handheldRun, at(0.12, true), quantized(fps2997, 1996027, 1998530, 2000031)},
		// With the repeated frames dropped there are no spikes to guard against.
		{"dedup 0.12", handheldRunDedup, at(0.12, false), dissolve},
		{"dedup 0.12 + guard", handheldRunDedup, at(0.12, true), dissolve},
	}
	for _, tc := range tests {
		if got := shotCuts(tc.frames, tc.shots, 0.3, fps2997); !slices.Equal(got, tc.want) {
			t.Errorf("%s: shotCuts(D.O.A. handheld run) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// charadeTheatre is the raw scene-score scan of 8 s from a public-domain film
// (Charade, 1963), the dark theatre scene near the end. It has four cuts
// (checked by eye on the frames either side); two of them score only 0.243 and
// 0.205 because both shots are dark, so a 0.3 threshold misses them. The
// frames 40 ms from a cut belong to it, and 6443.28 s (0.117) is not a cut.
var charadeTheatre = []CutScore{
	{6439760, 0.528302}, {6441480, 0.120025}, {6441520, 0.242686}, {6443280, 0.116942},
	{6444680, 0.204968}, {6447920, 0.458597}, {6447960, 0.125025},
}

// charadeTheatreDedup is the same 8 s scanned after the repeated frames are
// dropped. The copy runs at 25 fps with almost no repeats, so the scores barely
// change.
var charadeTheatreDedup = []CutScore{
	{6439760, 0.536137}, {6441480, 0.117155}, {6441520, 0.242686}, {6443280, 0.116942},
	{6444680, 0.203735}, {6447920, 0.458597}, {6447960, 0.125025},
}

func TestShotCutsKeepsSoftCuts(t *testing.T) {
	fps25 := FrameRate{25, 1}
	want := []int64{6439760, 6441520, 6444680, 6447920}
	// Nothing else scores near the soft cuts, so the guard keeps them — and on
	// raw scores where 6441480 scores 0.120025 before 6441520 (0.242686), the
	// stronger peak within motionNearMs still wins.
	if got := shotCuts(charadeTheatreDedup, testShots(true), 0.3, fps25); !slices.Equal(got, want) {
		t.Errorf("shotCuts(Charade theatre dedup) = %v, want %v", got, want)
	}
	if got := shotCuts(charadeTheatre, testShots(true), 0.3, fps25); !slices.Equal(got, want) {
		t.Errorf("shotCuts(Charade theatre raw) = %v, want %v", got, want)
	}
	// The snapping cuts (above 0.3) miss them.
	if got, wantSnap := cutsAbove(charadeTheatre, 0.3), []int64{6439760, 6447920}; !slices.Equal(got, wantSnap) {
		t.Errorf("cutsAbove(Charade theatre, 0.3) = %v, want %v", got, wantSnap)
	}
}

func TestShotCutsRules(t *testing.T) {
	frames := []CutScore{
		{700000, 0.200}, {700040, 0.160}, // two frames of one cut: stronger first frame kept
		{705000, 0.110},                  // below the cut threshold
		{708700, 0.125}, {709000, 0.350}, {709200, 0.180}, // strong cut supersedes earlier weak cut within MinShotMs
		{712000, 0.130}, {712100, 0.160}, {712200, 0.130}, {712300, 0.125}, // weak frames in motion: dropped
		{715000, 0.125}, // a weak frame on its own: a cut
		// Strong cut surrounded by >= 3 busy neighbours still survives the motion guard.
		{720000, 0.150}, {720150, 0.150}, {720300, 0.350}, {720450, 0.150}, {720600, 0.150},
		// Two-frame neighbouring cut (40 ms apart) counts as 1 event, not 2, so 730300 has only 2 neighbours (< 3) and stays.
		{729800, 0.150}, {729840, 0.150}, {730300, 0.200}, {730800, 0.150},
	}
	got := shotCuts(frames, testShots(true), 0.3, FrameRate{})
	if want := []int64{700000, 709000, 715000, 720300, 729800, 730300, 730800}; !slices.Equal(got, want) {
		t.Errorf("shotCuts() = %v, want %v", got, want)
	}
	// Exact motionNearMs (70 ms) and MotionWindowMs (500 ms) boundaries in busyFrame.
	s := testShots(true)
	near := []CutScore{{1000, 0.15}, {1070, 0.15}, {1200, 0.15}, {1500, 0.15}} // 1070 is <= 70 ms from 1000 (ignored) -> 2 neighbours
	if busyFrame(near, 0, s) {
		t.Errorf("busyFrame(70 ms neighbour) = true, want false")
	}
	far := []CutScore{{1000, 0.15}, {1071, 0.15}, {1200, 0.15}, {1501, 0.15}} // 1501 is > 500 ms away (ignored) -> 2 neighbours
	if busyFrame(far, 0, s) {
		t.Errorf("busyFrame(501 ms neighbour) = true, want false")
	}
	exact := []CutScore{{1000, 0.15}, {1071, 0.15}, {1200, 0.15}, {1500, 0.15}} // 1071, 1200, 1500 are 3 distinct events within 500 ms
	if !busyFrame(exact, 0, s) {
		t.Errorf("busyFrame(3 distinct events at 71/200/500 ms) = false, want true")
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
	got := buildShotList(spans, cuts, 500, false)
	want := []SegmentShots{
		{Sequence: 1, StartMs: 0, EndMs: 10_000, Shots: []Shot{
			{1, 0, 3_000, TransitionStart, TransitionCut, "", ""},
			{2, 3_000, 10_000, TransitionCut, TransitionCut, "", ""},
		}},
		{Sequence: 2, StartMs: 10_000, EndMs: 20_000, Shots: []Shot{
			{1, 10_000, 15_000, TransitionCut, TransitionCut, "", ""},
			{2, 15_000, 20_000, TransitionCut, TransitionSegment, "", ""},
		}},
		{Sequence: 3, StartMs: 20_000, EndMs: 30_000, Shots: []Shot{
			{1, 20_000, 25_000, TransitionSegment, TransitionCut, "", ""},
			{2, 25_000, 30_000, TransitionCut, TransitionSegment, "", ""},
		}},
		{Sequence: 4, StartMs: 30_000, EndMs: 31_000, Shots: []Shot{
			{1, 30_000, 31_000, TransitionSegment, TransitionEnd, "", ""},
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
	// Short segment (< minShotMs), KindCutGap transition, and assembleShotList metadata.
	short := buildShotList([]*model.TimeSpan{{StartMs: 0, EndMs: 300, Source: KindStart}, {StartMs: 300, EndMs: 2_000, Source: KindCutGap}}, []int64{150}, 500, false)
	if len(short) != 2 || len(short[0].Shots) != 1 || short[0].Shots[0].TransitionOut != TransitionCut || short[1].Shots[0].TransitionIn != TransitionCut {
		t.Errorf("buildShotList(short + KindCutGap) = %+v", short)
	}
	if len(buildShotList(nil, cuts, 500, false)) != 0 {
		t.Errorf("buildShotList(nil) should be empty")
	}
	assembled := assembleShotList(CandidateData{CutsMs: []int64{3_000}}, spans[:1], FrameRate{25, 1}, cloud.Segmentation{SceneThreshold: "0.3"}, testShots(true))
	if assembled.Settings.Frames != FramesSnapping || assembled.Settings.Scored || len(assembled.Segments[0].Shots) != 2 {
		t.Errorf("assembleShotList(snapping fallback) = %+v", assembled)
	}
}

func TestEdgeTransition(t *testing.T) {
	tests := []struct {
		source     string
		snap       bool
		wantTr     string
		wantReason string
	}{
		{KindCut, true, TransitionCut, ""},
		{KindCutGap, true, TransitionCut, ""},
		{"cut+speech", true, TransitionCut, ""},
		{KindSoftCut, true, TransitionCut, ""},
		{"soft_cut+gap", true, TransitionCut, ""},
		{"soft_cut+speech", true, TransitionCut, ""},
		{KindFade, true, TransitionFade, ""},
		{"fade+gap", true, TransitionFade, ""},
		{"fade+speech", true, TransitionFade, ""},
		{KindDissolve, true, TransitionDissolve, ""},
		{"dissolve+gap", true, TransitionDissolve, ""},
		{"dissolve+speech", true, TransitionDissolve, ""},
		{KindGap, true, TransitionSegment, ReasonNoTransition},
		{KindSilence, true, TransitionSegment, ReasonNoTransition},
		{KindModel, true, TransitionSegment, ReasonNoTransition},
		{KindGap, false, TransitionSegment, ""},
		{KindSilence, false, TransitionSegment, ""},
		{KindModel, false, TransitionSegment, ""},
	}
	for _, tc := range tests {
		tr, reason := edgeTransition(tc.source, tc.snap)
		if tr != tc.wantTr || reason != tc.wantReason {
			t.Errorf("edgeTransition(%q, %v) = (%q, %q), want (%q, %q)", tc.source, tc.snap, tr, reason, tc.wantTr, tc.wantReason)
		}
	}
	// buildShotList omits reason on start/end and on transition edges, sets it on fallback edges when snapTransitions=true.
	spans := []*model.TimeSpan{
		{StartMs: 0, EndMs: 10_000, Source: KindStart},
		{StartMs: 10_000, EndMs: 20_000, Source: "fade+speech"},
		{StartMs: 20_000, EndMs: 30_000, Source: KindModel},
		{StartMs: 30_000, EndMs: 40_000, Source: KindDissolve},
	}
	segs := buildShotList(spans, nil, 500, true)
	if segs[0].Shots[0].TransitionIn != TransitionStart || segs[0].Shots[0].TransitionInReason != "" {
		t.Errorf("first shot in: %+v", segs[0].Shots[0])
	}
	if segs[0].Shots[0].TransitionOut != TransitionFade || segs[0].Shots[0].TransitionOutReason != "" {
		t.Errorf("first shot out: %+v", segs[0].Shots[0])
	}
	if segs[1].Shots[0].TransitionOut != TransitionSegment || segs[1].Shots[0].TransitionOutReason != ReasonNoTransition {
		t.Errorf("second shot out: %+v", segs[1].Shots[0])
	}
	if segs[2].Shots[0].TransitionIn != TransitionSegment || segs[2].Shots[0].TransitionInReason != ReasonNoTransition {
		t.Errorf("third shot in: %+v", segs[2].Shots[0])
	}
	if segs[2].Shots[0].TransitionOut != TransitionDissolve || segs[2].Shots[0].TransitionOutReason != "" {
		t.Errorf("third shot out: %+v", segs[2].Shots[0])
	}
	if segs[3].Shots[0].TransitionOut != TransitionEnd || segs[3].Shots[0].TransitionOutReason != "" {
		t.Errorf("last shot out: %+v", segs[3].Shots[0])
	}
}

// TestDetectCutsDropsRepeatedFrames runs the cut pass with ffmpeg on a clip made
// like a film transfer: a pan at 24 fps turned into 29.97 fps video by repeating
// one frame in five, then a hard cut to colour bars.
func TestDetectCutsDropsRepeatedFrames(t *testing.T) {
	ffmpeg := cutTestFFmpeg(t)
	clip := filepath.Join(t.TempDir(), "pan.mkv")
	out, err := exec.Command(ffmpeg, "-v", "error", "-y",
		// A detailed still picture (testsrc2 under fixed noise), panned 6 px a frame.
		"-f", "lavfi", "-i", "testsrc2=size=800x120:rate=24:duration=2,noise=alls=40:allf=u,crop=160:120:x=n*6",
		"-f", "lavfi", "-i", "smptehdbars=size=160x120:rate=24:duration=1",
		"-filter_complex", "[0:v][1:v]concat=n=2:v=1:a=0,fps=30000/1001,format=yuv420p[v]",
		"-map", "[v]", "-c:v", "ffv1", clip).CombinedOutput()
	if err != nil {
		t.Skipf("can't make the test clip with %s: %v: %s", ffmpeg, err, out)
	}
	res, err := detectCuts(clip, 0.08, true, nil)
	if err != nil {
		t.Fatalf("detectCuts(dedup): %v", err)
	}
	raw, dedup := res.raw, res.dedup
	if res.fades != nil || res.transitions != nil {
		t.Errorf("detectCuts(no transitions) returned fades=%v transitions=%v, want nil", res.fades, res.transitions)
	}
	const cutMs = 2002 // the first frame of the bars
	// The second frame of the clip scores against a previous difference of zero
	// in both lists, like a frame after a repeat; the pan starts after it.
	pan := func(f CutScore) bool { return f.Ms > 100 && f.Ms < cutMs }
	// Raw: the frame after each repeat spikes, one frame in five (0.167 s).
	var spikes []int64
	for _, f := range raw {
		if pan(f) && f.Score >= 0.12 {
			spikes = append(spikes, f.Ms)
		}
	}
	if len(spikes) < 10 {
		t.Errorf("raw scores: %d frames of the pan score 0.12 or more, want at least 10: %v", len(spikes), raw)
	}
	for i := 1; i < len(spikes); i++ {
		if d := spikes[i] - spikes[i-1]; d < 166 || d > 168 {
			t.Errorf("raw spikes at %d and %d ms are %d ms apart, want 5 frames (167 ms)", spikes[i-1], spikes[i], d)
		}
	}
	// De-duplicated: nothing in the pan reaches the floor.
	for _, f := range dedup {
		if pan(f) {
			t.Errorf("de-duplicated scores: frame at %d ms scores %v, want no frame of the pan at 0.08 or more", f.Ms, f.Score)
		}
	}
	// Both lists have the cut, and snapping takes it from the raw scores.
	for name, list := range map[string][]CutScore{"raw": raw, "de-duplicated": dedup} {
		if !slices.ContainsFunc(list, func(f CutScore) bool { return f.Ms == cutMs && f.Score > 0.3 }) {
			t.Errorf("%s scores %v: no frame at %d ms scoring above 0.3", name, list, cutMs)
		}
	}
	var d CandidateData
	d.setCuts(raw, dedup, 0.3)
	if !slices.Equal(d.CutsMs, []int64{cutMs}) {
		t.Errorf("cuts_ms = %v, want [%d]", d.CutsMs, cutMs)
	}
	// Without the de-duplicated list the raw scores are the same.
	rawOnly, err := detectCuts(clip, 0.08, false, nil)
	if err != nil || rawOnly.dedup != nil || rawOnly.fades != nil || rawOnly.transitions != nil || !reflect.DeepEqual(rawOnly.raw, raw) {
		t.Errorf("detectCuts(no dedup) = %+v, %v; want the same raw scores and nil optional slices", rawOnly, err)
	}
}

// cutTestFFmpeg points FFMPEG_PATH at an ffmpeg binary for the cut-pass test: the
// environment's, Bazel's copy_ffmpeg runfiles, the repository's third_party build,
// then PATH. Under Bazel (TEST_SRCDIR set) a missing binary fails instead of skipping.
func cutTestFFmpeg(t *testing.T) string {
	t.Helper()
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x86_64"
	}
	candidates := []string{
		os.Getenv("FFMPEG_PATH"),
		filepath.Join("..", "..", "..", "bin", "ffmpeg"),
		filepath.Join("..", "..", "..", "third_party", "ffmpeg", runtime.GOOS+"_"+arch, "ffmpeg"),
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		candidates = append(candidates, p)
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		p, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() || st.Mode()&0o111 == 0 {
			continue
		}
		t.Setenv("FFMPEG_PATH", p)
		return p
	}
	if os.Getenv("TEST_SRCDIR") != "" {
		t.Fatal("ffmpeg not found in Bazel runfiles (missing //:copy_ffmpeg data?)")
	}
	t.Skip("ffmpeg not found; set FFMPEG_PATH to run this test")
	return ""
}
