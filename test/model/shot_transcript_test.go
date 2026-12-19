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

package model_test

import (
	"encoding/json"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"github.com/stretchr/testify/assert"
)

func TestFormatShotEmbedTextWithTranscript(t *testing.T) {
	base := &model.Shot{
		Description:  "A runner crosses the bridge.",
		People:       []string{"a runner", "a cyclist"},
		OnScreenText: "EXIT 4",
	}
	wantBase := model.FormatShotEmbedText(base)

	// Empty or whitespace-only transcript must be byte-for-byte unchanged.
	withEmpty := *base
	withEmpty.Transcript = ""
	assert.Equal(t, wantBase, model.FormatShotEmbedText(&withEmpty))

	withSpaces := *base
	withSpaces.Transcript = "  \t\n "
	assert.Equal(t, wantBase, model.FormatShotEmbedText(&withSpaces))

	// Non-empty transcript is trimmed and appended after a newline.
	withSpoken := *base
	withSpoken.Transcript = "  Keep moving forward. \n"
	assert.Equal(t, wantBase+"\nSpoken: Keep moving forward.", model.FormatShotEmbedText(&withSpoken))

	// Transcript alone still produces a non-empty embed string.
	assert.Equal(t, "Spoken: Hello there.", model.FormatShotEmbedText(&model.Shot{
		Transcript: " Hello there. ",
	}))

	// Whitespace-only across all fields yields empty string.
	assert.Equal(t, "", model.FormatShotEmbedText(&model.Shot{
		Description:  " ",
		OnScreenText: "\t",
		Transcript:   "\n ",
	}))
}

func TestShotTranscriptSchemaSaveAndJSON(t *testing.T) {
	tfSchema := loadTerraformTableSchema(t, "media_ds_media")
	inferred, err := bigquery.InferSchema(model.Media{})
	if err != nil {
		t.Fatalf("InferSchema(model.Media{}) failed: %v", err)
	}
	assertSchemaCovers(t, "media_ds_media", "", inferred, tfSchema)

	var shotsSchema bigquery.Schema
	for _, f := range tfSchema {
		if f.Name == "segments" {
			for _, sf := range f.Schema {
				if sf.Name == "shots" {
					shotsSchema = sf.Schema
				}
			}
		}
	}
	if len(shotsSchema) == 0 {
		t.Fatal("segments.shots schema not found")
	}
	byName := make(map[string]*bigquery.FieldSchema, len(shotsSchema))
	for _, f := range shotsSchema {
		byName[f.Name] = f
	}
	want := map[string]bigquery.FieldType{
		"transcript":                bigquery.StringFieldType,
		"transcript_continues_prev": bigquery.BooleanFieldType,
		"transcript_continues_next": bigquery.BooleanFieldType,
	}
	for name, typ := range want {
		f, ok := byName[name]
		if !ok {
			t.Fatalf("segments.shots missing %q", name)
		}
		assert.Equal(t, typ, f.Type, "field %s type", name)
		assert.False(t, f.Required, "field %s must be NULLABLE", name)
		assert.False(t, f.Repeated, "field %s must not be REPEATED", name)
	}

	row := &model.Media{
		Id:         "m-transcript",
		CreateDate: time.Unix(1700000000, 0).UTC(),
		Title:      "Sample",
		Category:   "documentary",
		Summary:    "Summary",
		MediaUrl:   "gs://example-bucket/sample.mp4",
		Segments: []*model.Segment{{
			SequenceNumber: 1,
			Start:          "00:00:00",
			End:            "00:00:06",
			Script:         "Two shots.",
			StartMs:        0,
			EndMs:          6000,
			Shots: []*model.Shot{
				{
					Index:                   1,
					StartMs:                 0,
					EndMs:                   3000,
					Transcript:              "Good morning",
					TranscriptContinuesPrev: false,
					TranscriptContinuesNext: true,
				},
				{
					Index:   2,
					StartMs: 3000,
					EndMs:   6000,
				},
			},
		}},
	}
	if _, _, err := (&bigquery.StructSaver{Struct: row, Schema: tfSchema}).Save(); err != nil {
		t.Fatalf("StructSaver.Save failed: %v", err)
	}

	// Empty transcript and false continuation flags are omitted from JSON.
	rawEmpty, err := json.Marshal(row.Segments[0].Shots[1])
	if err != nil {
		t.Fatalf("json.Marshal empty shot: %v", err)
	}
	var mEmpty map[string]any
	if err := json.Unmarshal(rawEmpty, &mEmpty); err != nil {
		t.Fatalf("json.Unmarshal empty shot: %v", err)
	}
	assert.NotContains(t, mEmpty, "transcript")
	assert.NotContains(t, mEmpty, "transcript_continues_prev")
	assert.NotContains(t, mEmpty, "transcript_continues_next")

	// Populated transcript and true continuation flag are serialized; false flag is omitted.
	rawPop, err := json.Marshal(row.Segments[0].Shots[0])
	if err != nil {
		t.Fatalf("json.Marshal populated shot: %v", err)
	}
	var mPop map[string]any
	if err := json.Unmarshal(rawPop, &mPop); err != nil {
		t.Fatalf("json.Unmarshal populated shot: %v", err)
	}
	assert.Equal(t, "Good morning", mPop["transcript"])
	assert.NotContains(t, mPop, "transcript_continues_prev")
	assert.Equal(t, true, mPop["transcript_continues_next"])
}
