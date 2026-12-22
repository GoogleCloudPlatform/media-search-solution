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
	"log"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"golang.org/x/time/rate"
	"google.golang.org/genai"
)

const (
	visualEmbedFrames = "frames"
	visualEmbedVideo  = "video"
	visualEmbedNone   = "none"

	defaultMaxVideoEmbedSeconds = 120
	defaultShotEmbedConcurrency = 8
	defaultShotEmbedRPM         = 100
)

// defaultShotEmbedRetryPolicy bounds retries for transient 408/429/5xx,
// timeout, network, and empty-response errors from EmbedContent.
var defaultShotEmbedRetryPolicy = cloud.RetryPolicy{
	Initial:     2 * time.Second,
	Max:         time.Minute,
	Budget:      3 * time.Minute,
	MaxAttempts: 6,
}

type contentEmbedder interface {
	EmbedContent(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error)
}

type shotEmbedStats struct {
	text    int
	visual  int
	clamped int
	skipped int
	failed  int
	mode    string
}

type shotEmbedTask struct {
	mediaID     string
	seq         int
	shotIdx     int
	kind        string
	text        string
	framePath   string
	frameTimeMs int64
	videoURI    string
	startMs     int64
	endMs       int64
}

type shotEmbedOptions struct {
	embedder     contentEmbedder
	extractFrame frameExtractor
	modelName    string
	embedCfg     *genai.EmbedContentConfig
	expectedDims int
	rpm          int
	concurrency  int
	retryPolicy  cloud.RetryPolicy
	logf         func(string, ...any)
}

// shotEmbedEnabled reports whether shot embedding generation is enabled.
func shotEmbedEnabled(c *cloud.Config) bool {
	return shotListEnabled(c) && c.Shots.Embed && c.BigQueryDataSource.ShotEmbeddingTable != ""
}

func normalizeVisualEmbedMode(mode string) (string, error) {
	if mode == "" {
		return visualEmbedFrames, nil
	}
	switch mode {
	case visualEmbedFrames, visualEmbedVideo, visualEmbedNone:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid shots.visual_embedding %q: must be %q, %q, or %q",
			mode, visualEmbedFrames, visualEmbedVideo, visualEmbedNone)
	}
}

func formatShotEmbedText(sh *model.Shot) string {
	return model.FormatShotEmbedText(sh)
}

// clampVideoShotEndMs caps a shot's end timestamp so its duration does not
// exceed maxSeconds (defaulting to defaultMaxVideoEmbedSeconds when <= 0).
func clampVideoShotEndMs(startMs, endMs int64, maxSeconds int) (int64, bool) {
	if maxSeconds <= 0 {
		maxSeconds = defaultMaxVideoEmbedSeconds
	}
	maxMs := int64(maxSeconds) * 1000
	if endMs-startMs > maxMs {
		return startMs + maxMs, true
	}
	return endMs, false
}

func hasValidShotSpan(media *model.Media) bool {
	if media == nil {
		return false
	}
	for _, seg := range media.Segments {
		if seg == nil {
			continue
		}
		for _, sh := range seg.Shots {
			if sh != nil && sh.EndMs > sh.StartMs {
				return true
			}
		}
	}
	return false
}

func planShotEmbeddingTasks(
	media *model.Media,
	mode, localPath, videoURI string,
	maxVideoSeconds int,
	logf func(string, ...any),
) ([]shotEmbedTask, shotEmbedStats) {
	if logf == nil {
		logf = log.Printf
	}
	if maxVideoSeconds <= 0 {
		maxVideoSeconds = defaultMaxVideoEmbedSeconds
	}
	stats := shotEmbedStats{mode: mode}
	if media == nil {
		return nil, stats
	}
	var tasks []shotEmbedTask
	for _, seg := range media.Segments {
		if seg == nil {
			continue
		}
		for _, sh := range seg.Shots {
			if sh == nil {
				continue
			}
			if text := formatShotEmbedText(sh); text != "" {
				tasks = append(tasks, shotEmbedTask{
					mediaID: media.Id,
					seq:     seg.SequenceNumber,
					shotIdx: sh.Index,
					kind:    model.ShotEmbeddingKindText,
					text:    text,
				})
			} else {
				stats.skipped++
			}

			if mode == visualEmbedNone {
				continue
			}
			if sh.EndMs <= sh.StartMs {
				stats.skipped++
				continue
			}
			switch mode {
			case visualEmbedFrames:
				first, middle, last := frameTimestampsMs(sh.StartMs, sh.EndMs)
				samples := []struct {
					kind string
					tsMs int64
				}{
					{model.ShotEmbeddingKindFrameFirst, first},
					{model.ShotEmbeddingKindFrameMiddle, middle},
					{model.ShotEmbeddingKindFrameLast, last},
				}
				for _, s := range samples {
					tasks = append(tasks, shotEmbedTask{
						mediaID:     media.Id,
						seq:         seg.SequenceNumber,
						shotIdx:     sh.Index,
						kind:        s.kind,
						framePath:   localPath,
						frameTimeMs: s.tsMs,
					})
				}
			case visualEmbedVideo:
				endMs, clamped := clampVideoShotEndMs(sh.StartMs, sh.EndMs, maxVideoSeconds)
				if clamped {
					stats.clamped++
					logf("Warning: segment %d shot %d duration %.2fs exceeds max_video_embed_seconds (%ds); clamping video embedding to first %ds",
						seg.SequenceNumber, sh.Index, float64(sh.EndMs-sh.StartMs)/1000, maxVideoSeconds, maxVideoSeconds)
				}
				tasks = append(tasks, shotEmbedTask{
					mediaID:  media.Id,
					seq:      seg.SequenceNumber,
					shotIdx:  sh.Index,
					kind:     model.ShotEmbeddingKindVideo,
					videoURI: videoURI,
					startMs:  sh.StartMs,
					endMs:    endMs,
				})
			}
		}
	}
	return tasks, stats
}

func shotEmbedLimiter(rpm, concurrency int) *rate.Limiter {
	if rpm <= 0 {
		rpm = defaultShotEmbedRPM
	}
	if concurrency <= 0 {
		concurrency = defaultShotEmbedConcurrency
	}
	burst := min(concurrency, max(1, rpm/10))
	return rate.NewLimiter(rate.Limit(float64(rpm)/60.0), burst)
}

func shotKindOrder(kind string) int {
	switch kind {
	case model.ShotEmbeddingKindText:
		return 0
	case model.ShotEmbeddingKindFrameFirst:
		return 1
	case model.ShotEmbeddingKindFrameMiddle:
		return 2
	case model.ShotEmbeddingKindFrameLast:
		return 3
	case model.ShotEmbeddingKindVideo:
		return 4
	default:
		return 5
	}
}

func runShotEmbeddingTasks(ctx context.Context, tasks []shotEmbedTask, opts shotEmbedOptions) ([]*model.ShotEmbedding, shotEmbedStats, error) {
	var stats shotEmbedStats
	if len(tasks) == 0 {
		return nil, stats, nil
	}
	if opts.logf == nil {
		opts.logf = log.Printf
	}
	if opts.extractFrame == nil {
		opts.extractFrame = extractFrameJPEG
	}
	concurrency := opts.concurrency
	if concurrency <= 0 {
		concurrency = defaultShotEmbedConcurrency
	}
	policy := opts.retryPolicy
	if policy.Initial <= 0 && policy.Max <= 0 && policy.Budget <= 0 && policy.MaxAttempts <= 0 {
		policy = defaultShotEmbedRetryPolicy
	}
	limiter := shotEmbedLimiter(opts.rpm, concurrency)

	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan shotEmbedTask, len(tasks))
	for _, t := range tasks {
		jobs <- t
	}
	close(jobs)

	var (
		mu       sync.Mutex
		rows     = make([]*model.ShotEmbedding, 0, len(tasks))
		fatalErr error
		lastErr  error
		textCnt  atomic.Int64
		visCnt   atomic.Int64
		failCnt  atomic.Int64
		wg       sync.WaitGroup
	)
	setFatal := func(err error) {
		mu.Lock()
		if fatalErr == nil {
			fatalErr = err
			cancel()
		}
		mu.Unlock()
	}
	recordFail := func(err error) {
		mu.Lock()
		lastErr = err
		mu.Unlock()
		failCnt.Add(1)
	}

	workers := min(concurrency, len(tasks))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range jobs {
				if workCtx.Err() != nil {
					return
				}
				contents, err := buildShotEmbedContents(workCtx, task, opts.extractFrame)
				if err != nil {
					if workCtx.Err() != nil {
						return
					}
					opts.logf("Warning: segment %d shot %d (%s): %v; skipping", task.seq, task.shotIdx, task.kind, err)
					recordFail(err)
					continue
				}

				var values []float32
				err = policy.Do(workCtx, func(rctx context.Context) error {
					if werr := limiter.Wait(rctx); werr != nil {
						return werr
					}
					resp, callErr := opts.embedder.EmbedContent(rctx, opts.modelName, contents, opts.embedCfg)
					if callErr != nil {
						return callErr
					}
					if resp == nil || len(resp.Embeddings) == 0 || resp.Embeddings[0] == nil || len(resp.Embeddings[0].Values) == 0 {
						return cloud.ErrEmptyResponse
					}
					values = resp.Embeddings[0].Values
					return nil
				})
				if err != nil {
					if workCtx.Err() != nil || errors.Is(err, context.Canceled) {
						return
					}
					opts.logf("Warning: segment %d shot %d (%s) embedding failed: %v; skipping", task.seq, task.shotIdx, task.kind, err)
					recordFail(err)
					continue
				}

				if opts.expectedDims > 0 && len(values) != opts.expectedDims {
					setFatal(fmt.Errorf("segment %d shot %d (%s): embedding model %s returned %d dimensions, want %d",
						task.seq, task.shotIdx, task.kind, opts.modelName, len(values), opts.expectedDims))
					return
				}

				vec := make([]float64, len(values))
				for i, v := range values {
					vec[i] = float64(v)
				}
				row := &model.ShotEmbedding{
					MediaId:        task.mediaID,
					SequenceNumber: task.seq,
					ShotIndex:      task.shotIdx,
					Kind:           task.kind,
					ModelName:      opts.modelName,
					Embeddings:     vec,
				}
				mu.Lock()
				rows = append(rows, row)
				mu.Unlock()
				if task.kind == model.ShotEmbeddingKindText {
					textCnt.Add(1)
				} else {
					visCnt.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	stats.text = int(textCnt.Load())
	stats.visual = int(visCnt.Load())
	stats.failed = int(failCnt.Load())

	if fatalErr != nil {
		return nil, stats, fatalErr
	}
	if err := ctx.Err(); err != nil {
		return nil, stats, err
	}
	if len(tasks) > 0 && len(rows) == 0 {
		return nil, stats, fmt.Errorf("all %d shot embedding tasks failed (last error: %v)", len(tasks), lastErr)
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].MediaId != rows[j].MediaId {
			return rows[i].MediaId < rows[j].MediaId
		}
		if rows[i].SequenceNumber != rows[j].SequenceNumber {
			return rows[i].SequenceNumber < rows[j].SequenceNumber
		}
		if rows[i].ShotIndex != rows[j].ShotIndex {
			return rows[i].ShotIndex < rows[j].ShotIndex
		}
		return shotKindOrder(rows[i].Kind) < shotKindOrder(rows[j].Kind)
	})
	return rows, stats, nil
}

func buildShotEmbedContents(ctx context.Context, task shotEmbedTask, extract frameExtractor) ([]*genai.Content, error) {
	switch task.kind {
	case model.ShotEmbeddingKindText:
		return []*genai.Content{genai.NewContentFromText(task.text, genai.RoleUser)}, nil
	case model.ShotEmbeddingKindFrameFirst, model.ShotEmbeddingKindFrameMiddle, model.ShotEmbeddingKindFrameLast:
		jpeg, err := extract(ctx, task.framePath, task.frameTimeMs)
		if err != nil {
			return nil, err
		}
		if len(jpeg) == 0 {
			return nil, fmt.Errorf("empty JPEG frame at %d ms", task.frameTimeMs)
		}
		return []*genai.Content{{
			Role:  genai.RoleUser,
			Parts: []*genai.Part{genai.NewPartFromBytes(jpeg, "image/jpeg")},
		}}, nil
	case model.ShotEmbeddingKindVideo:
		// Leave FPS unset on VideoMetadata: setting an explicit FPS causes
		// sub-second shots to sample every frame.
		return []*genai.Content{{
			Role: genai.RoleUser,
			Parts: []*genai.Part{{
				FileData: &genai.FileData{
					FileURI:  task.videoURI,
					MIMEType: common.GENAI_INPUT_FILE_TYPE,
				},
				VideoMetadata: &genai.VideoMetadata{
					StartOffset: time.Duration(task.startMs) * time.Millisecond,
					EndOffset:   time.Duration(task.endMs) * time.Millisecond,
				},
			}},
		}}, nil
	default:
		return nil, fmt.Errorf("unsupported shot embedding kind %q", task.kind)
	}
}

func generateShotEmbeddings(
	config *common.GenaiStepConfig,
	media *model.Media,
	embeddingCfg cloud.VertexAiEmbeddingModel,
) ([]*model.ShotEmbedding, shotEmbedStats, error) {
	shotsCfg := config.GenaiRunConfig.CloudConfig.Shots
	mode, err := normalizeVisualEmbedMode(shotsCfg.VisualEmbedding)
	if err != nil {
		return nil, shotEmbedStats{}, err
	}

	var localPath, videoURI string
	if hasValidShotSpan(media) {
		switch mode {
		case visualEmbedFrames:
			localPath, err = inputPath(config.BasicRunConfig)
			if err != nil {
				return nil, shotEmbedStats{}, err
			}
		case visualEmbedVideo:
			// clips.go does not persist clip keyframe origins across steps, so
			// reference the analyzed proxy GCS URI with exact shot offsets
			// rather than guessing a segment-clip offset.
			videoURI = config.GenaiRunConfig.GetInputFileGCSURI()
		}
	}

	tasks, stats := planShotEmbeddingTasks(media, mode, localPath, videoURI, shotsCfg.MaxVideoEmbedSeconds, log.Printf)
	if len(tasks) == 0 {
		return nil, stats, nil
	}

	rows, runStats, err := runShotEmbeddingTasks(config.BasicRunConfig.Ctx, tasks, shotEmbedOptions{
		embedder:     config.GenaiRunConfig.GenAIEmbedding,
		extractFrame: extractFrameJPEG,
		modelName:    embeddingCfg.Model,
		embedCfg:     embeddingCfg.EmbedContentConfig(),
		expectedDims: int(embeddingCfg.OutputDimensionality),
		rpm:          embeddingCfg.MaxRequestsPerMinute,
		concurrency:  shotsCfg.EmbedConcurrency,
		retryPolicy:  defaultShotEmbedRetryPolicy,
		logf:         log.Printf,
	})
	stats.text = runStats.text
	stats.visual = runStats.visual
	stats.failed = runStats.failed
	if err != nil {
		return nil, stats, err
	}
	return rows, stats, nil
}
