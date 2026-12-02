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
//
// Author: kingman (Charlie Wang)

// The reembed command backfills segment embeddings for an embedding-model
// upgrade.
//
// Search only compares vectors produced by the configured embedding model
// (VECTOR_SEARCH is pre-filtered by model_name). After switching models, e.g.
// text-embedding-005 -> gemini-embedding-2, existing media return no search
// results until their segments are embedded with the new model. This command
// reads every segment script from the media table and writes embeddings for
// the target model for segments that do not have one yet.
//
// Rows are inserted in batches as the run progresses, so an interrupted run
// keeps its completed batches and a re-run resumes with the remaining
// (media_id, sequence_number, model_name) rows. Existing rows for other
// models are left untouched.
//
//	go run ./tools/reembed -project=my-project -dry-run
//	go run ./tools/reembed -project=my-project
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"golang.org/x/time/rate"
	"google.golang.org/api/iterator"
	"google.golang.org/genai"
)

// missingSegmentsQuery selects segments that have no embedding for
// @model_name with @dims dimensions (@dims = 0 matches any dimensionality).
// Table names are server-side configuration (flags) and are backtick-quoted;
// values are bound as query parameters.
const missingSegmentsQuery = "SELECT m.id AS media_id, s.sequence AS sequence_number, s.script AS script " +
	"FROM `%s` AS m, UNNEST(m.segments) AS s " +
	"WHERE NOT EXISTS (SELECT 1 FROM `%s` AS e WHERE e.media_id = m.id AND e.sequence_number = s.sequence " +
	"AND e.model_name = @model_name AND (@dims = 0 OR ARRAY_LENGTH(e.embeddings) = @dims)) " +
	"ORDER BY media_id, sequence_number"

// insertBatchSize is the maximum number of rows per BigQuery streaming insert.
const insertBatchSize = 100

type options struct {
	project, location                   string
	dataset, mediaTable, embeddingTable string
	model                               string
	dims                                int
	rpm, limit                          int
	dryRun                              bool
}

type missingSegment struct {
	MediaID        string `bigquery:"media_id"`
	SequenceNumber int    `bigquery:"sequence_number"`
	Script         string `bigquery:"script"`
}

func main() {
	var o options
	flag.StringVar(&o.project, "project", "", "Google Cloud project ID (required)")
	flag.StringVar(&o.location, "location", "global", "Vertex AI location for the embedding model")
	flag.StringVar(&o.dataset, "dataset", "media_ds", "BigQuery dataset")
	flag.StringVar(&o.mediaTable, "media-table", "media", "BigQuery media table")
	flag.StringVar(&o.embeddingTable, "embedding-table", "segment_embeddings", "BigQuery segment embedding table")
	flag.StringVar(&o.model, "model", "gemini-embedding-2", "target embedding model (must match embedding_models.multi-lingual.model)")
	flag.IntVar(&o.dims, "output-dimensionality", 768, "embedding size (must match embedding_models.multi-lingual.output_dimensionality; 0 = model default)")
	flag.IntVar(&o.rpm, "rpm", 100, "max embedding requests per minute")
	flag.IntVar(&o.limit, "limit", 0, "process at most N segments (0 = all)")
	flag.BoolVar(&o.dryRun, "dry-run", false, "only report how many segments would be embedded")
	flag.Parse()

	// Stop cleanly on Ctrl-C: batches inserted so far are kept.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, o); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, o options) error {
	if o.project == "" {
		return errors.New("-project is required")
	}
	if o.rpm <= 0 {
		return errors.New("-rpm must be positive")
	}

	bq, err := bigquery.NewClient(ctx, o.project)
	if err != nil {
		return fmt.Errorf("creating BigQuery client: %w", err)
	}
	defer bq.Close()

	todo, err := missingSegments(ctx, bq, o)
	if err != nil {
		return err
	}
	media := map[string]bool{}
	for _, s := range todo {
		media[s.MediaID] = true
	}
	limited := ""
	if o.limit > 0 && len(todo) == o.limit {
		limited = fmt.Sprintf(" (limited by -limit=%d)", o.limit)
	}
	log.Printf("segments missing %s embeddings: %d across %d media%s", o.model, len(todo), len(media), limited)
	if o.dryRun || len(todo) == 0 {
		return nil
	}

	gc, err := genai.NewClient(ctx, &genai.ClientConfig{Project: o.project, Location: o.location, Backend: genai.BackendVertexAI})
	if err != nil {
		return fmt.Errorf("creating Gen AI client: %w", err)
	}
	var cfg *genai.EmbedContentConfig
	if o.dims > 0 {
		cfg = &genai.EmbedContentConfig{OutputDimensionality: genai.Ptr(int32(o.dims))}
	}
	limiter := rate.NewLimiter(rate.Limit(float64(o.rpm)/60.0), 1)
	inserter := bq.Dataset(o.dataset).Table(o.embeddingTable).Inserter()

	pending := make([]*model.SegmentEmbedding, 0, insertBatchSize)
	inserted, skipped := 0, 0
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		// Detach from cancellation so an interrupt still persists the
		// embeddings that were already computed.
		if err := inserter.Put(context.WithoutCancel(ctx), pending); err != nil {
			return fmt.Errorf("inserting %d embeddings (after %d inserted): %w", len(pending), inserted, err)
		}
		inserted += len(pending)
		pending = pending[:0]
		return nil
	}

	for _, s := range todo {
		if strings.TrimSpace(s.Script) == "" {
			skipped++
			continue
		}
		if err := limiter.Wait(ctx); err != nil {
			return errors.Join(fmt.Errorf("stopped after %d inserted: %w", inserted, err), flush())
		}
		resp, err := gc.Models.EmbedContent(ctx, o.model, []*genai.Content{genai.NewContentFromText(s.Script, genai.RoleUser)}, cfg)
		if err != nil {
			return errors.Join(fmt.Errorf("embedding media %s segment %d: %w", s.MediaID, s.SequenceNumber, err), flush())
		}
		values, err := embeddingValues(resp, o.dims)
		if err != nil {
			return errors.Join(fmt.Errorf("media %s segment %d: %w", s.MediaID, s.SequenceNumber, err), flush())
		}
		row := model.NewSegmentEmbedding(s.MediaID, s.SequenceNumber, o.model)
		row.Embeddings = values
		pending = append(pending, row)
		if len(pending) == insertBatchSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	log.Printf("inserted %d %s embeddings; skipped %d empty scripts", inserted, o.model, skipped)
	return nil
}

// missingSegments returns the segments that have no embedding for o.model,
// at most o.limit of them when o.limit > 0.
func missingSegments(ctx context.Context, bq *bigquery.Client, o options) ([]missingSegment, error) {
	q := bq.Query(fmt.Sprintf(missingSegmentsQuery, fqn(bq, o.dataset, o.mediaTable), fqn(bq, o.dataset, o.embeddingTable)))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "model_name", Value: o.model},
		{Name: "dims", Value: o.dims},
	}
	it, err := q.Read(ctx)
	if err != nil {
		return nil, fmt.Errorf("querying missing segments: %w", err)
	}
	var todo []missingSegment
	for {
		var s missingSegment
		err := it.Next(&s)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading missing segments: %w", err)
		}
		todo = append(todo, s)
		if o.limit > 0 && len(todo) >= o.limit {
			break
		}
	}
	return todo, nil
}

// embeddingValues extracts the first embedding from resp and checks that it
// has the expected number of dimensions (when dims > 0), so vectors that are
// not comparable with search queries are never persisted.
func embeddingValues(resp *genai.EmbedContentResponse, dims int) ([]float64, error) {
	if resp == nil || len(resp.Embeddings) == 0 || resp.Embeddings[0] == nil {
		return nil, errors.New("model returned no embeddings")
	}
	values := resp.Embeddings[0].Values
	if dims > 0 && len(values) != dims {
		return nil, fmt.Errorf("model returned %d dimensions, want %d", len(values), dims)
	}
	out := make([]float64, len(values))
	for i, v := range values {
		out[i] = float64(v)
	}
	return out, nil
}

func fqn(client *bigquery.Client, dataset, table string) string {
	return strings.Replace(client.Dataset(dataset).Table(table).FullyQualifiedName(), ":", ".", -1)
}
