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
	"encoding/json"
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
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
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
		{keyframeTime{-1024, 1, 12800}, -80_000},               // negative times round up too
		{keyframeTime{-1, 1, 12800}, -78},                      // -78.125 µs
		{keyframeTime{10_800_000_000_000, 1, 1_000_000_000}, 10_800_000_000},   // 3 h at 1 ns time base (would overflow int64)
		{keyframeTime{10_000_000_000, 1001, 30000}, 333_666_666_666_667},       // large pts*num (would overflow int64)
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

func TestClipEndOffsetAndCovers(t *testing.T) {
	tests := []struct {
		name           string
		c              clip
		startMs, endMs int64
		wantEndMs      int64
		wantCoverErr   bool
	}{
		{name: "keyframe before the start", c: clip{OriginMicros: 4_000_000, DurationMicros: 6_800_000}, startMs: 5_300, endMs: 9_700, wantEndMs: 5_700},
		{name: "start on the keyframe", c: clip{OriginMicros: 6_000_000, DurationMicros: 3_080_000}, startMs: 6_000, endMs: 8_000, wantEndMs: 2_000},
		// 23.976 fps: frame 50 starts at 2085.417 ms and is stored as 2085 ms.
		{name: "keyframe a fraction of a millisecond after the start", c: clip{OriginMicros: 2_085_417, DurationMicros: 3_100_000}, startMs: 2_085, endMs: 4_171, wantEndMs: 2_086},
		{name: "last segment ends at the duration", c: clip{OriginMicros: 8_000_000, DurationMicros: 4_000_000}, startMs: 9_500, endMs: 12_000, wantEndMs: 4_000},
		{name: "span past the end of the media (content type on a short file)", c: clip{OriginMicros: 0, DurationMicros: 12_010_000}, startMs: 0, endMs: 30_000, wantEndMs: 12_010},
		{name: "end rounds past the clip", c: clip{OriginMicros: 4_000_000, DurationMicros: 7_999_600}, startMs: 5_000, endMs: 12_000, wantEndMs: 7_999},
		{name: "clip starts after the span", c: clip{OriginMicros: 6_000_000, DurationMicros: 3_000_000}, startMs: 5_990, endMs: 8_000, wantEndMs: 2_000, wantCoverErr: true},
		{name: "clip ends before the span", c: clip{OriginMicros: 0, DurationMicros: 5_000_000}, startMs: 6_000, endMs: 8_000, wantEndMs: 5_000, wantCoverErr: true},
		{name: "zero effective interval (1 ms span with +1 ms keyframe slack)", c: clip{OriginMicros: 2_001_000, DurationMicros: 2_000_000}, startMs: 2_000, endMs: 2_001, wantEndMs: 0, wantCoverErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.c.endOffsetMs(tc.endMs); got != tc.wantEndMs {
				t.Errorf("%+v.endOffsetMs(%d) = %d, want %d", tc.c, tc.endMs, got, tc.wantEndMs)
			}
			if err := tc.c.covers(tc.startMs, tc.endMs); (err != nil) != tc.wantCoverErr {
				t.Errorf("%+v.covers(%d, %d) = %v, want error %v", tc.c, tc.startMs, tc.endMs, err, tc.wantCoverErr)
			}
		})
	}
	if got := (clip{OriginMicros: 2_085_417}).originMs(); got != 2_085 {
		t.Errorf("originMs() of a clip from 2085.417 ms = %d, want 2085", got)
	}
}

func TestCheckLeadIn(t *testing.T) {
	tests := []struct {
		name                 string
		originMicros         int64
		startMs, maxLeadInMs int64
		wantLong             bool
	}{
		{"exactly the limit", 4_000_000, 5_000, maxSegmentLeadInMs, false},
		{"a microsecond over", 3_999_999, 5_000, maxSegmentLeadInMs, true},
		{"keyframe a fraction of a millisecond after the start", 2_085_417, 2_085, maxSegmentLeadInMs, false},
		{"7.96 s lead-in (the measured probe)", 2_893_720_000, 2_901_680, maxSegmentLeadInMs, true},
		{"7.96 s lead-in, windows take any", 2_893_720_000, 2_901_680, anyLeadIn, false},
	}
	for _, tc := range tests {
		err := checkLeadIn(tc.originMicros, tc.startMs, tc.maxLeadInMs)
		if errors.Is(err, errLongLeadIn) != tc.wantLong || (err != nil && !tc.wantLong) {
			t.Errorf("%s: checkLeadIn(%d, %d, %d) = %v, want long lead-in %v", tc.name, tc.originMicros, tc.startMs, tc.maxLeadInMs, err, tc.wantLong)
		}
	}
}

func TestMediaTime(t *testing.T) {
	// The cut 4.0 s into the measured probe's interval (S = 2901.68 s): a range
	// inside the whole file reports it from S, a clip from its keyframe K = 2893.72 s.
	const cutMs = 2_905_680
	if got := mediaTimeMs(2_901_680, 4_000); got != cutMs {
		t.Errorf("mediaTimeMs(S, 4.0 s) = %d, want %d", got, cutMs)
	}
	if got := mediaTimeMs(2_893_720, 11_960); got != cutMs {
		t.Errorf("mediaTimeMs(K, 11.96 s) = %d, want %d", got, cutMs)
	}
	if got := modelTimeMs(2_893_720, cutMs); got != 11_960 {
		t.Errorf("modelTimeMs(K, %d) = %d, want 11960", cutMs, got)
	}
}

func TestClipStats(t *testing.T) {
	var s clipStats
	for _, o := range []clipOutcome{clipSent, clipSent, clipLongLeadIn, clipFailed, clipOff} {
		s.add(o)
	}
	want := "2 sent as clips, 3 as ranges inside the whole file (1 with a lead-in over 1000 ms, 1 where the clip failed, 1 with clips off)"
	if got := s.String(); got != want {
		t.Errorf("clipStats.String() = %q, want %q", got, want)
	}
	var none *clipStats
	none.add(clipSent) // a nil counter is a no-op
}

func TestStoredTimeOrigin(t *testing.T) {
	summary, err := json.Marshal(model.MediaSummary{Title: "Film", SegmentTimeStamps: []*model.TimeSpan{{Start: "00:00:00", End: "00:05:08"}}})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := withTimeOrigin(string(summary), 236_500)
	if err != nil {
		t.Fatalf("withTimeOrigin(...) error: %v", err)
	}
	if got := storedTimeOriginMs(stored, 240_000); got != 236_500 {
		t.Errorf("storedTimeOriginMs(stored) = %d, want 236500", got)
	}
	// The stored output still reads as a summary.
	var back model.MediaSummary
	if err := json.Unmarshal([]byte(stored), &back); err != nil || back.Title != "Film" || len(back.SegmentTimeStamps) != 1 || back.SegmentTimeStamps[0].End != "00:05:08" {
		t.Errorf("json.Unmarshal(stored) = %+v, %v; want the original summary", back, err)
	}
	// Outputs written without an origin (earlier releases) count from the window start.
	for _, old := range []string{string(summary), "not json"} {
		if got := storedTimeOriginMs(old, 240_000); got != 240_000 {
			t.Errorf("storedTimeOriginMs(%.20q) = %d, want the default 240000", old, got)
		}
	}
}

func TestChunkMediaSpans(t *testing.T) {
	spans := func(times ...string) []*model.TimeSpan {
		var out []*model.TimeSpan
		for i := 0; i+1 < len(times); i++ {
			out = append(out, &model.TimeSpan{Start: times[i], End: times[i+1]})
		}
		return out
	}
	chunk := ChunkConfig{StartOffsetSec: 300, EndOffsetSec: 600}
	tests := []struct {
		name     string
		originMs int64
		model    []*model.TimeSpan
		want     []string // start, end pairs
	}{
		{"range inside the whole file (as before)", 300_000, spans("00:00:00", "00:01:40", "00:05:00"),
			[]string{"00:05:00", "00:06:40", "00:06:40", "00:10:00"}},
		// The clip starts 3.5 s before the chunk: the first 2 s are lead-in only, and
		// the next segment starts at the chunk start, where the previous chunk ends.
		{"clip from a keyframe 3.5 s before the chunk", 296_500, spans("00:00:00", "00:00:02", "00:00:45", "00:05:03"),
			[]string{"00:05:00", "00:05:42", "00:05:42", "00:10:00"}},
		// Model end 1-2 s over videoLength (permitted by validation tolerance) is clamped to chunk end.
		{"model end past chunk end is clamped", 296_500, spans("00:00:00", "00:05:05"),
			[]string{"00:05:00", "00:10:00"}},
	}
	for _, tc := range tests {
		origFirst := tc.model[0].Start
		var got []string
		for _, s := range chunk.mediaSpans(tc.model, tc.originMs) {
			got = append(got, s.Start, s.End)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: mediaSpans(origin %d) = %v, want %v", tc.name, tc.originMs, got, tc.want)
		}
		if tc.model[0].Start != origFirst {
			t.Errorf("%s: mediaSpans mutated input span Start from %q to %q", tc.name, origFirst, tc.model[0].Start)
		}
	}
}

func TestFormatMicros(t *testing.T) {
	for us, want := range map[int64]string{-1_500_000: "0.000000", 0: "0.000000", 2_085_417: "2.085417", 4_000_000: "4.000000", 3_725_001_000: "3725.001000"} {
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

// TestFromClipStart checks the request for a clip: sent from its first frame
// (start offset 0) to the span end rounded up to a whole second (capped at the
// clip duration), timed from the clip's keyframe, with stale whole-file second
// offsets cleared.
func TestFromClipStart(t *testing.T) {
	t.Run("clears stale whole-file offsets and rounds end up", func(t *testing.T) {
		// The measured probe: S = 2901.68 s, keyframe K = 2893.72 s, a 14 s span (21.96 s in clip).
		req := common.GenerateContentConfig{StartOffset: 2901, EndOffset: 2916, StartOffsetMs: 2_901_680, EndOffsetMs: 2_915_680, TimeOriginMs: 2_901_680}
		c := clip{URI: "gs://low-res/_derived/clips/charade.mp4/41.mp4", OriginMicros: 2_893_720_000, DurationMicros: 22_960_000}
		fromClipStart(&req, c, 2_915_680)
		want := common.GenerateContentConfig{FileURI: c.URI, StartOffsetMs: 0, EndOffsetMs: 22_000, TimeOriginMs: 2_893_720}
		if req != want {
			t.Errorf("fromClipStart(...) = %+v, want %+v", req, want)
		}
	})

	t.Run("sub-second end at 12.3 s rounds up to 13000 ms", func(t *testing.T) {
		var req common.GenerateContentConfig
		c := clip{URI: "gs://low-res/_derived/clips/sample.mp4/1.mp4", OriginMicros: 10_000_000, DurationMicros: 13_300_000}
		fromClipStart(&req, c, 22_300)
		want := common.GenerateContentConfig{FileURI: c.URI, StartOffsetMs: 0, EndOffsetMs: 13_000, TimeOriginMs: 10_000}
		if req != want {
			t.Errorf("fromClipStart(12.3 s end) = %+v, want %+v", req, want)
		}
	})

	t.Run("exact whole-second end stays unchanged", func(t *testing.T) {
		var req common.GenerateContentConfig
		c := clip{URI: "gs://low-res/_derived/clips/sample.mp4/2.mp4", OriginMicros: 10_000_000, DurationMicros: 13_000_000}
		fromClipStart(&req, c, 22_000)
		if req.EndOffsetMs != 12_000 {
			t.Errorf("fromClipStart(12.0 s end) EndOffsetMs = %d, want 12000", req.EndOffsetMs)
		}
	})

	t.Run("rounded end past clip duration is capped at clip duration", func(t *testing.T) {
		var req common.GenerateContentConfig
		c := clip{URI: "gs://low-res/_derived/clips/sample.mp4/3.mp4", OriginMicros: 10_000_000, DurationMicros: 12_600_000}
		fromClipStart(&req, c, 22_300)
		want := common.GenerateContentConfig{FileURI: c.URI, StartOffsetMs: 0, EndOffsetMs: 12_600, TimeOriginMs: 10_000}
		if req != want {
			t.Errorf("fromClipStart(capped) = %+v, want %+v", req, want)
		}
	})
}

func TestCleanupClipNoOpWhenNotSent(t *testing.T) {
	// Must not touch the storage client (nil here) when no clip was uploaded.
	cfg := &common.BasicRunConfig{}
	for _, o := range []clipOutcome{clipOff, clipLongLeadIn, clipFailed} {
		cleanupClip(cfg, "1", o)
	}
}

func TestCutClipAtRejectsInvalidSpan(t *testing.T) {
	for _, tc := range []struct {
		name           string
		origin, s, e   int64
	}{
		{"end == start", 0, 5_000, 5_000},
		{"end < start", 0, 5_000, 4_000},
		{"negative origin", -1, 0, 5_000},
		{"origin after start", 6_000_000, 5_000, 8_000},
	} {
		if _, err := cutClipAt(context.Background(), "/no/such/file.mp4", "/no/out.mp4", tc.origin, tc.s, tc.e); err == nil {
			t.Errorf("%s: cutClipAt(%d, %d, %d) = nil, want error", tc.name, tc.origin, tc.s, tc.e)
		}
	}
}

func TestUseClipKeepsWholeFileRequest(t *testing.T) {
	off := false
	whole := common.GenerateContentConfig{StartOffsetMs: 5_300, EndOffsetMs: 9_700, TimeOriginMs: 5_300}
	for _, tc := range []struct {
		name string
		cfg  *common.GenaiRunConfig
		want clipOutcome
	}{
		{"clips off", &common.GenaiRunConfig{CloudConfig: &cloud.Config{Segmentation: cloud.Segmentation{ClipSegments: &off}}}, clipOff},
		// The clip can't be cut (here the media path isn't absolute): the request keeps the whole file.
		{"cut fails", &common.GenaiRunConfig{
			BasicRunConfig: common.BasicRunConfig{MountPoint: "relative", InputBucket: "low-res", InputFile: "doa.mp4"},
			CloudConfig:    &cloud.Config{},
		}, clipFailed},
	} {
		req := whole
		if got := useClip(tc.cfg, &req, "1", 5_300, 9_700, maxSegmentLeadInMs); got != tc.want || req != whole {
			t.Errorf("useClip(%s) = %v with request %+v, want %v with %+v", tc.name, got, req, tc.want, whole)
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
	t.Setenv("FFMPEG_PATH", filepath.Join(dir, "no-ffmpeg"))
	t.Setenv("FFPROBE_PATH", filepath.Join(dir, "no-ffprobe"))
	if path, _, err := cutClipToTemp(context.Background(), filepath.Join(dir, "missing.mp4"), 0, 0, 1_000); err == nil {
		t.Fatalf("cutClipToTemp(missing file) = %q, nil; want error", path)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("cutClipToTemp(missing file) left %v in the temp dir, want nothing", left)
	}
}

func cutClip(src, dst string, startMs, endMs int64) (clip, error) {
	origin, err := keyframeBefore(context.Background(), src, startMs)
	if err != nil {
		return clip{}, err
	}
	return cutClipAt(context.Background(), src, dst, origin, startMs, endMs)
}

// TestCutClipFrameAccurate cuts clips from generated videos with a known GOP
// and checks, frame by frame, that every frame of the requested span is in the
// clip, identical, inside the clipping interval sent to the model (from the
// clip's first frame to the span end), and converted back to its media time
// through the clip's time origin.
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
		segmentClip    bool // lead-in at most maxSegmentLeadInMs: a segment is sent as a clip
	}{
		{"keyframe 1.3 s before the start", fixture25, 5_300, 9_700, 4_000_000, false},
		{"keyframe 0.96 s before the start", fixture25, 4_960, 7_000, 4_000_000, true},
		{"start on a keyframe", fixture25, 6_000, 8_000, 6_000_000, true},
		{"first segment", fixture25, 0, 1_500, 0, true},
		{"last segment ends at the duration", fixture25, 9_500, 0, 8_000_000, false},
		{"23.976 fps, keyframe after the rounded start", fixture24, 2_085, 4_171, 2_085_417, true},
		{"23.976 fps, keyframe before the rounded start", fixture24, 4_171, 6_256, 4_170_834, true},
		{"23.976 fps, keyframe 0.74 s before the start", fixture24, 7_000, 9_000, 6_256_250, true},
		{"23.976 fps, last segment ends at the duration", fixture24, 10_500, 0, 10_427_084, true},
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
			if got := checkLeadIn(c.OriginMicros, tc.startMs, maxSegmentLeadInMs) == nil; got != tc.segmentClip {
				t.Errorf("checkLeadIn(%d µs, %d ms) allows a segment clip = %v, want %v", c.OriginMicros, tc.startMs, got, tc.segmentClip)
			}
			// The interval runs from the clip's first frame to the span end (within
			// 1 ms), or to the clip's end for a span that runs to the end of the media.
			endOff := c.endOffsetMs(endMs)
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
				// Inside the interval sent to the model (1 ms rounding allowed), and a
				// time the model gives for it converts back to its media time.
				ms := microsToMs(clipFrames[j].micros)
				if ms >= endOff+1 {
					t.Errorf("frame %d of the span is at %d ms in the clip, past the interval end %d ms", i, ms, endOff)
				}
				if got := mediaTimeMs(c.originMs(), ms); abs64(got-microsToMs(f.micros)) > 1 {
					t.Errorf("frame %d of the span: clip time %d ms converts to media time %d ms, want %d ms", i, ms, got, microsToMs(f.micros))
				}
			}
		})
	}

	// A segment whose clip would start more than maxSegmentLeadInMs early keeps
	// its request into the whole file, decided before anything is cut or stored.
	t.Run("segment with a long lead-in keeps the whole file", func(t *testing.T) {
		dir := filepath.Dir(fixture25)
		cfg := &common.GenaiRunConfig{
			BasicRunConfig: common.BasicRunConfig{MountPoint: filepath.Dir(dir), InputBucket: filepath.Base(dir), InputFile: filepath.Base(fixture25)},
			CloudConfig:    &cloud.Config{},
		}
		whole := common.GenerateContentConfig{StartOffsetMs: 5_300, EndOffsetMs: 9_700, TimeOriginMs: 5_300}
		req := whole
		if got := useClip(cfg, &req, "3", 5_300, 9_700, maxSegmentLeadInMs); got != clipLongLeadIn || req != whole {
			t.Errorf("useClip(segment with a 1.3 s lead-in) = %v with request %+v, want %v with %+v", got, req, clipLongLeadIn, whole)
		}
	})

	t.Run("no-audio video cuts cleanly", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "silent.mp4")
		if out, err := exec.Command(ffmpeg, "-v", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=160x120:rate=25:duration=6",
			"-c:v", "libx264", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
			"-movflags", "+faststart", src).CombinedOutput(); err != nil {
			t.Fatalf("encode silent fixture: %v: %s", err, out)
		}
		dst := filepath.Join(t.TempDir(), "clip.mp4")
		c, err := cutClip(src, dst, 2_000, 4_000)
		if err != nil {
			t.Fatalf("cutClip(no-audio) error: %v", err)
		}
		if c.OriginMicros != 2_000_000 || c.endOffsetMs(4_000) != 2_000 {
			t.Errorf("cutClip(no-audio) = %+v, want origin 2s and endOffset 2000ms", c)
		}
	})

	t.Run("audio-only media returns errNoVideo", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "audio.mp4")
		if out, err := exec.Command(ffmpeg, "-v", "error", "-y",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4",
			"-c:a", "aac", src).CombinedOutput(); err != nil {
			t.Fatalf("encode audio fixture: %v: %s", err, out)
		}
		if _, err := cutClip(src, filepath.Join(t.TempDir(), "clip.mp4"), 0, 2_000); !errors.Is(err, errNoVideo) {
			t.Errorf("cutClip(audio-only) error = %v, want errNoVideo", err)
		}
	})
}

// fixtureFFmpeg points FFMPEG_PATH and FFPROBE_PATH at ffmpeg binaries for the
// fixture test: the environment's, then Bazel's copy_ffmpeg runfiles (bin/),
// then third_party/ffmpeg, then PATH. It skips the test when there are none.
func fixtureFFmpeg(t *testing.T) string {
	t.Helper()
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x86_64"
	}
	bazelBin := filepath.Join("..", "..", "..", "bin")
	vendored := filepath.Join("..", "..", "..", "third_party", "ffmpeg", runtime.GOOS+"_"+arch)
	candidates := [][2]string{
		{os.Getenv("FFMPEG_PATH"), os.Getenv("FFPROBE_PATH")},
		{filepath.Join(bazelBin, "ffmpeg"), filepath.Join(bazelBin, "ffprobe")},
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
