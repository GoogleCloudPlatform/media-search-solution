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
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
)

func TestKeyframeTimeMicros(t *testing.T) {
	tests := []struct {
		k    keyframeTime
		want int64
	}{
		{keyframeTime{51200, 1, 12800}, 4_000_000},  // 25 fps proxy: exact
		{keyframeTime{50050, 1, 24000}, 2_085_417},  // 23.976 fps: 2.08541666… s, rounded up
		{keyframeTime{100100, 1, 24000}, 4_170_834}, // 4.17083333… s, rounded up
		{keyframeTime{0, 1, 12800}, 0},              // first frame
		{keyframeTime{30, 1001, 30000}, 1_001_000},  // time base with a numerator
		{keyframeTime{-1024, 1, 12800}, -80_000},    // negative times round up too
		{keyframeTime{-1, 1, 12800}, -78},           // -78.125 µs
	}
	for _, tc := range tests {
		if got := tc.k.micros(); got != tc.want {
			t.Errorf("%+v.micros() = %d, want %d", tc.k, got, tc.want)
		}
	}
}

func TestParseKeyframeProbe(t *testing.T) {
	// Output of keyframeProbeArgs from ffprobe 7.0.2 on a 23.976 fps proxy.
	got, err := parseKeyframeProbe(`{"packets":[{"pts":50050,"flags":"K__"}],"programs":[],"stream_groups":[],"streams":[{"time_base":"1/24000"}]}`)
	if want := (keyframeTime{50050, 1, 24000}); err != nil || got != want {
		t.Errorf("parseKeyframeProbe(23.976 fps keyframe) = %+v, %v; want %+v, nil", got, err, want)
	}
	if _, err := parseKeyframeProbe(`{"packets":[],"streams":[]}`); !errors.Is(err, errNoVideo) {
		t.Errorf("parseKeyframeProbe(no video stream) error = %v, want errNoVideo", err)
	}
	for name, out := range map[string]string{
		"not a keyframe":  `{"packets":[{"pts":512,"flags":"___"}],"streams":[{"time_base":"1/12800"}]}`,
		"no pts":          `{"packets":[{"flags":"K__"}],"streams":[{"time_base":"1/12800"}]}`,
		"bad time base":   `{"packets":[{"pts":512,"flags":"K__"}],"streams":[{"time_base":"0/0"}]}`,
		"not json":        `Invalid data found when processing input`,
		"time base parts": `{"packets":[{"pts":512,"flags":"K__"}],"streams":[{"time_base":"12800"}]}`,
	} {
		if got, err := parseKeyframeProbe(out); err == nil || errors.Is(err, errNoVideo) {
			t.Errorf("parseKeyframeProbe(%s) = %+v, %v; want a parse error", name, got, err)
		}
	}
}

func TestParseClipProbe(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		want    clipProbe
		checkOK bool
	}{
		{
			// Output of clipProbeArgs from ffprobe 7.0.2 on a clip cut on its keyframe.
			name:    "cut on the keyframe",
			out:     `{"packets":[{"pts_time":"0.000000","flags":"K__"}],"format":{"duration":"6.800000"}}`,
			want:    clipProbe{FirstPTSMicros: 0, FirstKeyframe: true, DurationMicros: 6_800_000},
			checkOK: true,
		},
		{
			// "-ss 5.3 -c copy" from a keyframe at 4.0 s: the frames before 5.3 s are hidden by an edit list.
			name: "frames hidden by an edit list",
			out:  `{"packets":[{"pts_time":"-1.320000","flags":"KD_"}],"format":{"duration":"4.620000"}}`,
			want: clipProbe{FirstPTSMicros: -1_320_000, FirstKeyframe: true, FirstHidden: true, DurationMicros: 4_620_000},
		},
		{
			// avoid_negative_ts make_zero with audio before the keyframe: the video starts late.
			name: "video starts after clip time 0",
			out:  `{"packets":[{"pts_time":"0.096016","flags":"K__"}],"format":{"duration":"5.896016"}}`,
			want: clipProbe{FirstPTSMicros: 96_016, FirstKeyframe: true, DurationMicros: 5_896_016},
		},
		{
			name: "starts on a non-keyframe",
			out:  `{"packets":[{"pts_time":"0.000000","flags":"___"}],"format":{"duration":"2.000000"}}`,
			want: clipProbe{DurationMicros: 2_000_000},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseClipProbe(tc.out)
			if err != nil || got != tc.want {
				t.Fatalf("parseClipProbe(%s) = %+v, %v; want %+v, nil", tc.out, got, err, tc.want)
			}
			if err := got.check(); (err == nil) != tc.checkOK {
				t.Errorf("%+v.check() = %v, want ok %v", got, err, tc.checkOK)
			}
		})
	}
	for _, bad := range []string{`{"packets":[],"format":{"duration":"1.0"}}`, `{"packets":[{"pts_time":"N/A","flags":"K__"}],"format":{"duration":"1.0"}}`, `{"packets":[{"pts_time":"0.0","flags":"K__"}],"format":{}}`} {
		if got, err := parseClipProbe(bad); err == nil {
			t.Errorf("parseClipProbe(%s) = %+v, nil; want error", bad, got)
		}
	}
}

func TestClipOffsets(t *testing.T) {
	tests := []struct {
		name                   string
		c                      clip
		startMs, endMs         int64
		wantStartMs, wantEndMs int64
		wantCoverErr           bool
	}{
		{name: "keyframe before the start", c: clip{OriginMicros: 4_000_000, DurationMicros: 6_800_000}, startMs: 5_300, endMs: 9_700, wantStartMs: 1_300, wantEndMs: 5_700},
		{name: "start on the keyframe", c: clip{OriginMicros: 6_000_000, DurationMicros: 3_080_000}, startMs: 6_000, endMs: 8_000, wantStartMs: 0, wantEndMs: 2_000},
		// 23.976 fps: frame 50 starts at 2085.417 ms and is stored as 2085 ms.
		{name: "keyframe a fraction of a millisecond after the start", c: clip{OriginMicros: 2_085_417, DurationMicros: 3_100_000}, startMs: 2_085, endMs: 4_171, wantStartMs: 0, wantEndMs: 2_086},
		{name: "last segment ends at the duration", c: clip{OriginMicros: 8_000_000, DurationMicros: 4_000_000}, startMs: 9_500, endMs: 12_000, wantStartMs: 1_500, wantEndMs: 4_000},
		{name: "span past the end of the media (content type on a short file)", c: clip{OriginMicros: 0, DurationMicros: 12_010_000}, startMs: 0, endMs: 30_000, wantStartMs: 0, wantEndMs: 12_010},
		{name: "end rounds past the clip", c: clip{OriginMicros: 4_000_000, DurationMicros: 7_999_600}, startMs: 5_000, endMs: 12_000, wantStartMs: 1_000, wantEndMs: 7_999},
		{name: "clip starts after the span", c: clip{OriginMicros: 6_000_000, DurationMicros: 3_000_000}, startMs: 5_990, endMs: 8_000, wantStartMs: 0, wantEndMs: 2_000, wantCoverErr: true},
		{name: "clip ends before the span", c: clip{OriginMicros: 0, DurationMicros: 5_000_000}, startMs: 6_000, endMs: 8_000, wantStartMs: 6_000, wantEndMs: 5_000, wantCoverErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			start, end := tc.c.offsetsMs(tc.startMs, tc.endMs)
			if start != tc.wantStartMs || end != tc.wantEndMs {
				t.Errorf("%+v.offsetsMs(%d, %d) = (%d, %d), want (%d, %d)", tc.c, tc.startMs, tc.endMs, start, end, tc.wantStartMs, tc.wantEndMs)
			}
			if err := tc.c.covers(tc.startMs, tc.endMs); (err != nil) != tc.wantCoverErr {
				t.Errorf("%+v.covers(%d, %d) = %v, want error %v", tc.c, tc.startMs, tc.endMs, err, tc.wantCoverErr)
			}
		})
	}
}

func TestFormatMicros(t *testing.T) {
	for us, want := range map[int64]string{0: "0.000000", 2_085_417: "2.085417", 4_000_000: "4.000000", 3_725_001_000: "3725.001000"} {
		if got := formatMicros(us); got != want {
			t.Errorf("formatMicros(%d) = %q, want %q", us, got, want)
		}
	}
}

func TestClipObjects(t *testing.T) {
	cfg := &common.BasicRunConfig{InputBucket: "low-res", InputFile: "films/doa.mp4"}
	if got, want := clipObject(cfg, "12"), "_derived/clips/films/doa.mp4/12.mp4"; got != want {
		t.Errorf("clipObject(%q, %q) = %q, want %q", cfg.InputFile, "12", got, want)
	}
	prefix := clipPrefix(cfg)
	if !strings.HasPrefix(prefix, common.DerivedPrefix) || !strings.HasSuffix(prefix, "/") {
		t.Errorf("clipPrefix(%q) = %q, want a folder under %s", cfg.InputFile, prefix, common.DerivedPrefix)
	}
	// Cleanup lists by prefix: it must not reach another file whose name starts the same way.
	other := clipObject(&common.BasicRunConfig{InputFile: "films/doa.mp4.bak"}, "1")
	if strings.HasPrefix(other, prefix) {
		t.Errorf("clipPrefix(%q) = %q also matches %q", cfg.InputFile, prefix, other)
	}
}

func TestClipSegments(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		setting *bool
		want    bool
	}{{nil, true}, {&on, true}, {&off, false}} {
		if got := clipSegments(cloud.Segmentation{ClipSegments: tc.setting}); got != tc.want {
			t.Errorf("clipSegments(clip_segments=%v) = %v, want %v", tc.setting, got, tc.want)
		}
	}
}

func TestUseClipKeepsWholeFileRequest(t *testing.T) {
	off := false
	whole := common.GenerateContentConfig{StartOffsetMs: 5_300, EndOffsetMs: 9_700}
	for name, cfg := range map[string]*common.GenaiRunConfig{
		"clips off": {CloudConfig: &cloud.Config{Segmentation: cloud.Segmentation{ClipSegments: &off}}},
		// The clip can't be cut (here the media path isn't absolute): the request keeps the whole file.
		"cut fails": {
			BasicRunConfig: common.BasicRunConfig{MountPoint: "relative", InputBucket: "low-res", InputFile: "doa.mp4"},
			CloudConfig:    &cloud.Config{},
		},
	} {
		req := whole
		useClip(cfg, &req, "1", 5_300, 9_700)
		if req != whole {
			t.Errorf("useClip(%s) changed the request to %+v, want %+v", name, req, whole)
		}
	}
}

func TestDeleteObjects(t *testing.T) {
	var tried []string
	n, err := deleteObjects(context.Background(), []string{"a.mp4", "b.mp4", "c.mp4"}, func(_ context.Context, name string) error {
		tried = append(tried, name)
		if name == "b.mp4" {
			return errors.New("permission denied")
		}
		return nil
	})
	if n != 2 || err == nil || !strings.Contains(err.Error(), "b.mp4") {
		t.Errorf("deleteObjects(a, b, c) with b failing = %d, %v; want 2 and an error naming b.mp4", n, err)
	}
	if want := []string{"a.mp4", "b.mp4", "c.mp4"}; !slices.Equal(tried, want) {
		t.Errorf("deleteObjects tried %v, want %v (carry on past a failure)", tried, want)
	}
}

func TestCutClipToTempRemovesFileOnError(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("FFPROBE_PATH", filepath.Join(dir, "no-ffprobe"))
	if path, _, err := cutClipToTemp(filepath.Join(dir, "missing.mp4"), 0, 1_000); err == nil {
		t.Fatalf("cutClipToTemp(missing file) = %q, nil; want error", path)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("cutClipToTemp(missing file) left %v in the temp dir, want nothing", left)
	}
}

// TestCutClipFrameAccurate cuts clips from generated videos with a known GOP
// and checks, frame by frame, that every frame of the requested span is in the
// clip, identical, and inside the clipping interval sent to the model.
func TestCutClipFrameAccurate(t *testing.T) {
	ffmpeg := fixtureFFmpeg(t)
	// 25 fps: keyframes every 2 s, frame times exact in milliseconds.
	fixture25 := makeFixture(t, ffmpeg, "25", 50, 12)
	// 23.976 fps: keyframes every 50 frames (2.0854166… s), frame times not whole milliseconds.
	fixture24 := makeFixture(t, ffmpeg, "24000/1001", 50, 12)

	tests := []struct {
		name           string
		src            string
		startMs, endMs int64 // 0 endMs: the media duration
		wantOrigin     int64
	}{
		{"keyframe before the start", fixture25, 5_300, 9_700, 4_000_000},
		{"start on a keyframe", fixture25, 6_000, 8_000, 6_000_000},
		{"first segment", fixture25, 0, 1_500, 0},
		{"last segment ends at the duration", fixture25, 9_500, 0, 8_000_000},
		{"23.976 fps, keyframe after the rounded start", fixture24, 2_085, 4_171, 2_085_417},
		{"23.976 fps, keyframe before the rounded start", fixture24, 4_171, 6_256, 4_170_834},
		{"23.976 fps, keyframe before the start", fixture24, 7_000, 9_000, 6_256_250},
		{"23.976 fps, last segment ends at the duration", fixture24, 10_500, 0, 10_427_084},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			endMs := tc.endMs
			if endMs == 0 {
				endMs = probeDurationMs(t, tc.src)
			}
			dst := filepath.Join(t.TempDir(), "clip.mp4")
			c, err := cutClip(tc.src, dst, tc.startMs, endMs)
			if err != nil {
				t.Fatalf("cutClip(%d-%d ms) error: %v", tc.startMs, endMs, err)
			}
			if c.OriginMicros != tc.wantOrigin {
				t.Errorf("cutClip(%d-%d ms) origin = %d µs, want %d µs (the keyframe at or before the start)", tc.startMs, endMs, c.OriginMicros, tc.wantOrigin)
			}
			startOff, endOff := c.offsetsMs(tc.startMs, endMs)
			// The interval maps back to the span's media times (within 1 ms), except
			// where the span starts before the clip or ends after it.
			if got, want := c.OriginMicros+startOff*1000, max(tc.startMs*1000, c.OriginMicros); abs64(got-want) > 1000 {
				t.Errorf("interval start %d ms in the clip is media time %d µs, want %d µs", startOff, got, want)
			}
			if got, want := c.OriginMicros+endOff*1000, min(endMs*1000, c.OriginMicros+c.DurationMicros); abs64(got-want) > 1000 {
				t.Errorf("interval end %d ms in the clip is media time %d µs, want %d µs", endOff, got, want)
			}

			srcFrames := decodeFrames(t, ffmpeg, tc.src)
			clipFrames := decodeFrames(t, ffmpeg, dst)
			var span []frame
			for _, f := range srcFrames {
				if ms := microsToMs(f.micros); ms >= tc.startMs && ms < endMs {
					span = append(span, f)
				}
			}
			if len(span) == 0 {
				t.Fatalf("no source frames in %d-%d ms", tc.startMs, endMs)
			}
			for i, f := range span {
				j := slices.IndexFunc(clipFrames, func(g frame) bool { return abs64(c.OriginMicros+g.micros-f.micros) <= 500 })
				if j < 0 {
					t.Fatalf("frame %d of the span (media %d µs) is not in the clip", i, f.micros)
				}
				if clipFrames[j].md5 != f.md5 {
					t.Errorf("frame %d of the span (media %d µs) differs in the clip", i, f.micros)
				}
				// Inside the interval sent to the model (1 ms rounding allowed).
				if ms := microsToMs(clipFrames[j].micros); ms < startOff-1 || ms >= endOff+1 {
					t.Errorf("frame %d of the span is at %d ms in the clip, outside the interval %d-%d ms", i, ms, startOff, endOff)
				}
			}
		})
	}
}

// fixtureFFmpeg points FFMPEG_PATH and FFPROBE_PATH at ffmpeg binaries for the
// fixture test: the environment's, then the repository's third_party build,
// then the PATH. It skips the test when there are none, and returns ffmpeg.
func fixtureFFmpeg(t *testing.T) string {
	t.Helper()
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x86_64"
	}
	vendored := filepath.Join("..", "..", "..", "third_party", "ffmpeg", runtime.GOOS+"_"+arch)
	candidates := [][2]string{
		{os.Getenv("FFMPEG_PATH"), os.Getenv("FFPROBE_PATH")},
		{filepath.Join(vendored, "ffmpeg"), filepath.Join(vendored, "ffprobe")},
	}
	if ff, err := exec.LookPath("ffmpeg"); err == nil {
		if fp, err := exec.LookPath("ffprobe"); err == nil {
			candidates = append(candidates, [2]string{ff, fp})
		}
	}
	for _, c := range candidates {
		ff, err1 := filepath.Abs(c[0])
		fp, err2 := filepath.Abs(c[1])
		if c[0] == "" || c[1] == "" || err1 != nil || err2 != nil || !executable(ff) || !executable(fp) {
			continue
		}
		t.Setenv("FFMPEG_PATH", ff)
		t.Setenv("FFPROBE_PATH", fp)
		return ff
	}
	t.Skip("ffmpeg and ffprobe not found; set FFMPEG_PATH and FFPROBE_PATH to run this test")
	return ""
}

func executable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
}

// makeFixture encodes a test video the way the proxy step does (H.264 with
// B-frames, AAC, index at the front), with a keyframe exactly every gop frames.
func makeFixture(t *testing.T, ffmpeg, rate string, gop, seconds int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.mp4")
	out, err := exec.Command(ffmpeg, "-v", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=160x120:rate=%s:duration=%d", rate, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", seconds),
		"-c:v", "libx264", "-g", strconv.Itoa(gop), "-keyint_min", strconv.Itoa(gop), "-sc_threshold", "0", "-bf", "2", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest", "-movflags", "+faststart", path).CombinedOutput()
	if err != nil {
		t.Skipf("can't encode a fixture with %s (needs lavfi and libx264): %v: %s", ffmpeg, err, out)
	}
	return path
}

func probeDurationMs(t *testing.T, path string) int64 {
	t.Helper()
	out, _, err := runFF(ffprobePath(), probeArgs, path)
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	p, err := parseProbe(out)
	if err != nil {
		t.Fatalf("parseProbe: %v", err)
	}
	return p.DurationMs
}

// frame is a decoded video frame: its start time and the MD5 of its pixels.
type frame struct {
	micros int64
	md5    string
}

// decodeFrames decodes every video frame of path, in presentation order.
func decodeFrames(t *testing.T, ffmpeg, path string) []frame {
	t.Helper()
	out, err := exec.Command(ffmpeg, "-v", "error", "-i", path, "-map", "0:v:0", "-fps_mode", "passthrough", "-f", "framemd5", "-").Output()
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	var num, den int64
	var frames []frame
	for _, line := range strings.Split(string(out), "\n") {
		if tb, ok := strings.CutPrefix(line, "#tb 0: "); ok {
			if num, den, err = parseRational(strings.TrimSpace(tb)); err != nil {
				t.Fatalf("decode %s: %v", path, err)
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ",") // stream, dts, pts, duration, size, md5
		if len(f) != 6 || den == 0 {
			t.Fatalf("decode %s: unexpected framemd5 line %q", path, line)
		}
		pts, err := strconv.ParseInt(strings.TrimSpace(f[2]), 10, 64)
		if err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		frames = append(frames, frame{int64(math.Round(float64(pts*num) * 1e6 / float64(den))), strings.TrimSpace(f[5])})
	}
	return frames
}
