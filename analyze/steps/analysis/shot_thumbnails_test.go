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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"cloud.google.com/go/storage"
	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/api/option"
	"google.golang.org/genai"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestShotThumbnailRelPath(t *testing.T) {
	tests := []struct {
		name     string
		fileName string
		seq      int
		shotIdx  int
		want     string
	}{
		{
			name:     "bare filename",
			fileName: "clip_01.mp4",
			seq:      1,
			shotIdx:  2,
			want:     "_derived/thumbnails/clip_01.mp4/seg_1_shot_2.jpg",
		},
		{
			name:     "nested object path preserves subdirectory prefix",
			fileName: "folder/sub/clip_01.mp4",
			seq:      3,
			shotIdx:  4,
			want:     "_derived/thumbnails/folder/sub/clip_01.mp4/seg_3_shot_4.jpg",
		},
		{
			name:     "distinct prefixes with same basename do not collide (a)",
			fileName: "a/clip.mp4",
			seq:      1,
			shotIdx:  1,
			want:     "_derived/thumbnails/a/clip.mp4/seg_1_shot_1.jpg",
		},
		{
			name:     "distinct prefixes with same basename do not collide (b)",
			fileName: "b/clip.mp4",
			seq:      1,
			shotIdx:  1,
			want:     "_derived/thumbnails/b/clip.mp4/seg_1_shot_1.jpg",
		},
		{
			name:     "duplicate slashes and dot segments are normalized",
			fileName: "folder//./sub/clip_01.mp4",
			seq:      1,
			shotIdx:  1,
			want:     "_derived/thumbnails/folder/sub/clip_01.mp4/seg_1_shot_1.jpg",
		},
		{
			name:     "leading slash is stripped",
			fileName: "/abs/clip.mp4",
			seq:      2,
			shotIdx:  1,
			want:     "_derived/thumbnails/abs/clip.mp4/seg_2_shot_1.jpg",
		},
		{name: "parent traversal is rejected", fileName: "../evil.mp4", seq: 1, shotIdx: 5, want: ""},
		{name: "nested parent traversal is rejected", fileName: "a/../b/clip.mp4", seq: 1, shotIdx: 5, want: ""},
		{name: "leading slash parent traversal is rejected", fileName: "/../evil.mp4", seq: 1, shotIdx: 5, want: ""},
		{name: "trailing slash is rejected", fileName: "folder/sub/", seq: 1, shotIdx: 1, want: ""},
		{name: "empty filename", fileName: "", seq: 1, shotIdx: 1, want: ""},
		{name: "dot filename", fileName: ".", seq: 1, shotIdx: 1, want: ""},
		{name: "dotdot filename", fileName: "..", seq: 1, shotIdx: 1, want: ""},
		{name: "root slash", fileName: "/", seq: 1, shotIdx: 1, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := shotThumbnailRelPath(tc.fileName, tc.seq, tc.shotIdx)
			if got != tc.want {
				t.Errorf("shotThumbnailRelPath(%q, %d, %d) = %q, want %q",
					tc.fileName, tc.seq, tc.shotIdx, got, tc.want)
			}
			if got != "" {
				if !strings.HasPrefix(got, common.DerivedPrefix) {
					t.Errorf("path %q missing derived prefix %q", got, common.DerivedPrefix)
				}
				cfg := &common.BasicRunConfig{InputFile: "clip_01.mp4"}
				if strings.HasPrefix(got, clipPrefix(cfg)) {
					t.Errorf("path %q overlaps clipPrefix %q", got, clipPrefix(cfg))
				}
			}
		})
	}
}

func TestNewShotThumbnailWriterGating(t *testing.T) {
	cfg := &common.BasicRunConfig{InputBucket: "sample-bucket", InputFile: "clip_01.mp4"}
	if w := newShotThumbnailWriter(cfg, false, visualEmbedFrames); w != nil {
		t.Error("expected nil writer when save=false")
	}
	if w := newShotThumbnailWriter(cfg, true, visualEmbedNone); w != nil {
		t.Error("expected nil writer in none mode")
	}
	if w := newShotThumbnailWriter(cfg, true, visualEmbedFrames); w == nil {
		t.Fatal("expected non-nil writer when save=true in frames mode")
	}
	if err := newShotThumbnailWriter(nil, true, visualEmbedFrames)(context.Background(), 1, 1, []byte("x")); err == nil {
		t.Error("expected error for nil BasicRunConfig")
	}
	badCfg := &common.BasicRunConfig{InputBucket: "sample-bucket", InputFile: ".."}
	if err := newShotThumbnailWriter(badCfg, true, visualEmbedFrames)(context.Background(), 1, 1, []byte("x")); err == nil {
		t.Error("expected error for invalid InputFile basename")
	}
}

func TestRunShotEmbeddingTasksThumbnails(t *testing.T) {
	okEmbedder := fakeEmbedder{fn: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
		return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: []float32{0.1, 0.2}}}}, nil
	}}

	t.Run("writes exact bytes only for frame_middle without extra extractions", func(t *testing.T) {
		mid1 := []byte{0xFF, 0xD8, 0x01, 0x02, 0xFF, 0xD9}
		mid2 := []byte{0xFF, 0xD8, 0x09, 0x0A, 0xFF, 0xD9}
		tasks := []shotEmbedTask{
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindText, text: "shot one"},
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameFirst, framePath: "/mnt/b/v.mp4", frameTimeMs: 100},
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameMiddle, framePath: "/mnt/b/v.mp4", frameTimeMs: 500},
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameLast, framePath: "/mnt/b/v.mp4", frameTimeMs: 900},
			{mediaID: "m1", seq: 2, shotIdx: 3, kind: model.ShotEmbeddingKindFrameFirst, framePath: "/mnt/b/v.mp4", frameTimeMs: 1100},
			{mediaID: "m1", seq: 2, shotIdx: 3, kind: model.ShotEmbeddingKindFrameMiddle, framePath: "/mnt/b/v.mp4", frameTimeMs: 1500},
			{mediaID: "m1", seq: 2, shotIdx: 3, kind: model.ShotEmbeddingKindFrameLast, framePath: "/mnt/b/v.mp4", frameTimeMs: 1900},
		}
		var extractCalls atomic.Int32
		extract := func(_ context.Context, _ string, tsMs int64) ([]byte, error) {
			extractCalls.Add(1)
			switch tsMs {
			case 500:
				return mid1, nil
			case 1500:
				return mid2, nil
			default:
				return []byte(fmt.Sprintf("frame-%d", tsMs)), nil
			}
		}

		var (
			mu    sync.Mutex
			saved = make(map[string][]byte)
		)
		writer := func(_ context.Context, seq, shotIdx int, jpeg []byte) error {
			key := shotThumbnailRelPath("v.mp4", seq, shotIdx)
			mu.Lock()
			saved[key] = append([]byte(nil), jpeg...)
			mu.Unlock()
			return nil
		}

		rows, stats, err := runShotEmbeddingTasks(context.Background(), tasks, shotEmbedOptions{
			embedder:      okEmbedder,
			extractFrame:  extract,
			saveThumbnail: writer,
			modelName:     "test-embed-model",
			expectedDims:  2,
			rpm:           60000,
			concurrency:   4,
			retryPolicy:   fastRetryPolicy(),
		})
		if err != nil {
			t.Fatalf("runShotEmbeddingTasks error = %v", err)
		}
		if len(rows) != len(tasks) {
			t.Fatalf("len(rows) = %d, want %d", len(rows), len(tasks))
		}
		if got := extractCalls.Load(); got != 6 {
			t.Errorf("extractCalls = %d, want 6 (no extra extraction for thumbnails)", got)
		}
		if stats.thumbnailsSaved != 2 || stats.thumbnailErrors != 0 {
			t.Errorf("stats = %+v, want thumbnailsSaved=2 thumbnailErrors=0", stats)
		}
		if len(saved) != 2 {
			t.Fatalf("len(saved) = %d, want 2: keys=%v", len(saved), saved)
		}
		want := map[string][]byte{
			"_derived/thumbnails/v.mp4/seg_1_shot_1.jpg": mid1,
			"_derived/thumbnails/v.mp4/seg_2_shot_3.jpg": mid2,
		}
		for k, wantBytes := range want {
			if gotBytes, ok := saved[k]; !ok || !bytes.Equal(gotBytes, wantBytes) {
				t.Errorf("saved[%q] = %x (ok=%v), want %x", k, gotBytes, ok, wantBytes)
			}
		}
	})

	t.Run("disabled writes zero thumbnails", func(t *testing.T) {
		tasks := []shotEmbedTask{
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameMiddle, framePath: "/mnt/b/v.mp4", frameTimeMs: 500},
		}
		cfg := &common.BasicRunConfig{InputBucket: "sample-bucket", InputFile: "v.mp4"}
		rows, stats, err := runShotEmbeddingTasks(context.Background(), tasks, shotEmbedOptions{
			embedder:      okEmbedder,
			extractFrame:  func(_ context.Context, _ string, _ int64) ([]byte, error) { return []byte("jpeg"), nil },
			saveThumbnail: newShotThumbnailWriter(cfg, false, visualEmbedFrames),
			modelName:     "test-embed-model",
			expectedDims:  2,
			rpm:           60000,
			concurrency:   2,
			retryPolicy:   fastRetryPolicy(),
		})
		if err != nil {
			t.Fatalf("runShotEmbeddingTasks error = %v", err)
		}
		if len(rows) != 1 || stats.thumbnailsSaved != 0 || stats.thumbnailErrors != 0 {
			t.Errorf("got len(rows)=%d stats=%+v, want 1 row and zero thumbnail counts", len(rows), stats)
		}
	})

	t.Run("write error is best-effort and still returns embeddings", func(t *testing.T) {
		tasks := []shotEmbedTask{
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameMiddle, framePath: "/mnt/b/v.mp4", frameTimeMs: 500},
			{mediaID: "m1", seq: 1, shotIdx: 2, kind: model.ShotEmbeddingKindFrameMiddle, framePath: "/mnt/b/v.mp4", frameTimeMs: 1500},
		}
		writer := func(_ context.Context, _, shotIdx int, _ []byte) error {
			if shotIdx == 1 {
				return errors.New("permission denied")
			}
			return nil
		}
		var (
			logMu sync.Mutex
			logs  []string
		)
		rows, stats, err := runShotEmbeddingTasks(context.Background(), tasks, shotEmbedOptions{
			embedder:      okEmbedder,
			extractFrame:  func(_ context.Context, _ string, _ int64) ([]byte, error) { return []byte("jpeg"), nil },
			saveThumbnail: writer,
			modelName:     "test-embed-model",
			expectedDims:  2,
			rpm:           60000,
			concurrency:   2,
			retryPolicy:   fastRetryPolicy(),
			logf: func(format string, args ...any) {
				logMu.Lock()
				logs = append(logs, fmt.Sprintf(format, args...))
				logMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("runShotEmbeddingTasks error = %v, want nil (best-effort)", err)
		}
		if len(rows) != 2 {
			t.Fatalf("len(rows) = %d, want 2 (embedding must still succeed)", len(rows))
		}
		if stats.visual != 2 || stats.failed != 0 || stats.thumbnailsSaved != 1 || stats.thumbnailErrors != 1 {
			t.Errorf("stats = %+v, want visual=2 failed=0 thumbnailsSaved=1 thumbnailErrors=1", stats)
		}
		if len(logs) != 1 || !strings.Contains(logs[0], "thumbnail write failed") {
			t.Errorf("logs = %v, want 1 thumbnail warning", logs)
		}
	})

	t.Run("empty frame_middle skips thumbnail write", func(t *testing.T) {
		tasks := []shotEmbedTask{
			{mediaID: "m1", seq: 1, shotIdx: 1, kind: model.ShotEmbeddingKindFrameMiddle, framePath: "/mnt/b/v.mp4", frameTimeMs: 500},
		}
		var writes atomic.Int32
		rows, stats, err := runShotEmbeddingTasks(context.Background(), tasks, shotEmbedOptions{
			embedder:      okEmbedder,
			extractFrame:  func(_ context.Context, _ string, _ int64) ([]byte, error) { return nil, nil },
			saveThumbnail: func(_ context.Context, _, _ int, _ []byte) error { writes.Add(1); return nil },
			modelName:     "test-embed-model",
			expectedDims:  2,
			rpm:           60000,
			concurrency:   1,
			retryPolicy:   fastRetryPolicy(),
			logf:          func(string, ...any) {},
		})
		if err == nil {
			t.Fatal("runShotEmbeddingTasks error = nil, want all-failed error when sole task returns empty frame")
		}
		if len(rows) != 0 || writes.Load() != 0 || stats.failed != 1 || stats.thumbnailsSaved != 0 || stats.thumbnailErrors != 0 {
			t.Errorf("len(rows)=%d writes=%d stats=%+v", len(rows), writes.Load(), stats)
		}
	})
}

func TestWriteShotThumbnailGCS(t *testing.T) {
	ctx := context.Background()
	wantPayload := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x11, 0x22, 0xFF, 0xD9}

	var (
		mu      sync.Mutex
		uploads = make(map[string][]byte)
		types   = make(map[string]string)
	)
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Path, "/b/sample-bucket/o") {
			return nil, fmt.Errorf("unexpected upload URL: %s", r.URL.String())
		}
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			return nil, fmt.Errorf("parse Content-Type %q: %w", r.Header.Get("Content-Type"), err)
		}
		if !strings.HasPrefix(mediaType, "multipart/") {
			return nil, fmt.Errorf("unexpected media type %q", mediaType)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		metaPart, err := mr.NextPart()
		if err != nil {
			return nil, err
		}
		var meta struct {
			Name        string `json:"name"`
			ContentType string `json:"contentType"`
		}
		if err := json.NewDecoder(metaPart).Decode(&meta); err != nil {
			return nil, err
		}
		dataPart, err := mr.NextPart()
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(dataPart)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		uploads[meta.Name] = body
		types[meta.Name] = meta.ContentType
		mu.Unlock()
		respBody, _ := json.Marshal(map[string]string{"bucket": "sample-bucket", "name": meta.Name, "contentType": meta.ContentType})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(respBody)),
		}, nil
	})
	client, err := storage.NewClient(ctx, option.WithHTTPClient(&http.Client{Transport: rt}), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("storage.NewClient error: %v", err)
	}
	defer client.Close()

	cfg := &common.BasicRunConfig{
		InputBucket: "sample-bucket",
		InputFile:   "dir/sample.mp4",
		Ctx:         ctx,
	}
	cfg.SetStorageClient(client)
	writer := newShotThumbnailWriter(cfg, true, visualEmbedFrames)

	var wg sync.WaitGroup
	for i := 1; i <= 4; i++ {
		wg.Add(1)
		go func(shot int) {
			defer wg.Done()
			if err := writer(ctx, 2, shot, wantPayload); err != nil {
				t.Errorf("writer(2, %d) error: %v", shot, err)
			}
		}(i)
	}
	wg.Wait()

	for i := 1; i <= 4; i++ {
		obj := fmt.Sprintf("_derived/thumbnails/dir/sample.mp4/seg_2_shot_%d.jpg", i)
		if got := uploads[obj]; !bytes.Equal(got, wantPayload) {
			t.Errorf("uploads[%q] = %x, want %x", obj, got, wantPayload)
		}
		if got := types[obj]; got != "image/jpeg" {
			t.Errorf("contentType[%q] = %q, want image/jpeg", obj, got)
		}
	}

	t.Run("propagates storage error", func(t *testing.T) {
		errClient, err := storage.NewClient(ctx, option.WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"message":"forbidden"}}`)),
				}, nil
			}),
		}), option.WithoutAuthentication())
		if err != nil {
			t.Fatal(err)
		}
		defer errClient.Close()
		if err := writeShotThumbnail(ctx, errClient, "sample-bucket", "_derived/thumbnails/sample.mp4/seg_1_shot_1.jpg", wantPayload); err == nil {
			t.Error("expected error on HTTP 403 upload response")
		}
	})

	t.Run("validates arguments", func(t *testing.T) {
		if err := writeShotThumbnail(ctx, nil, "b", "o", wantPayload); err == nil {
			t.Error("expected error for nil client")
		}
		if err := writeShotThumbnail(ctx, client, "", "o", wantPayload); err == nil {
			t.Error("expected error for empty bucket")
		}
		if err := writeShotThumbnail(ctx, client, "b", "", wantPayload); err == nil {
			t.Error("expected error for empty object")
		}
		if err := writeShotThumbnail(ctx, client, "b", "o", nil); err == nil {
			t.Error("expected error for empty data")
		}
	})
}

func TestFormatShotEmbedStats(t *testing.T) {
	base := shotEmbedStats{text: 4, visual: 12, skipped: 1, failed: 0, mode: "frames"}
	wantOff := "Shot embeddings: text=4 visual=12 skipped=1 failed=0 mode=frames"
	if got := formatShotEmbedStats(base, false); got != wantOff {
		t.Errorf("formatShotEmbedStats(off) = %q, want %q", got, wantOff)
	}
	withThumbs := base
	withThumbs.thumbnailsSaved = 3
	withThumbs.thumbnailErrors = 1
	wantOn := wantOff + " thumbnails_saved=3 thumbnail_errors=1"
	if got := formatShotEmbedStats(withThumbs, true); got != wantOn {
		t.Errorf("formatShotEmbedStats(on) = %q, want %q", got, wantOn)
	}
	if got := formatShotEmbedStats(withThumbs, false); got != wantOn {
		t.Errorf("formatShotEmbedStats(off with counts) = %q, want %q", got, wantOn)
	}
}
