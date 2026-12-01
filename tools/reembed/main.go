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

// Command reembed backfills segment embeddings for an embedding-model upgrade.
//
// Search only compares vectors produced by the configured embedding model
// (VECTOR_SEARCH is pre-filtered by model_name). After switching models, e.g.
// text-embedding-005 -> gemini-embedding-2, existing media return no search
// results until their segments are embedded with the new model. This tool reads
// every segment script from the media table and writes embeddings for the
// target model for segments that do not have one yet. Re-running it is safe: it
// only processes missing (media_id, sequence_number, model_name) rows.
//
// Existing rows for other models are left untouched.
//
//	go run ./tools/reembed -project=my-project -dry-run
//	go run ./tools/reembed -project=my-project
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"strings"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"golang.org/x/time/rate"
	"google.golang.org/api/iterator"
	"google.golang.org/genai"
)

// QryMissingSegments selects segments that have no embedding for @model_name.
// Table names are server-side configuration (flags), backtick-quoted; the
// model name is bound as a query parameter.
const QryMissingSegments = "SELECT m.id AS media_id, s.sequence AS sequence_number, s.script AS script " +
	"FROM `%s` AS m, UNNEST(m.segments) AS s " +
	"WHERE NOT EXISTS (SELECT 1 FROM `%s` AS e WHERE e.media_id = m.id AND e.sequence_number = s.sequence AND e.model_name = @model_name) " +
	"ORDER BY media_id, sequence_number"

const insertBatchSize = 100

type missingSegment struct {
	MediaId        string `bigquery:"media_id"`
	SequenceNumber int    `bigquery:"sequence_number"`
	Script         string `bigquery:"script"`
}

// batchBounds splits n items into consecutive [start, end) ranges of at most size items.
func batchBounds(n, size int) [][2]int {
	var out [][2]int
	for start := 0; start < n; start += size {
		out = append(out, [2]int{start, min(start+size, n)})
	}
	return out
}

func fqn(client *bigquery.Client, dataset, table string) string {
	return strings.Replace(client.Dataset(dataset).Table(table).FullyQualifiedName(), ":", ".", -1)
}

func main() {
	project := flag.String("project", "", "Google Cloud project ID (required)")
	location := flag.String("location", "global", "Vertex AI location for the embedding model")
	dataset := flag.String("dataset", "media_ds", "BigQuery dataset")
	mediaTable := flag.String("media-table", "media", "BigQuery media table")
	embeddingTable := flag.String("embedding-table", "segment_embeddings", "BigQuery segment embedding table")
	modelName := flag.String("model", "gemini-embedding-2", "target embedding model (must match embedding_models.multi-lingual.model)")
	dims := flag.Int("output-dimensionality", 768, "embedding size (must match embedding_models.multi-lingual.output_dimensionality; 0 = model default)")
	rpm := flag.Int("rpm", 100, "max embedding requests per minute")
	limit := flag.Int("limit", 0, "process at most N segments (0 = all)")
	dryRun := flag.Bool("dry-run", false, "only report how many segments would be embedded")
	flag.Parse()
	if *project == "" {
		log.Fatal("-project is required")
	}

	ctx := context.Background()
	bq, err := bigquery.NewClient(ctx, *project)
	if err != nil {
		log.Fatalf("bigquery client: %v", err)
	}
	defer bq.Close()

	q := bq.Query(fmt.Sprintf(QryMissingSegments, fqn(bq, *dataset, *mediaTable), fqn(bq, *dataset, *embeddingTable)))
	q.Parameters = []bigquery.QueryParameter{{Name: "model_name", Value: *modelName}}
	it, err := q.Read(ctx)
	if err != nil {
		log.Fatalf("query missing segments: %v", err)
	}
	var todo []missingSegment
	for {
		var r missingSegment
		err := it.Next(&r)
		if err == iterator.Done {
			break
		}
		if err != nil {
			log.Fatalf("reading missing segments: %v", err)
		}
		todo = append(todo, r)
		if *limit > 0 && len(todo) >= *limit {
			break
		}
	}
	media := map[string]bool{}
	for _, s := range todo {
		media[s.MediaId] = true
	}
	log.Printf("segments missing %s embeddings: %d (across %d media)", *modelName, len(todo), len(media))
	if *dryRun || len(todo) == 0 {
		return
	}

	gc, err := genai.NewClient(ctx, &genai.ClientConfig{Project: *project, Location: *location, Backend: genai.BackendVertexAI})
	if err != nil {
		log.Fatalf("genai client: %v", err)
	}
	var cfg *genai.EmbedContentConfig
	if *dims > 0 {
		cfg = &genai.EmbedContentConfig{OutputDimensionality: genai.Ptr(int32(*dims))}
	}
	limiter := rate.NewLimiter(rate.Limit(float64(*rpm)/60.0), 1)

	rows := make([]*model.SegmentEmbedding, 0, len(todo))
	skipped := 0
	for i, s := range todo {
		if strings.TrimSpace(s.Script) == "" {
			skipped++
			continue
		}
		if err := limiter.Wait(ctx); err != nil {
			log.Fatalf("rate limiter: %v", err)
		}
		resp, err := gc.Models.EmbedContent(ctx, *modelName, []*genai.Content{genai.NewContentFromText(s.Script, genai.RoleUser)}, cfg)
		if err != nil {
			log.Fatalf("embedding media %s segment %d: %v (%d of %d done; re-run to resume after inserting)", s.MediaId, s.SequenceNumber, err, i, len(todo))
		}
		if len(resp.Embeddings) == 0 {
			log.Fatalf("embedding media %s segment %d: model returned no embeddings", s.MediaId, s.SequenceNumber)
		}
		row := model.NewSegmentEmbedding(s.MediaId, s.SequenceNumber, *modelName)
		for _, v := range resp.Embeddings[0].Values {
			row.Embeddings = append(row.Embeddings, float64(v))
		}
		rows = append(rows, row)
	}

	inserter := bq.Dataset(*dataset).Table(*embeddingTable).Inserter()
	for i, b := range batchBounds(len(rows), insertBatchSize) {
		if err := inserter.Put(ctx, rows[b[0]:b[1]]); err != nil {
			log.Fatalf("insert batch %d: %v", i+1, err)
		}
	}
	dim := 0
	if len(rows) > 0 {
		dim = len(rows[0].Embeddings)
	}
	log.Printf("inserted %d %s embeddings (%d-d); skipped %d empty scripts", len(rows), *modelName, dim, skipped)
}
