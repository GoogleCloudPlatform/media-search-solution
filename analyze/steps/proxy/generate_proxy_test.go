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
	"runtime"
	"slices"
	"strconv"
	"testing"
)

func TestBuildProxyArgs(t *testing.T) {
	tests := []struct {
		name     string
		width    string
		interval string
		want     []string
		wantErr  bool
	}{
		{
			name:     "default interval 1s",
			width:    "740",
			interval: DefaultKeyframeIntervalSec,
			want: []string{
				"-analyzeduration", "0", "-probesize", "5000000", "-y", "-hide_banner",
				"-i", "/mnt/hi/in.mov",
				// One argument: \, keeps the comma inside min() from splitting the filter graph.
				"-filter:v", `scale=w=trunc(min(iw\,740)/2)*2:h=-2`,
				"-filter:a", "aformat=channel_layouts=stereo|mono", "-b:a", "128k",
				"-movflags", "+faststart",
				"-f", "mp4",
				"-force_key_frames", "expr:gte(t,n_forced*1)",
				"/tmp/out",
			},
		},
		{
			name:     "interval 2s",
			width:    "740",
			interval: "2",
			want: []string{
				"-analyzeduration", "0", "-probesize", "5000000", "-y", "-hide_banner",
				"-i", "/mnt/hi/in.mov",
				"-filter:v", `scale=w=trunc(min(iw\,740)/2)*2:h=-2`,
				"-filter:a", "aformat=channel_layouts=stereo|mono", "-b:a", "128k",
				"-movflags", "+faststart",
				"-f", "mp4",
				"-force_key_frames", "expr:gte(t,n_forced*2)",
				"/tmp/out",
			},
		},
		{
			name:     "interval 0 disables forced keyframes",
			width:    "740",
			interval: "0",
			want: []string{
				"-analyzeduration", "0", "-probesize", "5000000", "-y", "-hide_banner",
				"-i", "/mnt/hi/in.mov",
				"-filter:v", `scale=w=trunc(min(iw\,740)/2)*2:h=-2`,
				"-filter:a", "aformat=channel_layouts=stereo|mono", "-b:a", "128k",
				"-movflags", "+faststart",
				"-f", "mp4", "/tmp/out",
			},
		},
		{name: "negative interval", width: "740", interval: "-1", wantErr: true},
		{name: "non-numeric interval", width: "740", interval: "abc", wantErr: true},
		{name: "fractional interval", width: "740", interval: "1.5", wantErr: true},
		{name: "empty interval", width: "740", interval: "", wantErr: true},
		{name: "non-numeric width", width: "wide", interval: "1", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildProxyArgs(DefaultArgsStringTemplate, "/mnt/hi/in.mov", tc.width, tc.interval, "/tmp/out")
			if (err != nil) != tc.wantErr {
				t.Fatalf("buildProxyArgs() error = %v, wantErr = %v", err, tc.wantErr)
			}
			if !tc.wantErr && !slices.Equal(got, tc.want) {
				t.Errorf("buildProxyArgs() =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func resolveFFTool(t *testing.T, envVar, name string) string {
	t.Helper()
	if p := os.Getenv(envVar); p != "" {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
		t.Skipf("%s=%q not found; skipping ffmpeg integration test", envVar, p)
	}
	if p := filepath.Join("..", "..", "..", "bin", name); fileExists(p) {
		return p
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		p := filepath.Join("..", "..", "..", "third_party", "ffmpeg", "linux_x86_64", name)
		if fileExists(p) {
			return p
		}
	}
	t.Skipf("%s not set and vendored %s not found; skipping ffmpeg integration test", envVar, name)
	return ""
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func runCmd(t *testing.T, bin string, args ...string) []byte {
	t.Helper()
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v failed: %v\n%s", bin, args, err, out)
	}
	return out
}

func TestProxyFFmpeg(t *testing.T) {
	ffmpeg := resolveFFTool(t, "FFMPEG_PATH", "ffmpeg")
	ffprobe := resolveFFTool(t, "FFPROBE_PATH", "ffprobe")

	t.Run("static 5s video produces keyframes at most 1.05s apart", func(t *testing.T) {
		dir := t.TempDir()
		in := filepath.Join(dir, "static.mp4")
		out := filepath.Join(dir, "proxy.mp4")
		// Static solid frame encodes with a single keyframe at t=0 by default.
		runCmd(t, ffmpeg, "-y", "-hide_banner", "-v", "error",
			"-f", "lavfi", "-i", "color=c=blue:s=320x180:r=24:d=5",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", in)

		args, err := buildProxyArgs(DefaultArgsStringTemplate, in, "740", "1", out)
		if err != nil {
			t.Fatalf("buildProxyArgs() error = %v", err)
		}
		runCmd(t, ffmpeg, args...)

		raw := runCmd(t, ffprobe, "-v", "error",
			"-select_streams", "v:0",
			"-skip_frame", "nokey",
			"-show_entries", "frame=best_effort_timestamp_time",
			"-of", "json", out)
		var probed struct {
			Frames []struct {
				PTS string `json:"best_effort_timestamp_time"`
			} `json:"frames"`
		}
		if err := json.Unmarshal(raw, &probed); err != nil {
			t.Fatalf("unmarshal ffprobe output: %v\n%s", err, raw)
		}
		if len(probed.Frames) < 5 {
			t.Fatalf("got %d keyframes (%+v), want at least 5 for a 5s video", len(probed.Frames), probed.Frames)
		}
		var times []float64
		for _, f := range probed.Frames {
			ts, err := strconv.ParseFloat(f.PTS, 64)
			if err != nil {
				t.Fatalf("parse keyframe timestamp %q: %v", f.PTS, err)
			}
			times = append(times, ts)
		}
		maxGap := times[0]
		for i := 1; i < len(times); i++ {
			if g := times[i] - times[i-1]; g > maxGap {
				maxGap = g
			}
		}
		if tail := 5.0 - times[len(times)-1]; tail > maxGap {
			maxGap = tail
		}
		if maxGap > 1.05 {
			t.Errorf("max keyframe gap = %.3fs (keyframes %v), want <= 1.05s", maxGap, times)
		}
	})

	t.Run("5.1 audio downmixes to stereo with explicit layout", func(t *testing.T) {
		dir := t.TempDir()
		in := filepath.Join(dir, "surround.mkv")
		out := filepath.Join(dir, "proxy.mp4")
		runCmd(t, ffmpeg, "-y", "-hide_banner", "-v", "error",
			"-f", "lavfi", "-i", "color=c=black:s=320x180:r=24:d=2",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
			"-filter_complex", "[1:a]pan=5.1|FL=c0|FR=c0|FC=c0|LFE=c0|BL=c0|BR=c0[a]",
			"-map", "0:v", "-map", "[a]",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "ac3", in)

		args, err := buildProxyArgs(DefaultArgsStringTemplate, in, "740", "1", out)
		if err != nil {
			t.Fatalf("buildProxyArgs() error = %v", err)
		}
		runCmd(t, ffmpeg, args...)

		raw := runCmd(t, ffprobe, "-v", "error",
			"-select_streams", "a",
			"-show_entries", "stream=channels,channel_layout",
			"-of", "json", out)
		var probed struct {
			Streams []struct {
				Channels      int    `json:"channels"`
				ChannelLayout string `json:"channel_layout"`
			} `json:"streams"`
		}
		if err := json.Unmarshal(raw, &probed); err != nil {
			t.Fatalf("unmarshal ffprobe output: %v\n%s", err, raw)
		}
		if len(probed.Streams) != 1 {
			t.Fatalf("got %d audio streams (%+v), want 1", len(probed.Streams), probed.Streams)
		}
		if s := probed.Streams[0]; s.Channels != 2 || s.ChannelLayout != "stereo" {
			t.Errorf("audio stream = %+v, want channels=2 channel_layout=stereo", s)
		}
	})

	t.Run("mono audio stays mono without upmixing", func(t *testing.T) {
		dir := t.TempDir()
		in := filepath.Join(dir, "mono.mp4")
		out := filepath.Join(dir, "proxy.mp4")
		runCmd(t, ffmpeg, "-y", "-hide_banner", "-v", "error",
			"-f", "lavfi", "-i", "color=c=red:s=320x180:r=24:d=2",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", in)

		args, err := buildProxyArgs(DefaultArgsStringTemplate, in, "740", "1", out)
		if err != nil {
			t.Fatalf("buildProxyArgs() error = %v", err)
		}
		runCmd(t, ffmpeg, args...)

		raw := runCmd(t, ffprobe, "-v", "error",
			"-select_streams", "a",
			"-show_entries", "stream=channels,channel_layout",
			"-of", "json", out)
		var probed struct {
			Streams []struct {
				Channels      int    `json:"channels"`
				ChannelLayout string `json:"channel_layout"`
			} `json:"streams"`
		}
		if err := json.Unmarshal(raw, &probed); err != nil {
			t.Fatalf("unmarshal ffprobe output: %v\n%s", err, raw)
		}
		if len(probed.Streams) != 1 {
			t.Fatalf("got %d audio streams (%+v), want 1", len(probed.Streams), probed.Streams)
		}
		if s := probed.Streams[0]; s.Channels != 1 || s.ChannelLayout != "mono" {
			t.Errorf("audio stream = %+v, want channels=1 channel_layout=mono", s)
		}
	})

	t.Run("video-only input succeeds with zero audio streams", func(t *testing.T) {
		dir := t.TempDir()
		in := filepath.Join(dir, "silent.mp4")
		out := filepath.Join(dir, "proxy.mp4")
		runCmd(t, ffmpeg, "-y", "-hide_banner", "-v", "error",
			"-f", "lavfi", "-i", "color=c=green:s=320x180:r=24:d=2",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", in)

		args, err := buildProxyArgs(DefaultArgsStringTemplate, in, "740", "1", out)
		if err != nil {
			t.Fatalf("buildProxyArgs() error = %v", err)
		}
		runCmd(t, ffmpeg, args...)

		raw := runCmd(t, ffprobe, "-v", "error",
			"-show_entries", "stream=codec_type",
			"-of", "json", out)
		var probed struct {
			Streams []struct {
				CodecType string `json:"codec_type"`
			} `json:"streams"`
		}
		if err := json.Unmarshal(raw, &probed); err != nil {
			t.Fatalf("unmarshal ffprobe output: %v\n%s", err, raw)
		}
		var video, audio int
		for _, s := range probed.Streams {
			switch s.CodecType {
			case "video":
				video++
			case "audio":
				audio++
			}
		}
		if video != 1 || audio != 0 {
			t.Errorf("got %d video and %d audio streams, want 1 video and 0 audio", video, audio)
		}
	})
}
