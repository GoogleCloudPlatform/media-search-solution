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
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/batch"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"golang.org/x/time/rate"
	"google.golang.org/api/googleapi"
	"google.golang.org/genai"
)

const (
	visualEmbedFrames = "frames"
	visualEmbedNone   = "none"

	defaultShotEmbedConcurrency = 8
	defaultShotEmbedRPM         = 100
	defaultShotEmbedCallTimeout = 60 * time.Second
	shotTableCheckTimeout       = 30 * time.Second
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
}

type shotEmbedOptions struct {
	embedder     contentEmbedder
	extractFrame frameExtractor
	modelName    string
	embedCfg     *genai.EmbedContentConfig
	expectedDims int
	rpm          int
	concurrency  int
	callTimeout  time.Duration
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
	case visualEmbedFrames, visualEmbedNone:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid shots.visual_embedding %q: must be %q or %q",
			mode, visualEmbedFrames, visualEmbedNone)
	}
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

func visualFrameKinds(n int) []string {
	switch n {
	case 1:
		return []string{model.ShotEmbeddingKindFrameMiddle}
	case 2:
		return []string{model.ShotEmbeddingKindFrameFirst, model.ShotEmbeddingKindFrameLast}
	default:
		return []string{
			model.ShotEmbeddingKindFrameFirst,
			model.ShotEmbeddingKindFrameMiddle,
			model.ShotEmbeddingKindFrameLast,
		}
	}
}

func planShotEmbeddingTasks(media *model.Media, mode, localPath string) ([]shotEmbedTask, shotEmbedStats) {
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
			if text := model.FormatShotEmbedText(sh); text != "" {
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
			tsList := adaptiveFrameTimestampsMs(sh.StartMs, sh.EndMs, describeFramesAdaptive, 3)
			if len(tsList) == 0 {
				stats.skipped++
				continue
			}
			kinds := visualFrameKinds(len(tsList))
			for i, tsMs := range tsList {
				tasks = append(tasks, shotEmbedTask{
					mediaID:     media.Id,
					seq:         seg.SequenceNumber,
					shotIdx:     sh.Index,
					kind:        kinds[i],
					framePath:   localPath,
					frameTimeMs: tsMs,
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
	default:
		return 4
	}
}

func runShotEmbeddingTasks(ctx context.Context, tasks []shotEmbedTask, opts shotEmbedOptions) ([]*model.ShotEmbedding, shotEmbedStats, error) {
	var stats shotEmbedStats
	if len(tasks) == 0 {
		return nil, stats, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, stats, err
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
	callTimeout := opts.callTimeout
	if callTimeout <= 0 {
		callTimeout = defaultShotEmbedCallTimeout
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
					callCtx, callCancel := context.WithTimeout(rctx, callTimeout)
					resp, callErr := opts.embedder.EmbedContent(callCtx, opts.modelName, contents, opts.embedCfg)
					callCancel()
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
	default:
		return nil, fmt.Errorf("unsupported shot embedding kind %q", task.kind)
	}
}

func isBigQueryNotFound(err error) bool {
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == http.StatusNotFound
}

func shotEmbeddingTableExists(ctx context.Context, bq *bigquery.Client, dataset, table string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tctx, cancel := context.WithTimeout(ctx, shotTableCheckTimeout)
	defer cancel()
	if _, err := bq.Dataset(dataset).Table(table).Metadata(tctx); err != nil {
		if isBigQueryNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func shotEmbeddingSavers(rows []*model.ShotEmbedding) ([]*bigquery.StructSaver, error) {
	schema, err := bigquery.InferSchema(model.ShotEmbedding{})
	if err != nil {
		return nil, err
	}
	savers := make([]*bigquery.StructSaver, len(rows))
	for i, r := range rows {
		savers[i] = &bigquery.StructSaver{
			Struct:   r,
			Schema:   schema,
			InsertID: r.InsertID(),
		}
	}
	return savers, nil
}

// generate_shot_embeddings runs SHOT_EMBEDDING_STEP as its own resumable step
// after EMBEDDING_STEP so a shot-embedding failure never re-inserts segment
// embeddings on Cloud Run task retry.
func generate_shot_embeddings(genaiRunConfig *common.GenaiRunConfig) {
	stepConfig, err := common.NewGenaiStepConfig(common.SHOT_EMBEDDING_STEP, genaiRunConfig, nil)
	if err != nil {
		log.Fatal(err)
	}
	stepConfig.StepLogic = generateShotEmbeddingsLogicFunc(stepConfig)
	stepConfig.RunStep()
}

func generateShotEmbeddingsLogicFunc(config *common.GenaiStepConfig) func() (string, error) {
	return func() (string, error) {
		shotsCfg := config.GenaiRunConfig.CloudConfig.Shots
		if _, err := normalizeVisualEmbedMode(shotsCfg.VisualEmbedding); err != nil {
			return "", err
		}

		bqDataset := config.GenaiRunConfig.CloudConfig.BigQueryDataSource.DatasetName
		bqShotEmbeddingTable := config.GenaiRunConfig.CloudConfig.BigQueryDataSource.ShotEmbeddingTable
		bqClient := config.GenaiRunConfig.BigQueryClient

		exists, err := shotEmbeddingTableExists(config.BasicRunConfig.Ctx, bqClient, bqDataset, bqShotEmbeddingTable)
		if err != nil {
			if config.BasicRunConfig.Ctx != nil && config.BasicRunConfig.Ctx.Err() != nil {
				return "", config.BasicRunConfig.Ctx.Err()
			}
			log.Printf("Warning: could not check BigQuery table %s.%s (%v); skipping shot embeddings",
				bqDataset, bqShotEmbeddingTable, err)
			return "skipped shot embeddings: table check failed", nil
		}
		if !exists {
			log.Printf("Warning: BigQuery table %s.%s not found (run terraform apply before enabling shots.embed); skipping shot embeddings",
				bqDataset, bqShotEmbeddingTable)
			return "skipped shot embeddings: table not found", nil
		}

		media, err := loadPersistedMedia(config)
		if err != nil {
			return "", err
		}

		embeddingCfg := config.GenaiRunConfig.CloudConfig.EmbeddingModels["multi-lingual"]
		shotRows, stats, err := generateShotEmbeddings(config, media, embeddingCfg)
		if err != nil {
			return "", err
		}
		log.Printf("Shot embeddings: text=%d visual=%d skipped=%d failed=%d mode=%s",
			stats.text, stats.visual, stats.skipped, stats.failed, stats.mode)

		if len(shotRows) > 0 {
			savers, err := shotEmbeddingSavers(shotRows)
			if err != nil {
				return "", fmt.Errorf("preparing shot embedding rows: %w", err)
			}
			shotInserter := bqClient.Dataset(bqDataset).Table(bqShotEmbeddingTable).Inserter()
			for i, b := range batch.Bounds(len(savers), insertBatchSize) {
				if err := shotInserter.Put(config.BasicRunConfig.Ctx, savers[b[0]:b[1]]); err != nil {
					return "", fmt.Errorf("inserting batch %d of shot embeddings into BigQuery: %w", i+1, err)
				}
			}
		}

		return fmt.Sprintf("generated and persisted %d shot embeddings", len(shotRows)), nil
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

	var localPath string
	if mode == visualEmbedFrames && hasValidShotSpan(media) {
		localPath, err = inputPath(config.BasicRunConfig)
		if err != nil {
			return nil, shotEmbedStats{}, err
		}
	}

	tasks, stats := planShotEmbeddingTasks(media, mode, localPath)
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
		callTimeout:  defaultShotEmbedCallTimeout,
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
