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

package model

// These objects are used in memory via workflows, but are not persisted to the dataset

// MediaFormatFilter is a simple video format object expressing the intended output
// and the destination width
type MediaFormatFilter struct {
	Format string
	Width  string
}

type TimeSpan struct {
	Start string `json:"start"`
	End   string `json:"end"`
	// Set by the windowed segmentation: exact boundaries and what the start was
	// snapped to (cut, soft_cut, fade, dissolve, with optional +gap/+speech
	// suffix; or gap, silence, model, start).
	StartMs int64  `json:"start_ms,omitempty"`
	EndMs   int64  `json:"end_ms,omitempty"`
	Source  string `json:"source,omitempty"`
}

type MediaSummary struct {
	Title             string        `json:"title"`
	Category          string        `json:"category"`
	Summary           string        `json:"summary"`
	LengthInSeconds   int           `json:"length_in_seconds"`
	MediaUrl          string        `json:"media_url,omitempty"`
	Director          string        `json:"director,omitempty"`
	ReleaseYear       int           `json:"release_year,omitempty"`
	Genre             string        `json:"genre,omitempty"`
	Rating            string        `json:"rating,omitempty"`
	Cast              []*CastMember `json:"cast,omitempty"`
	SegmentTimeStamps []*TimeSpan   `json:"segment_time_stamps,omitempty"`
}

// ShotListMatch records a single search list in which a shot ranked.
type ShotListMatch struct {
	List string `json:"list"`
	Rank int    `json:"rank"`
}

// MatchedShot identifies a shot within a matched segment and the search lists
// that matched it.
type MatchedShot struct {
	ShotIndex int             `json:"shot_index"`
	StartMs   int64           `json:"start_ms"`
	EndMs     int64           `json:"end_ms"`
	Matches   []ShotListMatch `json:"matches"`
}

type SegmentMatchResult struct {
	MediaId        string         `json:"media_id" bigquery:"media_id"`
	SequenceNumber int            `json:"sequence_number" bigquery:"sequence_number"`
	MatchedShots   []*MatchedShot `json:"matched_shots,omitempty" bigquery:"-"`
}
