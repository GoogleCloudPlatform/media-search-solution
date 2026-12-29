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
	"bytes"
	"encoding/json"
	"math"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
)

func solidFrame(v byte) []byte {
	return bytes.Repeat([]byte{v}, thumbPixels)
}

func gradientFrame(shift int) []byte {
	f := make([]byte, thumbPixels)
	for y := range thumbHeight {
		for x := range thumbWidth {
			f[y*thumbWidth+x] = byte(((x + shift) * 19) % 256)
		}
	}
	return f
}

func blendFrames(a, b []byte, alpha float64) []byte {
	f := make([]byte, thumbPixels)
	for i := range thumbPixels {
		v := alpha*float64(a[i]) + (1-alpha)*float64(b[i])
		f[i] = byte(math.Round(math.Max(0, math.Min(255, v))))
	}
	return f
}

func makeStream(frames ...[]byte) []byte {
	out := make([]byte, 0, len(frames)*thumbPixels)
	for _, f := range frames {
		out = append(out, f...)
	}
	return out
}

func repeatFrames(f []byte, n int) [][]byte {
	out := make([][]byte, n)
	for i := range n {
		out[i] = f
	}
	return out
}

func TestDetectFades(t *testing.T) {
	// 8 fps -> 125 ms/frame. 4 frames = 500 ms side offset.
	var seq [][]byte
	add := func(f []byte, n int) { seq = append(seq, repeatFrames(f, n)...) }

	add(solidFrame(0), 4)   // 0..500 ms: leading black (dropped)
	add(solidFrame(60), 10) // 500..1750 ms: dark-mid gray
	add(solidFrame(10), 1)  // 1750..1875 ms: 1-frame (125 ms) black blip (dropped)
	add(solidFrame(180), 8) // 1875..2875 ms: bright gray
	add(solidFrame(240), 1) // 2875..3000 ms: 1-frame white flash (dropped)
	add(solidFrame(60), 8)  // 3000..4000 ms: shot A
	add(solidFrame(0), 3)   // 4000..4375 ms: valid black fade (375 ms, mid 4187)
	add(solidFrame(180), 8) // 4375..5375 ms: shot B (across = 120)
	add(solidFrame(250), 2) // 5375..5625 ms: valid white fade (250 ms, mid 5500)
	add(solidFrame(80), 8)  // 5625..6625 ms: shot C (across = 100)
	add(solidFrame(50), 8)  // 6625..7625 ms: dark night shot left
	add(solidFrame(0), 4)   // 7625..8125 ms: dark dip with across = 5 < 10 (dropped)
	add(solidFrame(55), 8)  // 8125..9125 ms: dark night shot right
	// 5% bright pixels (39/768 > 2%) inside a black frame: rejected by pic_th=0.98.
	noisyBlack := solidFrame(0)
	for i := range 39 {
		noisyBlack[i] = 200
	}
	add(noisyBlack, 4)      // 9125..9625 ms (dropped)
	add(solidFrame(200), 8) // 9625..10625 ms
	add(solidFrame(0), 4)   // 10625..11125 ms: trailing black (dropped)

	got := detectFades(makeStream(seq...), 200)
	want := []Fade{
		{StartMs: 4000, EndMs: 4375, MidMs: 4187, Color: FadeBlack, Across: 120},
		{StartMs: 5375, EndMs: 5625, MidMs: 5500, Color: FadeWhite, Across: 100},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("detectFades() =\n%+v\nwant\n%+v", got, want)
	}

	// Empty, truncated, default fadeMinMs<=0, and near-edge side-offset out-of-bounds cases.
	if empty := detectFades(nil, 200); empty == nil || len(empty) != 0 {
		t.Errorf("detectFades(nil) = %#v, want empty non-nil slice", empty)
	}
	if isExtremeFrame(nil) {
		t.Error("isExtremeFrame(nil) = true, want false")
	}
	if got := detectFades(makeStream(seq...), 0); !reflect.DeepEqual(got, want) {
		t.Errorf("detectFades(fadeMinMs=0) = %+v, want default 200 ms result %+v", got, want)
	}
	// Run whose 500 ms side offset (4 frames) falls before index 0 or at/after len is dropped.
	var nearEdge [][]byte
	nearEdge = append(nearEdge, repeatFrames(solidFrame(180), 2)...) // only 2 frames before run -> before < 0
	nearEdge = append(nearEdge, repeatFrames(solidFrame(0), 3)...)
	nearEdge = append(nearEdge, repeatFrames(solidFrame(80), 8)...)
	nearEdge = append(nearEdge, repeatFrames(solidFrame(0), 3)...)
	nearEdge = append(nearEdge, repeatFrames(solidFrame(180), 2)...) // only 2 frames after run -> after >= n
	if got := detectFades(append(makeStream(nearEdge...), 1, 2, 3), 200); len(got) != 0 {
		t.Errorf("detectFades(near-edge + trailing partial bytes) = %+v, want empty", got)
	}
}

func TestDetectGradualTransitions(t *testing.T) {
	t.Run("linear 1.0 s and 2.5 s dissolves land within 125 ms of midpoint", func(t *testing.T) {
		a, b, c := solidFrame(60), solidFrame(200), solidFrame(70)
		// Build at 8 fps (125 ms/frame), 16 s total = 128 frames.
		// Dissolve 1: 4.0 s -> 5.0 s (midpoint 4500 ms).
		// Dissolve 2: 10.0 s -> 12.5 s (midpoint 11250 ms).
		frames := make([][]byte, 128)
		for i := range frames {
			ms := float64(i * thumbStepMs)
			switch {
			case ms <= 4000:
				frames[i] = a
			case ms < 5000:
				frames[i] = blendFrames(a, b, 1-(ms-4000)/1000)
			case ms <= 10000:
				frames[i] = b
			case ms < 12500:
				frames[i] = blendFrames(b, c, 1-(ms-10000)/2500)
			default:
				frames[i] = c
			}
		}
		got := detectGradualTransitions(makeStream(frames...), nil, nil)
		if len(got) != 2 {
			t.Fatalf("got %d transitions (%+v), want 2", len(got), got)
		}
		if abs64(got[0].Ms-4500) > 125 || got[0].Kind != GradualDissolve || got[0].Residual > 0.05 {
			t.Errorf("dissolve 1 = %+v, want ~4500 ms dissolve with low residual", got[0])
		}
		if abs64(got[1].Ms-11250) > 125 || got[1].Kind != GradualDissolve || got[1].Residual > 0.05 {
			t.Errorf("dissolve 2 = %+v, want ~11250 ms dissolve with low residual", got[1])
		}
	})

	t.Run("asymmetric dissolve picks alpha=0.5 crossing not window center", func(t *testing.T) {
		a, b := solidFrame(50), solidFrame(210)
		// Total blend spans 4.0 s -> 6.0 s (center 5000 ms), but alpha reaches 0.5 at 4.5 s.
		frames := make([][]byte, 80) // 10 s
		for i := range frames {
			ms := float64(i * thumbStepMs)
			switch {
			case ms <= 4000:
				frames[i] = a
			case ms <= 4500:
				frames[i] = blendFrames(a, b, 1-0.5*(ms-4000)/500)
			case ms < 6000:
				frames[i] = blendFrames(a, b, 0.5*(1-(ms-4500)/1500))
			default:
				frames[i] = b
			}
		}
		got := detectGradualTransitions(makeStream(frames...), nil, nil)
		if len(got) != 1 || abs64(got[0].Ms-4500) > 125 {
			t.Errorf("asymmetric dissolve = %+v, want single hit near 4500 ms (not 5000 ms)", got)
		}
	})

	t.Run("panning motion rejected and identical endpoints (den==0) safe", func(t *testing.T) {
		pan := make([][]byte, 80)
		for i := range pan {
			pan[i] = gradientFrame(i)
		}
		if got := detectGradualTransitions(makeStream(pan...), nil, nil); len(got) != 0 {
			t.Errorf("panning produced %+v, want none", got)
		}
		flat := makeStream(repeatFrames(solidFrame(120), 60)...)
		if got := detectGradualTransitions(flat, nil, nil); got == nil || len(got) != 0 {
			t.Errorf("flat stream = %#v, want empty non-nil slice", got)
		}
	})

	t.Run("cut and fade exclusion drops crossings within 500 ms", func(t *testing.T) {
		a, b := solidFrame(60), solidFrame(200)
		frames := make([][]byte, 80)
		for i := range frames {
			ms := float64(i * thumbStepMs)
			switch {
			case ms <= 4000:
				frames[i] = a
			case ms < 5000:
				frames[i] = blendFrames(a, b, 1-(ms-4000)/1000)
			default:
				frames[i] = b
			}
		}
		raw := makeStream(frames...)
		if got := detectGradualTransitions(raw, []int64{4900}, nil); len(got) != 0 {
			t.Errorf("cut at 4900 should exclude 4500 crossing, got %+v", got)
		}
		if got := detectGradualTransitions(raw, nil, []Fade{{StartMs: 5000, EndMs: 5300, MidMs: 5150}}); len(got) != 0 {
			t.Errorf("fade [5000,5300] should exclude 4500 crossing, got %+v", got)
		}
		if got := detectGradualTransitions(raw, []int64{5200}, []Fade{{StartMs: 5200, EndMs: 5500}}); len(got) != 1 {
			t.Errorf("distant cut/fade should keep 4500 crossing, got %+v", got)
		}
	})

	t.Run("NMS keeps single lowest-residual hit within 1500 ms", func(t *testing.T) {
		a, b := solidFrame(50), solidFrame(210)
		frames := make([][]byte, 80)
		for i := range frames {
			ms := float64(i * thumbStepMs)
			switch {
			case ms <= 3500:
				frames[i] = a
			case ms < 5000:
				frames[i] = blendFrames(a, b, 1-(ms-3500)/1500)
			default:
				frames[i] = b
			}
		}
		// Many adjacent 250 ms centers pass the fit; NMS must collapse them to one.
		got := detectGradualTransitions(makeStream(frames...), nil, nil)
		if len(got) != 1 {
			t.Errorf("got %d hits (%+v), want 1 after 1500 ms NMS", len(got), got)
		}
	})

	t.Run("4-way classifier separates fade, dip, cut and dissolve", func(t *testing.T) {
		mid := make([]bool, 7)
		if k := classifyGradual([]bool{true, false, false, false, false, false, false}, []float64{1, 0.8, 0.6, 0.5, 0.4, 0.2, 0}); k != GradualFade {
			t.Errorf("black endpoint = %q, want %q", k, GradualFade)
		}
		if k := classifyGradual([]bool{false, false, false, true, false, false, false}, []float64{1, 0.8, 0.6, 0.5, 0.4, 0.2, 0}); k != GradualDip {
			t.Errorf("black inner = %q, want %q", k, GradualDip)
		}
		if k := classifyGradual(mid, []float64{1, 1, 0.95, 0.1, 0, 0, 0}); k != GradualCut {
			t.Errorf("1-step drop = %q, want %q", k, GradualCut)
		}
		if k := classifyGradual(mid, []float64{1, 1, 0.95, 0.5, 0.1, 0, 0}); k != GradualCut {
			t.Errorf("2-step drop = %q, want %q", k, GradualCut)
		}
		if k := classifyGradual(mid, []float64{1, 0.85, 0.7, 0.5, 0.3, 0.15, 0}); k != GradualDissolve {
			t.Errorf("gradual = %q, want %q", k, GradualDissolve)
		}
	})

	t.Run("short stream returns empty non-nil slice", func(t *testing.T) {
		short := makeStream(repeatFrames(solidFrame(100), 6)...) // n4 = 3 < 7
		if got := detectGradualTransitions(short, nil, nil); got == nil || len(got) != 0 {
			t.Errorf("detectGradualTransitions(short) = %#v, want empty non-nil slice", got)
		}
	})
}

func TestCandidateDataTransitionsJSON(t *testing.T) {
	// null (not measured) vs [] (measured, empty) round-trip.
	for _, d := range []CandidateData{
		{CutsMs: []int64{}, Silences: []Interval{}},
		{CutsMs: []int64{}, Silences: []Interval{}, Fades: []Fade{}, Transitions: []GradualTransition{}},
	} {
		b, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		var back CandidateData
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		if (back.Fades == nil) != (d.Fades == nil) || (back.Transitions == nil) != (d.Transitions == nil) {
			t.Errorf("%s: nil mismatch after round-trip: fades=%v transitions=%v", b, back.Fades == nil, back.Transitions == nil)
		}
	}
	// Older JSON lacking fades and transitions decodes with nil slices.
	var old CandidateData
	if err := json.Unmarshal([]byte(`{"cuts_ms":[1000],"silences":[]}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Fades != nil || old.Transitions != nil {
		t.Errorf("older JSON decoded non-nil fades=%v transitions=%v", old.Fades, old.Transitions)
	}
}

func TestDetectCutsTransitionsFFmpeg(t *testing.T) {
	ffmpeg := cutTestFFmpeg(t)
	dir := t.TempDir()

	// Clip:
	//   red (1.5s) -> black blip (0.08s, dropped) -> blue (1.5s) ->
	//   black fade (0.4s, ~3.28s) -> green (1.5s) -> white fade (0.4s, ~5.18s) ->
	//   [red (2.0s) xfade 1.0s at offset 1.0s -> yellow (2.0s)] (dissolve mid ~6.88s) ->
	//   trailing black (0.5s, dropped).
	clip := filepath.Join(dir, "transitions.mkv")
	fc := "[0:v][1:v][2:v][3:v][4:v][5:v]concat=n=6:v=1:a=0[pre];" +
		"[6:v][7:v]xfade=transition=fade:duration=1:offset=1[xf];" +
		"[pre][xf][8:v]concat=n=3:v=1:a=0,format=yuv420p[v]"
	out, err := exec.Command(ffmpeg, "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=red:s=160x120:r=25:d=1.5",
		"-f", "lavfi", "-i", "color=c=black:s=160x120:r=25:d=0.08",
		"-f", "lavfi", "-i", "color=c=blue:s=160x120:r=25:d=1.5",
		"-f", "lavfi", "-i", "color=c=black:s=160x120:r=25:d=0.4",
		"-f", "lavfi", "-i", "color=c=lime:s=160x120:r=25:d=1.5",
		"-f", "lavfi", "-i", "color=c=white:s=160x120:r=25:d=0.4",
		"-f", "lavfi", "-i", "color=c=red:s=160x120:r=25:d=2.0",
		"-f", "lavfi", "-i", "color=c=yellow:s=160x120:r=25:d=2.0",
		"-f", "lavfi", "-i", "color=c=black:s=160x120:r=25:d=0.5",
		"-filter_complex", fc, "-map", "[v]", "-c:v", "ffv1", clip,
	).CombinedOutput()
	if err != nil {
		t.Skipf("can't build test clip with %s: %v: %s", ffmpeg, err, out)
	}

	seg := segmentationDefaults(cloud.Segmentation{Mode: SegmentationModeWindowed, SnapTransitions: true})
	shots := shotsDefaults(cloud.Shots{Enabled: true, MotionGuard: true}, seg)
	base, err := detectCuts(clip, shots.ScoreFloor, true, nil)
	if err != nil {
		t.Fatalf("detectCuts(base): %v", err)
	}
	res, err := detectCuts(clip, shots.ScoreFloor, true, &transitionOptions{seg: seg, shots: shots, sceneThreshold: 0.3})
	if err != nil {
		t.Fatalf("detectCuts(transitions): %v", err)
	}
	if !reflect.DeepEqual(res.raw, base.raw) || !reflect.DeepEqual(res.dedup, base.dedup) {
		t.Errorf("raw/dedup scores differ with 3-branch graph:\nraw: %v vs %v\ndedup: %v vs %v", res.raw, base.raw, res.dedup, base.dedup)
	}
	// Expect exactly 2 fades: black near 3280 ms and white near 5180 ms (0.08 s blip and trailing black dropped).
	if len(res.fades) != 2 {
		t.Fatalf("fades = %+v, want 2 (black and white)", res.fades)
	}
	if res.fades[0].Color != FadeBlack || abs64(res.fades[0].MidMs-3280) > 250 {
		t.Errorf("fade[0] = %+v, want black near 3280 ms", res.fades[0])
	}
	if res.fades[1].Color != FadeWhite || abs64(res.fades[1].MidMs-5180) > 250 {
		t.Errorf("fade[1] = %+v, want white near 5180 ms", res.fades[1])
	}
	// Expect a dissolve near 6880 ms (pre=5.38s + xfade offset 1.0s + half 0.5s).
	foundDissolve := false
	for _, tr := range res.transitions {
		if tr.Kind == GradualDissolve && abs64(tr.Ms-6880) <= 250 && tr.Residual <= 0.25 && tr.Across >= 20 {
			foundDissolve = true
		}
	}
	if !foundDissolve {
		t.Errorf("transitions = %+v, want dissolve near 6880 ms", res.transitions)
	}

	// Solid-color clip: exits 0 with empty non-nil cuts, dedup, fades, transitions.
	solid := filepath.Join(dir, "solid.mkv")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=gray:s=160x120:r=25:d=3.0,format=yuv420p",
		"-c:v", "ffv1", solid,
	).CombinedOutput(); err != nil {
		t.Skipf("can't build solid clip: %v: %s", err, out)
	}
	sres, err := detectCuts(solid, shots.ScoreFloor, true, &transitionOptions{seg: seg, shots: shots, sceneThreshold: 0.3})
	if err != nil {
		t.Fatalf("detectCuts(solid): %v", err)
	}
	if sres.raw == nil || len(sres.raw) != 0 || sres.dedup == nil || len(sres.dedup) != 0 ||
		sres.fades == nil || len(sres.fades) != 0 || sres.transitions == nil || len(sres.transitions) != 0 {
		t.Errorf("solid clip result = %+v, want all empty non-nil slices", sres)
	}
}
