// Copyright 2024 Google, LLC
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
//         jaycherian (Jay Cherian)

package services

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/api/iterator"
	"google.golang.org/genai"
)

type SearchService struct {
	BigqueryClient *bigquery.Client
	EmbeddingModel *genai.Models
	ModelName      string
	// EmbedConfig must match the config used when the segment embeddings were
	// generated (same OutputDimensionality); nil means model default.
	EmbedConfig    *genai.EmbedContentConfig
	DatasetName    string
	MediaTable     string
	EmbeddingTable string
}

func (s *SearchService) FindSegments(ctx context.Context, query string, maxResults int) (out []*model.SegmentMatchResult, err error) {
	out = make([]*model.SegmentMatchResult, 0)

	// Create contents from query
	contents := []*genai.Content{
		genai.NewContentFromText(query, genai.RoleUser),
	}
	searchEmbeddings, err := s.EmbeddingModel.EmbedContent(ctx, s.ModelName, contents, s.EmbedConfig)
	if err != nil {
		return out, fmt.Errorf("failed to embed search query: %w", err)
	}
	if searchEmbeddings == nil || len(searchEmbeddings.Embeddings) == 0 {
		return out, fmt.Errorf("embedding model %s returned no embeddings for search query", s.ModelName)
	}

	fqEmbeddingTable := strings.Replace(s.BigqueryClient.Dataset(s.DatasetName).Table(s.EmbeddingTable).FullyQualifiedName(), ":", ".", -1)

	var stringArray []string
	for _, f := range searchEmbeddings.Embeddings[0].Values {
		stringArray = append(stringArray, strconv.FormatFloat(float64(f), 'f', -1, 64))
	}

	queryText := fmt.Sprintf(QrySequenceKnn, fqEmbeddingTable, strings.Join(stringArray, ","), maxResults)

	q := s.BigqueryClient.Query(queryText)
	q.Parameters = []bigquery.QueryParameter{
		{Name: "model_name", Value: s.ModelName},
		{Name: "dims", Value: len(stringArray)},
	}
	itr, err := q.Read(ctx)
	if err != nil {
		return out, err
	}

	for {
		var r = &model.SegmentMatchResult{}
		err := itr.Next(r)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return out, fmt.Errorf("reading vector search results: %w", err)
		}
		out = append(out, r)
	}
	return out, nil
}
