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

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Actor is used to represent the public details of an actor or actress.
type Actor struct {
	Id           string    `json:"id" bigquery:"id"`
	CreateDate   time.Time `json:"create_date" bigquery:"create_date"`
	Name         string    `json:"name" bigquery:"name"`
	DateOfBirth  time.Time `json:"dob" bigquery:"dob"` // Or time.Time if you need more precise handling
	DateOfDeath  time.Time `json:"dod" bigquery:"dod"`
	PlaceOfBirth string    `json:"pob" bigquery:"pob"`
	Biography    string    `json:"bio" bigquery:"bio"`
	Aliases      []string  `json:"aliases" bigquery:"aliases"`
	Awards       []string  `json:"awards" bigquery:"awards"`
	Nominations  []string  `json:"nominations" bigquery:"nominations"`
	ImageURL     string    `json:"ima_url" bigquery:"img_url"`
}

// Media capture the highest level of metadata about a media file.
type Media struct {
	Id              string        `json:"id" bigquery:"id"`
	CreateDate      time.Time     `json:"create_date" bigquery:"create_date"`
	Title           string        `json:"title" bigquery:"title"`
	Category        string        `json:"category" bigquery:"category"`
	Summary         string        `json:"summary" bigquery:"summary"`
	LengthInSeconds int           `json:"length_in_seconds" bigquery:"length_in_seconds"`
	MediaUrl        string        `json:"media_url" bigquery:"media_url"`
	Director        string        `json:"director,omitempty" bigquery:"director"`
	ReleaseYear     int           `json:"release_year,omitempty" bigquery:"release_year"`
	Genre           string        `json:"genre,omitempty" bigquery:"genre"`
	Rating          string        `json:"rating,omitempty" bigquery:"rating"`
	Cast            []*CastMember `json:"cast,omitempty" bigquery:"cast"`
	Segments        []*Segment    `json:"segments,omitempty" bigquery:"segments"`
	// FrameRate is the probed video frame rate as a rational string, e.g. "24000/1001".
	FrameRate string `json:"frame_rate,omitempty" bigquery:"frame_rate"`
	// TranscriptURI points to the stored word-level transcript JSON, if one was made.
	TranscriptURI string `json:"transcript_uri,omitempty" bigquery:"transcript_uri"`
	// TranscriptStatus is ok, partial, failed or no_audio; empty when transcription is off.
	TranscriptStatus string `json:"transcript_status,omitempty" bigquery:"transcript_status"`
	// TranscriptCoverage is the share of the media covered by the transcript (0-1).
	TranscriptCoverage float64 `json:"transcript_coverage,omitempty" bigquery:"transcript_coverage"`
	// ShotGrammarVocab records the controlled vocabulary version used for shot
	// grammar fields (shot_size, camera_angle, camera_movement) on this row.
	// Callers scanning BigQuery rows written before this column was added must
	// shadow this field with bigquery.NullString, because BigQuery leaves newly
	// added NULLABLE columns NULL on existing rows.
	ShotGrammarVocab string `json:"shot_grammar_vocab,omitempty" bigquery:"shot_grammar_vocab"`
}

func NewMedia(fileName string) *Media {
	// Use a UUID 5
	generatedID := uuid.NewSHA1(uuid.NameSpaceURL, ([]byte)(fileName))
	return &Media{
		Id:         generatedID.String(),
		CreateDate: time.Now(),
		Cast:       make([]*CastMember, 0),
		Segments:   make([]*Segment, 0),
	}
}

// Segment is a representation of a time span and it's sequence in a media object
// giving granular detail for the agent objects to interrogate
type Segment struct {
	SequenceNumber   int    `json:"sequence" bigquery:"sequence"`
	TokensToGenerate int    `json:"tokens_to_generate" bigquery:"tokens_to_generate"`
	TokensGenerated  int    `json:"tokens_generated" bigquery:"tokens_generated"`
	Start            string `json:"start" bigquery:"start"`
	End              string `json:"end" bigquery:"end"`
	Script           string `json:"script" bigquery:"script"`
	// StartMs/EndMs are exact, frame-aligned boundaries in milliseconds when the
	// windowed segmentation produced them; Start/End stay HH:MM:SS for compatibility.
	StartMs int64 `json:"start_ms,omitempty" bigquery:"start_ms"`
	EndMs   int64 `json:"end_ms,omitempty" bigquery:"end_ms"`
	// BoundarySource records what the segment start was snapped to: a visual
	// transition (cut, soft_cut, fade, dissolve, optionally suffixed +gap when
	// inside an inter-utterance pause or +speech when inside an utterance), a
	// fallback (gap, silence, model), or start.
	BoundarySource string `json:"boundary_source,omitempty" bigquery:"boundary_source"`
	// Transcript is the speech inside the segment, if a transcript was made.
	Transcript string `json:"transcript,omitempty" bigquery:"transcript"`
	// Shots holds the detected shots inside this segment when shot descriptions were stored.
	Shots []*Shot `json:"shots,omitempty" bigquery:"shots"`
	// MatchedShots lists the shots in this segment that matched a search query.
	// It is populated by the API server and never persisted to BigQuery.
	MatchedShots []*MatchedShot `json:"matched_shots,omitempty" bigquery:"-"`
}

// Shot is one shot inside a segment, combining detected timing and transitions
// with optional model-generated description and shot grammar metadata.
type Shot struct {
	Index               int      `json:"index" bigquery:"index"`
	StartMs             int64    `json:"start_ms" bigquery:"start_ms"`
	EndMs               int64    `json:"end_ms" bigquery:"end_ms"`
	TransitionIn        string   `json:"transition_in,omitempty" bigquery:"transition_in"`
	TransitionOut       string   `json:"transition_out,omitempty" bigquery:"transition_out"`
	TransitionInReason  string   `json:"transition_in_reason,omitempty" bigquery:"transition_in_reason"`
	TransitionOutReason string   `json:"transition_out_reason,omitempty" bigquery:"transition_out_reason"`
	Description         string   `json:"description,omitempty" bigquery:"description"`
	ShotSize            string   `json:"shot_size,omitempty" bigquery:"shot_size"`
	CameraAngle         string   `json:"camera_angle,omitempty" bigquery:"camera_angle"`
	CameraMovement      string   `json:"camera_movement,omitempty" bigquery:"camera_movement"`
	OnScreenText        string   `json:"on_screen_text,omitempty" bigquery:"on_screen_text"`
	People              []string `json:"people,omitempty" bigquery:"people"`
	InferredNames       []string `json:"inferred_names,omitempty" bigquery:"inferred_names"`
	// Transcript holds the transcribed words whose midpoints fall inside this
	// shot. TranscriptContinuesPrev and TranscriptContinuesNext report whether
	// an utterance containing a word in this shot also has a word before or
	// after it (when a brief wordless shot sits between two halves of an
	// utterance, the wordless shot has both flags false while the flanking shots
	// keep their continuation flags set). Callers scanning BigQuery rows written
	// before these columns were added must shadow these three fields with
	// bigquery.NullString and bigquery.NullBool (see pkg/bqrows), because
	// BigQuery leaves newly added NULLABLE fields NULL on existing rows.
	Transcript              string `json:"transcript,omitempty" bigquery:"transcript"`
	TranscriptContinuesPrev bool   `json:"transcript_continues_prev,omitempty" bigquery:"transcript_continues_prev"`
	TranscriptContinuesNext bool   `json:"transcript_continues_next,omitempty" bigquery:"transcript_continues_next"`
}

// CastMember is a mapping object from a character to an actor
type CastMember struct {
	CharacterName string `json:"character_name" bigquery:"character_name"`
	ActorName     string `json:"actor_name" bigquery:"actor_name"`
}

// CastDialog is a mapping from a character to the spoken word in a segment
type CastDialog struct {
	CharacterName string `json:"character_name" bigquery:"character_name"`
	Dialog        string `json:"dialog" bigquery:"dialog"`
}

// SegmentEmbedding captures the summary embedding of a media file, good for general searches.
type SegmentEmbedding struct {
	Id             string    `json:"id" bigquery:"media_id"`
	SequenceNumber int       `json:"sequence_number" bigquery:"sequence_number"`
	ModelName      string    `json:"model_name" bigquery:"model_name"`
	Embeddings     []float64 `json:"embeddings" bigquery:"embeddings"`
}

// MaxShotEmbedTranscriptRunes caps the spoken transcript excerpt included in
// FormatShotEmbedText (~1 minute of speech) so a long unbroken monologue cannot
// swamp the visual description or exceed embedding input limits. The full shot
// transcript remains stored in BigQuery on Shot.Transcript.
const MaxShotEmbedTranscriptRunes = 1000

func truncateShotEmbedRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return strings.TrimSpace(s[:i])
		}
		n++
	}
	return s
}

// FormatShotEmbedText combines a shot's trimmed description, people,
// on-screen text, and spoken transcript (capped at MaxShotEmbedTranscriptRunes)
// into the text embedded for shot-level search. It returns an empty string when
// all four are blank.
func FormatShotEmbedText(sh *Shot) string {
	if sh == nil {
		return ""
	}
	var parts []string
	if d := strings.TrimSpace(sh.Description); d != "" {
		parts = append(parts, d)
	}
	var people []string
	for _, p := range sh.People {
		if t := strings.TrimSpace(p); t != "" {
			people = append(people, t)
		}
	}
	if len(people) > 0 {
		parts = append(parts, "People: "+strings.Join(people, ", "))
	}
	if ost := strings.TrimSpace(sh.OnScreenText); ost != "" {
		parts = append(parts, "On-screen text: "+ost)
	}
	if tr := truncateShotEmbedRunes(strings.TrimSpace(sh.Transcript), MaxShotEmbedTranscriptRunes); tr != "" {
		parts = append(parts, "Spoken: "+tr)
	}
	return strings.Join(parts, "\n")
}

// Shot embedding kind values stored in shot_embeddings.kind.
const (
	ShotEmbeddingKindText        = "text"
	ShotEmbeddingKindFrameFirst  = "frame_first"
	ShotEmbeddingKindFrameMiddle = "frame_middle"
	ShotEmbeddingKindFrameLast   = "frame_last"
)

// VisualShotEmbeddingKinds returns the visual shot embedding kinds.
func VisualShotEmbeddingKinds() []string {
	return []string{
		ShotEmbeddingKindFrameFirst,
		ShotEmbeddingKindFrameMiddle,
		ShotEmbeddingKindFrameLast,
	}
}

// ShotEmbedding captures a text or visual embedding for one shot inside a segment.
type ShotEmbedding struct {
	MediaId        string    `json:"media_id" bigquery:"media_id"`
	SequenceNumber int       `json:"sequence_number" bigquery:"sequence_number"`
	ShotIndex      int       `json:"shot_index" bigquery:"shot_index"`
	Kind           string    `json:"kind" bigquery:"kind"`
	ModelName      string    `json:"model_name" bigquery:"model_name"`
	Embeddings     []float64 `json:"embeddings" bigquery:"embeddings"`
}

// InsertID returns a deterministic BigQuery streaming insert ID so retries
// de-duplicate on a best-effort basis without deleting against the streaming
// buffer.
func (e *ShotEmbedding) InsertID() string {
	return fmt.Sprintf("%s/%d/%d/%s/%s", e.MediaId, e.SequenceNumber, e.ShotIndex, e.Kind, e.ModelName)
}

func NewSegmentEmbedding(
	mediaId string,
	sequenceNumber int,
	modelName string) *SegmentEmbedding {

	return &SegmentEmbedding{
		Id:             mediaId,
		SequenceNumber: sequenceNumber,
		ModelName:      modelName,
		Embeddings:     make([]float64, 0),
	}
}
