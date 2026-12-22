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
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/genai"
)

type fakeEmbedder struct {
	fn func(ctx context.Context, modelName string, contents []*genai.Content, cfg *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error)
}

func (f fakeEmbedder) EmbedContent(ctx context.Context, modelName string, contents []*genai.Content, cfg *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
	return f.fn(ctx, modelName, contents, cfg)
}

func fastRetryPolicy() cloud.RetryPolicy {
	return cloud.RetryPolicy{
		Initial:     time.Millisecond,
		Max:         5 * time.Millisecond,
		Budget:      100 * time.Millisecond,
		MaxAttempts: 3,
	}
}

func TestShotEmbedEnabledAndMode(t *testing.T) {
	cfg := cloud.NewConfig()
	cfg.Segmentation.Mode = SegmentationModeWindowed
	cfg.Shots.Enabled = true
	cfg.Shots.Embed = true
	cfg.BigQueryDataSource.ShotEmbeddingTable = "shot_embeddings"
	if !shotEmbedEnabled(cfg) {
		t.Fatal("shotEmbedEnabled = false, want true")
	}

	cfgNoTable := *cfg
	cfgNoTable.BigQueryDataSource.ShotEmbeddingTable = ""
	if shotEmbedEnabled(&cfgNoTable) {
		t.Error("shotEmbedEnabled without table = true, want false")
	}

	cfgDisabled := *cfg
	cfgDisabled.Shots.Embed = false
	if shotEmbedEnabled(&cfgDisabled) {
		t.Error("shotEmbedEnabled with Embed=false = true, want false")
	}

	cfgChunked := *cfg
	cfgChunked.Segmentation.Mode = "chunked"
	if shotEmbedEnabled(&cfgChunked) {
		t.Error("shotEmbedEnabled in chunked mode = true, want false")
	}

	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", visualEmbedFrames, false},
		{"frames", visualEmbedFrames, false},
		{"video", visualEmbedVideo, false},
		{"none", visualEmbedNone, false},
		{"audio", "", true},
	} {
		got, err := normalizeVisualEmbedMode(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("normalizeVisualEmbedMode(%q) err = %v, wantErr %v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Errorf("normalizeVisualEmbedMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Unknown mode fails before touching BigQuery or media paths.
	stepCfg := &common.GenaiStepConfig{
		GenaiRunConfig: &common.GenaiRunConfig{CloudConfig: cloud.NewConfig()},
	}
	stepCfg.GenaiRunConfig.CloudConfig.Shots.VisualEmbedding = "bogus"
	if _, _, err := generateShotEmbeddings(stepCfg, &model.Media{}, cloud.VertexAiEmbeddingModel{}); err == nil {
		t.Error("generateShotEmbeddings with bogus mode = nil, want error")
	}
}

func TestFormatShotEmbedTextAnalysis(t *testing.T) {
	sh := &model.Shot{
		Description:  "  Wide view of a harbor. ",
		People:       []string{"dock worker", "  "},
		OnScreenText: " PIER 9 ",
	}
	want := "Wide view of a harbor.\nPeople: dock worker\nOn-screen text: PIER 9"
	if got := formatShotEmbedText(sh); got != want {
		t.Errorf("formatShotEmbedText = %q, want %q", got, want)
	}
	if got := formatShotEmbedText(&model.Shot{}); got != "" {
		t.Errorf("formatShotEmbedText(empty) = %q, want empty", got)
	}
}

func TestPlanShotEmbeddingTasksModesAndClamping(t *testing.T) {
	media := &model.Media{
		Id: "m1",
		Segments: []*model.Segment{{
			SequenceNumber: 1,
			Shots: []*model.Shot{
				{Index: 1, StartMs: 0, EndMs: 180_000, Description: "Long continuous take."},
				{Index: 2, StartMs: 5000, EndMs: 5000, Description: "   "}, // empty text & zero-length span
				{Index: 3, StartMs: 5000, EndMs: 5500, Description: "Short sub-second shot."},
			},
		}},
	}

	t.Run("frames mode", func(t *testing.T) {
		tasks, stats := planShotEmbeddingTasks(media, visualEmbedFrames, "/mnt/b/v.mp4", "", 120, nil)
		// Shot 1: 1 text + 3 frames; Shot 2: 0 (2 skipped); Shot 3: 1 text + 3 frames.
		if len(tasks) != 8 {
			t.Fatalf("len(tasks) = %d, want 8", len(tasks))
		}
		if stats.skipped != 2 || stats.clamped != 0 || stats.mode != visualEmbedFrames {
			t.Errorf("stats = %+v, want skipped=2 clamped=0 mode=frames", stats)
		}
	})

	t.Run("video mode clamps to 120s default and logs warning", func(t *testing.T) {
		var logs []string
		logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
		tasks, stats := planShotEmbeddingTasks(media, visualEmbedVideo, "", "gs://b/v.mp4", 0, logf)
		// Shot 1: text + clamped video; Shot 2: skipped x2; Shot 3: text + video.
		if len(tasks) != 4 {
			t.Fatalf("len(tasks) = %d, want 4", len(tasks))
		}
		if stats.clamped != 1 || stats.skipped != 2 {
			t.Errorf("stats = %+v, want clamped=1 skipped=2", stats)
		}
		if len(logs) != 1 || !strings.Contains(logs[0], "clamping") {
			t.Errorf("logs = %v, want 1 clamping warning", logs)
		}
		if tasks[1].kind != model.ShotEmbeddingKindVideo || tasks[1].startMs != 0 || tasks[1].endMs != 120_000 {
			t.Errorf("shot 1 video task = %+v, want 0..120000", tasks[1])
		}
		contents, err := buildShotEmbedContents(context.Background(), tasks[1], nil)
		if err != nil {
			t.Fatal(err)
		}
		part := contents[0].Parts[0]
		if part.FileData == nil || part.FileData.FileURI != "gs://b/v.mp4" {
			t.Fatalf("FileData = %+v, want gs://b/v.mp4", part.FileData)
		}
		if part.VideoMetadata == nil || part.VideoMetadata.StartOffset != 0 || part.VideoMetadata.EndOffset != 120*time.Second || part.VideoMetadata.FPS != nil {
			t.Errorf("VideoMetadata = %+v, want 0..120s with nil FPS", part.VideoMetadata)
		}
	})

	t.Run("none mode", func(t *testing.T) {
		tasks, stats := planShotEmbeddingTasks(media, visualEmbedNone, "", "", 120, nil)
		if len(tasks) != 2 {
			t.Fatalf("len(tasks) = %d, want 2 text-only tasks", len(tasks))
		}
		if stats.skipped != 1 {
			t.Errorf("stats.skipped = %d, want 1 (empty description only)", stats.skipped)
		}
	})
}

func TestRunShotEmbeddingTasksRetryPartialFailureAndDims(t *testing.T) {
	t.Run("retries transient 429 and continues past partial failures", func(t *testing.T) {
		tasks := []shotEmbedTask{
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindText, text: "retry me"},
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameFirst, framePath: "/mnt/b/v.mp4", frameTimeMs: 150},
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameMiddle, framePath: "/mnt/b/v.mp4", frameTimeMs: 500},
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameLast, framePath: "/mnt/b/v.mp4", frameTimeMs: 850},
		}
		var textAttempts atomic.Int32
		emb := fakeEmbedder{fn: func(_ context.Context, _ string, contents []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
			p := contents[0].Parts[0]
			if p.Text == "retry me" {
				if textAttempts.Add(1) == 1 {
					return nil, genai.APIError{Code: http.StatusTooManyRequests, Message: "rate limited"}
				}
				return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: []float32{1, 2, 3}}}}, nil
			}
			if p.InlineData != nil && bytes.Equal(p.InlineData.Data, []byte("fail-embed")) {
				return nil, genai.APIError{Code: http.StatusBadRequest, Message: "bad image"}
			}
			if p.InlineData == nil || p.InlineData.MIMEType != "image/jpeg" {
				t.Errorf("unexpected part: %+v", p)
			}
			return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: []float32{4, 5, 6}}}}, nil
		}}
		extract := func(_ context.Context, _ string, tsMs int64) ([]byte, error) {
			switch tsMs {
			case 150:
				return nil, errors.New("seek error")
			case 500:
				return []byte("fail-embed"), nil
			default:
				return []byte("ok-jpeg"), nil
			}
		}
		var (
			logMu sync.Mutex
			logs  []string
		)
		logf := func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			logMu.Unlock()
		}

		rows, stats, err := runShotEmbeddingTasks(context.Background(), tasks, shotEmbedOptions{
			embedder:     emb,
			extractFrame: extract,
			modelName:    "gemini-embedding-2",
			expectedDims: 3,
			rpm:          60000,
			concurrency:  4,
			retryPolicy:  fastRetryPolicy(),
			logf:         logf,
		})
		if err != nil {
			t.Fatalf("runShotEmbeddingTasks error = %v", err)
		}
		if textAttempts.Load() != 2 {
			t.Errorf("textAttempts = %d, want 2 (retried 429)", textAttempts.Load())
		}
		if stats.text != 1 || stats.visual != 1 || stats.failed != 2 {
			t.Errorf("stats = %+v, want text=1 visual=1 failed=2", stats)
		}
		if len(rows) != 2 || rows[0].Kind != model.ShotEmbeddingKindText || rows[1].Kind != model.ShotEmbeddingKindFrameLast {
			t.Errorf("rows = %+v, want [text, frame_last] in deterministic order", rows)
		}
		if len(logs) != 2 {
			t.Errorf("logs = %v, want 2 failure warnings", logs)
		}
	})

	t.Run("dimension mismatch returns error", func(t *testing.T) {
		tasks := []shotEmbedTask{
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindText, text: "hello"},
		}
		emb := fakeEmbedder{fn: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
			return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: []float32{1, 2}}}}, nil
		}}
		rows, _, err := runShotEmbeddingTasks(context.Background(), tasks, shotEmbedOptions{
			embedder:     emb,
			modelName:    "gemini-embedding-2",
			expectedDims: 768,
			rpm:          60000,
			concurrency:  2,
			retryPolicy:  fastRetryPolicy(),
		})
		if err == nil || !strings.Contains(err.Error(), "returned 2 dimensions, want 768") {
			t.Fatalf("err = %v, want dimension mismatch error", err)
		}
		if rows != nil {
			t.Errorf("rows = %v, want nil on dimension mismatch", rows)
		}
	})

	t.Run("all tasks failing returns non-nil error", func(t *testing.T) {
		tasks := []shotEmbedTask{
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindText, text: "a"},
			{mediaID: "m1", seq: 1, shotIdx: 2, kind: model.ShotEmbeddingKindText, text: "b"},
		}
		emb := fakeEmbedder{fn: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
			return nil, genai.APIError{Code: http.StatusBadRequest, Message: "bad request"}
		}}
		rows, stats, err := runShotEmbeddingTasks(context.Background(), tasks, shotEmbedOptions{
			embedder:     emb,
			modelName:    "gemini-embedding-2",
			expectedDims: 3,
			rpm:          60000,
			concurrency:  2,
			retryPolicy:  fastRetryPolicy(),
		})
		if err == nil || !strings.Contains(err.Error(), "all 2 shot embedding tasks failed") {
			t.Fatalf("err = %v, want all-failed error", err)
		}
		if rows != nil || stats.failed != 2 {
			t.Errorf("rows=%v stats=%+v; want nil rows and failed=2", rows, stats)
		}
	})
}

func TestRunShotEmbeddingTasksConcurrencyAndRateLimit(t *testing.T) {
	t.Run("respects concurrency cap", func(t *testing.T) {
		var tasks []shotEmbedTask
		for i := 1; i <= 9; i++ {
			tasks = append(tasks, shotEmbedTask{mediaID: "m1", seq: 1, shotIdx: i, kind: model.ShotEmbeddingKindText, text: "x"})
		}
		var inFlight, maxInFlight atomic.Int32
		emb := fakeEmbedder{fn: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			inFlight.Add(-1)
			return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: []float32{1}}}}, nil
		}}
		rows, _, err := runShotEmbeddingTasks(context.Background(), tasks, shotEmbedOptions{
			embedder:     emb,
			modelName:    "m",
			expectedDims: 1,
			rpm:          60000,
			concurrency:  3,
			retryPolicy:  fastRetryPolicy(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 9 {
			t.Fatalf("len(rows) = %d, want 9", len(rows))
		}
		if got := maxInFlight.Load(); got > 3 {
			t.Errorf("maxInFlight = %d, exceeded concurrency limit 3", got)
		}
	})

	t.Run("respects rate limiter", func(t *testing.T) {
		// rpm=1200 => 20 req/s (50ms/req), concurrency=1 => burst=1.
		// 4 requests require at least 3 intervals (~150ms).
		var tasks []shotEmbedTask
		for i := 1; i <= 4; i++ {
			tasks = append(tasks, shotEmbedTask{mediaID: "m1", seq: 1, shotIdx: i, kind: model.ShotEmbeddingKindText, text: "x"})
		}
		emb := fakeEmbedder{fn: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
			return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: []float32{1}}}}, nil
		}}
		start := time.Now()
		_, _, err := runShotEmbeddingTasks(context.Background(), tasks, shotEmbedOptions{
			embedder:     emb,
			modelName:    "m",
			expectedDims: 1,
			rpm:          1200,
			concurrency:  1,
			retryPolicy:  fastRetryPolicy(),
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if elapsed < 120*time.Millisecond {
			t.Errorf("elapsed = %v, want >= 120ms for 4 requests at 1200 RPM (burst 1)", elapsed)
		}
	})
}

func TestExtractFrameJPEGWithFFmpeg(t *testing.T) {
	ffmpeg := fixtureFFmpeg(t)
	src := makeFixture(t, ffmpeg, "25", 25, 2)

	first, middle, last := frameTimestampsMs(0, 2000)
	for name, ts := range map[string]int64{"first": first, "middle": middle, "last": last} {
		data, err := extractFrameJPEG(context.Background(), src, ts)
		if err != nil {
			t.Fatalf("extractFrameJPEG(%s, %d ms) error: %v", name, ts, err)
		}
		if len(data) < 2 || data[0] != 0xFF || data[1] != 0xD8 {
			t.Errorf("extractFrameJPEG(%s, %d ms) returned %d bytes without JPEG SOI header", name, ts, len(data))
		}
	}
}
