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
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/api/option"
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
		{"none", visualEmbedNone, false},
		{"video", "", true},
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
	stepCfg.GenaiRunConfig.CloudConfig.Shots.VisualEmbedding = "video"
	if _, _, err := generateShotEmbeddings(stepCfg, &model.Media{}, cloud.VertexAiEmbeddingModel{}); err == nil {
		t.Error("generateShotEmbeddings with unsupported mode = nil, want error")
	}
}

func TestPlanShotEmbeddingTasksModesAndShortShots(t *testing.T) {
	media := &model.Media{
		Id: "m1",
		Segments: []*model.Segment{{
			SequenceNumber: 1,
			Shots: []*model.Shot{
				{Index: 1, StartMs: 0, EndMs: 12_000, Description: "Long continuous take."}, // >= 350ms -> 3 frames
				{Index: 2, StartMs: 5000, EndMs: 5000, Description: "   "},                 // empty text & zero-length span
				{Index: 3, StartMs: 5000, EndMs: 5200, Description: "Flash cut."},          // < 350ms -> 1 midpoint frame
			},
		}},
	}

	t.Run("frames mode uses midpoint for <350ms shots and tri-frame for longer shots", func(t *testing.T) {
		tasks, stats := planShotEmbeddingTasks(media, visualEmbedFrames, "/mnt/b/v.mp4")
		// Shot 1: 1 text + 3 frames; Shot 2: 0 (2 skipped); Shot 3: 1 text + 1 midpoint frame.
		if len(tasks) != 6 {
			t.Fatalf("len(tasks) = %d, want 6", len(tasks))
		}
		if stats.skipped != 2 || stats.mode != visualEmbedFrames {
			t.Errorf("stats = %+v, want skipped=2 mode=frames", stats)
		}
		if tasks[5].shotIdx != 3 || tasks[5].kind != model.ShotEmbeddingKindFrameMiddle || tasks[5].frameTimeMs != 5100 {
			t.Errorf("short shot visual task = %+v, want shot 3 frame_middle at 5100 ms", tasks[5])
		}
	})

	t.Run("none mode", func(t *testing.T) {
		tasks, stats := planShotEmbeddingTasks(media, visualEmbedNone, "")
		if len(tasks) != 2 {
			t.Fatalf("len(tasks) = %d, want 2 text-only tasks", len(tasks))
		}
		if stats.skipped != 1 {
			t.Errorf("stats.skipped = %d, want 1 (empty description only)", stats.skipped)
		}
	})
}

func TestShotEmbeddingTableExistsAndSavers(t *testing.T) {
	var statusCode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(statusCode.Load())
		w.Header().Set("Content-Type", "application/json")
		if code == http.StatusOK {
			_, _ = w.Write([]byte(`{"tableReference":{"projectId":"p","datasetId":"media_ds","tableId":"shot_embeddings"}}`))
			return
		}
		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"status %d"}}`, code, code)
	}))
	defer srv.Close()

	ctx := context.Background()
	client, err := bigquery.NewClient(ctx, "p",
		option.WithEndpoint(srv.URL),
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	statusCode.Store(http.StatusOK)
	if ok, err := shotEmbeddingTableExists(ctx, client, "media_ds", "shot_embeddings"); err != nil || !ok {
		t.Errorf("200 -> (%v, %v), want (true, nil)", ok, err)
	}
	statusCode.Store(http.StatusNotFound)
	if ok, err := shotEmbeddingTableExists(ctx, client, "media_ds", "shot_embeddings"); err != nil || ok {
		t.Errorf("404 -> (%v, %v), want (false, nil)", ok, err)
	}
	statusCode.Store(http.StatusInternalServerError)
	errCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if ok, err := shotEmbeddingTableExists(errCtx, client, "media_ds", "shot_embeddings"); err == nil || ok {
		t.Errorf("500 -> (%v, %v), want (false, non-nil err)", ok, err)
	}

	// Verify generateShotEmbeddingsLogicFunc skips with nil error on 404 (missing) and non-404 errors (e.g. 403).
	cfg := cloud.NewConfig()
	cfg.BigQueryDataSource.DatasetName = "media_ds"
	cfg.BigQueryDataSource.ShotEmbeddingTable = "shot_embeddings"
	stepCfg := &common.GenaiStepConfig{
		BasicStepConfig: common.BasicStepConfig{BasicRunConfig: &common.BasicRunConfig{Ctx: ctx}},
		GenaiRunConfig:  &common.GenaiRunConfig{CloudConfig: cfg, BigQueryClient: client},
	}
	for _, code := range []int32{http.StatusNotFound, http.StatusForbidden} {
		statusCode.Store(code)
		if out, err := generateShotEmbeddingsLogicFunc(stepCfg)(); err != nil || !strings.Contains(out, "skipped") {
			t.Errorf("status %d logic -> (%q, %v), want skipped without error", code, out, err)
		}
	}

	savers, err := shotEmbeddingSavers([]*model.ShotEmbedding{
		{MediaId: "m1", SequenceNumber: 1, ShotIndex: 2, Kind: model.ShotEmbeddingKindText, ModelName: "gemini-embedding-2", Embeddings: []float64{0.1, 0.2}},
	})
	if err != nil {
		t.Fatalf("shotEmbeddingSavers error = %v", err)
	}
	if len(savers) != 1 || savers[0].InsertID != "m1/1/2/text/gemini-embedding-2" {
		t.Errorf("savers = %+v, want deterministic InsertID", savers)
	}
	if _, id, err := savers[0].Save(); err != nil || id != "m1/1/2/text/gemini-embedding-2" {
		t.Errorf("StructSaver.Save() = (id=%q, err=%v)", id, err)
	}
}

func TestRunShotEmbeddingTasksRetryPartialFailureAndDims(t *testing.T) {
	t.Run("retries transient 429 and empty response, skips empty JPEG and partial failures", func(t *testing.T) {
		tasks := []shotEmbedTask{
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindText, text: "retry me"},
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameFirst, framePath: "/mnt/b/v.mp4", frameTimeMs: 150},
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameMiddle, framePath: "/mnt/b/v.mp4", frameTimeMs: 500},
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameLast, framePath: "/mnt/b/v.mp4", frameTimeMs: 850},
			{mediaID: "m1", seq: 1, shotIdx: 2, kind: model.ShotEmbeddingKindFrameMiddle, framePath: "/mnt/b/v.mp4", frameTimeMs: 1200},
		}
		var textAttempts atomic.Int32
		emb := fakeEmbedder{fn: func(_ context.Context, _ string, contents []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
			p := contents[0].Parts[0]
			if p.Text == "retry me" {
				switch textAttempts.Add(1) {
				case 1:
					return nil, genai.APIError{Code: http.StatusTooManyRequests, Message: "rate limited"}
				case 2:
					return &genai.EmbedContentResponse{}, nil // ErrEmptyResponse -> retried
				default:
					return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: []float32{1, 2, 3}}}}, nil
				}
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
			case 1200:
				return nil, nil // empty JPEG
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
		if textAttempts.Load() != 3 {
			t.Errorf("textAttempts = %d, want 3 (429 + empty response + ok)", textAttempts.Load())
		}
		if stats.text != 1 || stats.visual != 1 || stats.failed != 3 {
			t.Errorf("stats = %+v, want text=1 visual=1 failed=3", stats)
		}
		if len(rows) != 2 || rows[0].Kind != model.ShotEmbeddingKindText || rows[1].Kind != model.ShotEmbeddingKindFrameLast {
			t.Errorf("rows = %+v, want [text, frame_last] in deterministic order", rows)
		}
		if len(logs) != 3 {
			t.Errorf("logs = %v, want 3 failure warnings", logs)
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

	t.Run("context cancellation stops immediately and returns ctx.Err", func(t *testing.T) {
		tasks := []shotEmbedTask{
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindText, text: "a"},
			{mediaID: "m1", seq: 1, shotIdx: 2, kind: model.ShotEmbeddingKindText, text: "b"},
			{mediaID: "m1", seq: 1, shotIdx: 3, kind: model.ShotEmbeddingKindText, text: "c"},
		}

		// Pre-cancelled context does not invoke embedder.
		cancelledCtx, cancelNow := context.WithCancel(context.Background())
		cancelNow()
		var called atomic.Int32
		rows, _, err := runShotEmbeddingTasks(cancelledCtx, tasks, shotEmbedOptions{
			embedder: fakeEmbedder{fn: func(context.Context, string, []*genai.Content, *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				called.Add(1)
				return nil, nil
			}},
			modelName:   "m",
			rpm:         60000,
			concurrency: 1,
			retryPolicy: fastRetryPolicy(),
		})
		if !errors.Is(err, context.Canceled) || rows != nil || called.Load() != 0 {
			t.Errorf("pre-cancelled: rows=%v err=%v called=%d, want nil, Canceled, 0", rows, err, called.Load())
		}

		// Mid-batch cancellation during EmbedContent returns context.Canceled without partial rows.
		ctx, cancel := context.WithCancel(context.Background())
		var midCalls atomic.Int32
		rows, _, err = runShotEmbeddingTasks(ctx, tasks, shotEmbedOptions{
			embedder: fakeEmbedder{fn: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				midCalls.Add(1)
				cancel()
				return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: []float32{1}}}}, nil
			}},
			modelName:   "m",
			rpm:         60000,
			concurrency: 1,
			retryPolicy: fastRetryPolicy(),
		})
		if !errors.Is(err, context.Canceled) || rows != nil || midCalls.Load() != 1 {
			t.Errorf("mid-batch cancel: rows=%v err=%v calls=%d, want nil, Canceled, 1", rows, err, midCalls.Load())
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
