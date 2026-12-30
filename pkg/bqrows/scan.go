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

// Package bqrows scans BigQuery media and segment rows while tolerating NULL
// values in additive nullable columns so rows written before those columns
// existed decode cleanly without backfill.
package bqrows

import (
	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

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

func (sr *segmentRow) toModel() *model.Segment {
	if sr == nil {
		return nil
	}
	seg := sr.Segment
	if sr.Shots != nil {
		shots := make([]*model.Shot, len(sr.Shots))
		for i, shr := range sr.Shots {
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
			shots[i] = &sh
		}
		seg.Shots = shots
	}
	return &seg
}

// ScanMediaRow reads one Media row while tolerating NULL values in additive
// nullable columns (shot_grammar_vocab and per-shot transcript fields).
// Returns (nil, err) on any error, including iterator.Done.
func ScanMediaRow(it *bigquery.RowIterator) (*model.Media, error) {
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
			segs[i] = sr.toModel()
		}
		row.Media.Segments = segs
	}
	return &row.Media, nil
}

// ScanSegmentRow reads one Segment row (including nested shots) while
// tolerating NULL values in additive nullable columns.
// Returns (nil, err) on any error, including iterator.Done.
func ScanSegmentRow(it *bigquery.RowIterator) (*model.Segment, error) {
	var row segmentRow
	if err := it.Next(&row); err != nil {
		return nil, err
	}
	return row.toModel(), nil
}
