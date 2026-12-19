// Copyright 2025 Google, LLC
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
//
// Author: rrmcguinness (Ryan McGuinness)
//         kingman (Charlie Wang)

package main

import (
	"errors"
	"fmt"
	"log"
	"strings"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/batch"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/api/iterator"
	"google.golang.org/genai"
)

func generate_embeddings(genaiRunConfig *common.GenaiRunConfig) {
	stepConfig, err := common.NewGenaiStepConfig(common.EMBEDDING_STEP, genaiRunConfig, nil)
	if err != nil {
		log.Fatal(err)
	}

	stepConfig.StepLogic = generateEmbeddingsLogicFunc(stepConfig)
	stepConfig.RunStep()
}

func loadPersistedMedia(config *common.GenaiStepConfig) (*model.Media, error) {
	mediaID := getMediaId(config)
	if mediaID == "" {
		return nil, errors.New("could not retrieve mediaId from persist step")
	}
	bqDataset := config.GenaiRunConfig.CloudConfig.BigQueryDataSource.DatasetName
	bqMediaTable := config.GenaiRunConfig.CloudConfig.BigQueryDataSource.MediaTable
	bqClient := config.GenaiRunConfig.BigQueryClient

	fqMediaTableName := strings.Replace(bqClient.Dataset(bqDataset).Table(bqMediaTable).FullyQualifiedName(), ":", ".", -1)

	q := bqClient.Query(fmt.Sprintf("SELECT * FROM `%s` WHERE id = @id", fqMediaTableName))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "id", Value: mediaID},
	}

	it, err := q.Read(config.BasicRunConfig.Ctx)
	if err != nil {
		return nil, fmt.Errorf("error reading from BigQuery: %w", err)
	}

	// Shadow newly added NULLABLE columns so rows persisted before those
	// columns existed (where BigQuery stores NULL) still scan on retry.
	media, err := scanMediaRow(it)
	if errors.Is(err, iterator.Done) {
		return nil, fmt.Errorf("media with ID %s not found in BigQuery", mediaID)
	}
	if err != nil {
		return nil, fmt.Errorf("error iterating BigQuery results: %w", err)
	}
	return media, nil
}

func generateEmbeddingsLogicFunc(config *common.GenaiStepConfig) func() (string, error) {
	return func() (string, error) {
		bqDataset := config.GenaiRunConfig.CloudConfig.BigQueryDataSource.DatasetName
		bqEmbeddingTable := config.GenaiRunConfig.CloudConfig.BigQueryDataSource.EmbeddingTable
		bqClient := config.GenaiRunConfig.BigQueryClient

		// 1. Query BigQuery for the persisted Media object
		media, err := loadPersistedMedia(config)
		if err != nil {
			return "", err
		}

		// 2. Generate embeddings for each segment
		numberOfSegments := len(media.Segments)
		toInsert := make([]*model.SegmentEmbedding, 0, numberOfSegments)
		embeddingModel := config.GenaiRunConfig.GenAIEmbedding
		embeddingCfg := config.GenaiRunConfig.CloudConfig.EmbeddingModels["multi-lingual"]
		modelName := embeddingCfg.Model
		for _, segment := range media.Segments {
			segmentEmbedding := model.NewSegmentEmbedding(media.Id, segment.SequenceNumber, modelName)
			contents := []*genai.Content{
				genai.NewContentFromText(segment.Script, genai.RoleUser),
			}

			resp, err := embeddingModel.EmbedContent(config.BasicRunConfig.Ctx, modelName, contents, embeddingCfg.EmbedContentConfig())
			if err != nil {
				return "", fmt.Errorf("failed to generate embedding for segment %d: %w", segment.SequenceNumber, err)
			}

			for _, f := range resp.Embeddings {
				for _, g := range f.Values {
					segmentEmbedding.Embeddings = append(segmentEmbedding.Embeddings, float64(g))
				}
			}
			toInsert = append(toInsert, segmentEmbedding)
		}

		// 3. Insert embeddings into BigQuery in batches of at most insertBatchSize rows.
		inserter := bqClient.Dataset(bqDataset).Table(bqEmbeddingTable).Inserter()
		for i, b := range batch.Bounds(len(toInsert), insertBatchSize) {
			if err := inserter.Put(config.BasicRunConfig.Ctx, toInsert[b[0]:b[1]]); err != nil {
				return "", fmt.Errorf("inserting batch %d of embeddings into BigQuery: %w", i+1, err)
			}
		}

		return fmt.Sprintf("generated and persisted embeddings for %d segments", len(toInsert)), nil
	}
}

// insertBatchSize is the maximum number of rows per BigQuery streaming insert.
const insertBatchSize = 100

func getMediaId(config *common.GenaiStepConfig) string {
	inputParameter := []string{
		common.PERSIST_STEP,
	}
	inputValues := config.BasicRunConfig.GetStepsOutput(inputParameter)
	return inputValues[common.PERSIST_STEP]
}

type shotRow struct {
	model.Shot
	Transcript              bigquery.NullString `bigquery:"transcript"`
	TranscriptContinuesPrev bigquery.NullBool   `bigquery:"transcript_continues_prev"`
	TranscriptContinuesNext bigquery.NullBool   `bigquery:"transcript_continues_next"`
}

type segmentRow struct {
	model.Segment
	Shots []*shotRow `bigquery:"shots"`
}

type mediaRow struct {
	model.Media
	ShotGrammarVocab bigquery.NullString `bigquery:"shot_grammar_vocab"`
	Segments         []*segmentRow       `bigquery:"segments"`
}

// scanMediaRow reads one Media row while tolerating NULL values in additive
// nullable columns. Kept in sync with pkg/services/media.go without pulling
// pkg/services' Bazel data dependencies into the analysis binary.
func scanMediaRow(it *bigquery.RowIterator) (*model.Media, error) {
	var row mediaRow
	if err := it.Next(&row); err != nil {
		return nil, err
	}
	if row.ShotGrammarVocab.Valid {
		row.Media.ShotGrammarVocab = row.ShotGrammarVocab.StringVal
	}
	if row.Segments != nil {
		segs := make([]*model.Segment, len(row.Segments))
		for i, sr := range row.Segments {
			if sr == nil {
				continue
			}
			seg := sr.Segment
			if sr.Shots != nil {
				shots := make([]*model.Shot, len(sr.Shots))
				for j, shr := range sr.Shots {
					if shr == nil {
						continue
					}
					sh := shr.Shot
					if shr.Transcript.Valid {
						sh.Transcript = shr.Transcript.StringVal
					}
					if shr.TranscriptContinuesPrev.Valid {
						sh.TranscriptContinuesPrev = shr.TranscriptContinuesPrev.Bool
					}
					if shr.TranscriptContinuesNext.Valid {
						sh.TranscriptContinuesNext = shr.TranscriptContinuesNext.Bool
					}
					shots[j] = &sh
				}
				seg.Shots = shots
			}
			segs[i] = &seg
		}
		row.Media.Segments = segs
	}
	return &row.Media, nil
}
