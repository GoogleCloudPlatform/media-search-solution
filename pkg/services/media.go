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

package services

import (
	"context"
	"fmt"
	"strings"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

type MediaService struct {
	BigqueryClient      *bigquery.Client
	DatasetName         string
	MediaTable          string
	ExposeInferredNames bool
}

// GetFQN returns the fully qualified BQ Table Name
func (s *MediaService) GetFQN() string {
	return strings.Replace(s.BigqueryClient.Dataset(s.DatasetName).Table(s.MediaTable).FullyQualifiedName(), ":", ".", -1)
}

func (s *MediaService) sanitizeShots(shots []*model.Shot) {
	if s.ExposeInferredNames {
		return
	}
	for _, sh := range shots {
		if sh != nil {
			sh.InferredNames = nil
		}
	}
}

// Get returns a media object by id, or an error if it doesn't exist
func (s *MediaService) Get(ctx context.Context, id string) (media *model.Media, err error) {
	q := s.BigqueryClient.Query(fmt.Sprintf(QryFindMediaById, s.GetFQN()))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "id", Value: id},
	}
	itr, err := q.Read(ctx)
	if err != nil {
		return media, err
	}
	// Shadow ShotGrammarVocab with NullString so rows written before the column
	// was added (where BigQuery stores NULL) decode cleanly without backfill.
	var row struct {
		model.Media
		ShotGrammarVocab bigquery.NullString `bigquery:"shot_grammar_vocab"`
	}
	err = itr.Next(&row)
	if err == nil {
		if row.ShotGrammarVocab.Valid {
			row.Media.ShotGrammarVocab = row.ShotGrammarVocab.StringVal
		}
		for _, seg := range row.Media.Segments {
			if seg != nil {
				s.sanitizeShots(seg.Shots)
			}
		}
	}
	return &row.Media, err
}

// GetSegment returns a segment in a specified media type by its sequence number
func (s *MediaService) GetSegment(ctx context.Context, id string, segmentSequence int) (segment *model.Segment, err error) {
	q := s.BigqueryClient.Query(fmt.Sprintf(QryGetSegment, s.GetFQN()))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "id", Value: id},
		{Name: "sequence", Value: segmentSequence},
	}
	itr, err := q.Read(ctx)
	if err != nil {
		return segment, err
	}
	segment = &model.Segment{}
	// Since this should only return a single result
	err = itr.Next(segment)
	if err == nil {
		s.sanitizeShots(segment.Shots)
	}
	return segment, err
}
