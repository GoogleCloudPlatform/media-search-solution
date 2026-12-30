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

package model_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"google.golang.org/api/option"
)

func TestNewMedia(t *testing.T) {
	fileName := "test-file.mp4"
	media := model.NewMedia(fileName)

	// Use a UUID 5
	generatedID := uuid.NewSHA1(uuid.NameSpaceURL, ([]byte)(fileName))

	assert.Equal(t, generatedID.String(), media.Id)
	assert.WithinDuration(t, time.Now(), media.CreateDate, time.Second)
	assert.Equal(t, 0, len(media.Cast))
	assert.Equal(t, 0, len(media.Segments))
}

func TestNewSegmentEmbedding(t *testing.T) {
	mediaId := "test-media-id"
	sequenceNumber := 1
	modelName := "test-model"

	embedding := model.NewSegmentEmbedding(mediaId, sequenceNumber, modelName)

	assert.Equal(t, mediaId, embedding.Id)
	assert.Equal(t, sequenceNumber, embedding.SequenceNumber)
	assert.Equal(t, modelName, embedding.ModelName)
	assert.Equal(t, 0, len(embedding.Embeddings))
}

func loadTerraformTableSchema(t *testing.T, resourceName string) bigquery.Schema {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var tfPath string
	for {
		cand := filepath.Join(dir, "build", "terraform", "modules", "bigquery", "main.tf")
		if _, err := os.Stat(cand); err == nil {
			tfPath = cand
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate build/terraform/modules/bigquery/main.tf")
		}
		dir = parent
	}
	raw, err := os.ReadFile(tfPath)
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?s)resource\s+"google_bigquery_table"\s+"` + regexp.QuoteMeta(resourceName) + `"\s*\{.*?schema\s*=\s*<<EOF\n(.*?)\nEOF`)
	m := re.FindSubmatch(raw)
	if m == nil {
		t.Fatalf("could not extract %s schema heredoc from %s", resourceName, tfPath)
	}
	schema, err := bigquery.SchemaFromJSON(m[1])
	if err != nil {
		t.Fatalf("SchemaFromJSON(%s) failed: %v", resourceName, err)
	}
	return schema
}

func assertSchemaCovers(t *testing.T, tableName, prefix string, inferred, actual bigquery.Schema) {
	t.Helper()
	byName := make(map[string]*bigquery.FieldSchema, len(actual))
	for _, f := range actual {
		byName[f.Name] = f
	}
	for _, want := range inferred {
		path := want.Name
		if prefix != "" {
			path = prefix + "." + want.Name
		}
		got, ok := byName[want.Name]
		if !ok {
			t.Errorf("Terraform %s schema missing field %s", tableName, path)
			continue
		}
		if got.Type != want.Type {
			t.Errorf("field %s type = %s, want %s", path, got.Type, want.Type)
		}
		if got.Repeated != want.Repeated {
			t.Errorf("field %s repeated = %v, want %v", path, got.Repeated, want.Repeated)
		}
		if want.Type == bigquery.RecordFieldType {
			assertSchemaCovers(t, tableName, path, want.Schema, got.Schema)
		}
	}
}

func TestMediaBigQuerySchemaMatchesModel(t *testing.T) {
	tfSchema := loadTerraformTableSchema(t, "media_ds_media")
	inferred, err := bigquery.InferSchema(model.Media{})
	if err != nil {
		t.Fatalf("InferSchema(model.Media{}) failed: %v", err)
	}
	assertSchemaCovers(t, "media_ds_media", "", inferred, tfSchema)

	// API-only Segment.MatchedShots must never be emitted into the BigQuery schema.
	for _, f := range inferred {
		if f.Name != "segments" {
			continue
		}
		for _, sf := range f.Schema {
			assert.NotEqual(t, "matched_shots", sf.Name, "Segment.MatchedShots must be excluded from BigQuery schema")
		}
	}

	top := make(map[string]*bigquery.FieldSchema, len(tfSchema))
	for _, f := range tfSchema {
		top[f.Name] = f
	}
	vocab, ok := top["shot_grammar_vocab"]
	if !ok {
		t.Fatal("missing top-level shot_grammar_vocab field")
	}
	assert.Equal(t, bigquery.StringFieldType, vocab.Type)
	assert.False(t, vocab.Repeated)
	assert.False(t, vocab.Required)

	segs, ok := top["segments"]
	if !ok {
		t.Fatal("missing segments field")
	}
	var shotsField *bigquery.FieldSchema
	for _, f := range segs.Schema {
		if f.Name == "shots" {
			shotsField = f
			break
		}
	}
	if shotsField == nil {
		t.Fatal("missing segments.shots field")
	}
	assert.Equal(t, bigquery.RecordFieldType, shotsField.Type)
	assert.True(t, shotsField.Repeated)

	wantShots := map[string]struct {
		typ      bigquery.FieldType
		repeated bool
	}{
		"index":                 {bigquery.IntegerFieldType, false},
		"start_ms":              {bigquery.IntegerFieldType, false},
		"end_ms":                {bigquery.IntegerFieldType, false},
		"transition_in":         {bigquery.StringFieldType, false},
		"transition_out":        {bigquery.StringFieldType, false},
		"transition_in_reason":  {bigquery.StringFieldType, false},
		"transition_out_reason": {bigquery.StringFieldType, false},
		"description":           {bigquery.StringFieldType, false},
		"shot_size":             {bigquery.StringFieldType, false},
		"camera_angle":          {bigquery.StringFieldType, false},
		"camera_movement":       {bigquery.StringFieldType, false},
		"on_screen_text":        {bigquery.StringFieldType, false},
		"people":                {bigquery.StringFieldType, true},
		"inferred_names":        {bigquery.StringFieldType, true},
	}
	assert.Len(t, shotsField.Schema, len(wantShots))
	for _, f := range shotsField.Schema {
		want, ok := wantShots[f.Name]
		if !ok {
			t.Errorf("unexpected segments.shots field %q", f.Name)
			continue
		}
		assert.Equal(t, want.typ, f.Type, "segments.shots.%s type", f.Name)
		assert.Equal(t, want.repeated, f.Repeated, "segments.shots.%s repeated", f.Name)
		assert.False(t, f.Required, "segments.shots.%s must not be REQUIRED", f.Name)
	}

	// Verify StructSaver encodes both populated and legacy (no-shots) rows against the schema.
	withShots := &model.Media{
		Id:               "m1",
		CreateDate:       time.Unix(1700000000, 0).UTC(),
		Title:            "Sample",
		Category:         "movie",
		Summary:          "Summary",
		MediaUrl:         "gs://bucket/sample.mp4",
		ShotGrammarVocab: model.ShotGrammarVocabVersion,
		Segments: []*model.Segment{{
			SequenceNumber: 1,
			Start:          "00:00:00",
			End:            "00:00:05",
			Script:         "A street at dawn.",
			StartMs:        0,
			EndMs:          5000,
			Shots: []*model.Shot{{
				Index:          1,
				StartMs:        0,
				EndMs:          5000,
				TransitionIn:   "start",
				TransitionOut:  "end",
				Description:    "Empty street at sunrise.",
				ShotSize:       "Wide Shot",
				CameraAngle:    "Eye Level",
				CameraMovement: "Static Shot",
				People:         []string{"a pedestrian"},
				InferredNames:  []string{},
			}},
		}},
	}
	if _, _, err := (&bigquery.StructSaver{Struct: withShots, Schema: tfSchema}).Save(); err != nil {
		t.Fatalf("StructSaver.Save(withShots) failed: %v", err)
	}

	withoutShots := &model.Media{
		Id:         "m0",
		CreateDate: time.Unix(1700000000, 0).UTC(),
		Title:      "Legacy",
		Category:   "movie",
		Summary:    "Summary",
		MediaUrl:   "gs://bucket/legacy.mp4",
		Segments: []*model.Segment{{
			SequenceNumber: 1,
			Start:          "00:00:00",
			End:            "00:00:05",
			Script:         "Old row.",
		}},
	}
	if _, _, err := (&bigquery.StructSaver{Struct: withoutShots, Schema: tfSchema}).Save(); err != nil {
		t.Fatalf("StructSaver.Save(withoutShots) failed: %v", err)
	}
}

func TestMediaOldRowDecodesWithoutShots(t *testing.T) {
	// JSON decode of an older row missing shot_grammar_vocab and segments.shots.
	legacyJSON := `{"id":"m0","title":"Legacy","category":"movie","summary":"S","media_url":"gs://b/v.mp4","segments":[{"sequence":1,"start":"00:00:00","end":"00:00:05","script":"Old script"}]}`
	var fromJSON model.Media
	if err := json.Unmarshal([]byte(legacyJSON), &fromJSON); err != nil {
		t.Fatalf("json.Unmarshal legacy row failed: %v", err)
	}
	assert.Empty(t, fromJSON.ShotGrammarVocab)
	assert.Len(t, fromJSON.Segments, 1)
	assert.Nil(t, fromJSON.Segments[0].Shots)

	// BigQuery RowIterator decode of: (1) a legacy row with NULL shot_grammar_vocab
	// and empty repeated shots (scanned via NullString shadow, as in MediaService.Get),
	// and (2) a new row with shot_grammar_vocab populated and empty repeated shots.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
			_, _ = w.Write([]byte(`{
				"jobComplete": true,
				"jobReference": {"projectId": "p", "jobId": "j1"},
				"totalRows": "2",
				"schema": {"fields": [
					{"name": "id", "type": "STRING", "mode": "REQUIRED"},
					{"name": "title", "type": "STRING", "mode": "REQUIRED"},
					{"name": "segments", "type": "RECORD", "mode": "REPEATED", "fields": [
						{"name": "sequence", "type": "INTEGER", "mode": "REQUIRED"},
						{"name": "script", "type": "STRING", "mode": "NULLABLE"},
						{"name": "shots", "type": "RECORD", "mode": "REPEATED", "fields": [
							{"name": "index", "type": "INTEGER", "mode": "NULLABLE"}
						]}
					]},
					{"name": "shot_grammar_vocab", "type": "STRING", "mode": "NULLABLE"}
				]},
				"rows": [
					{"f": [
						{"v": "old-1"},
						{"v": "Old Row"},
						{"v": [{"v": {"f": [{"v": "1"}, {"v": "Hello"}, {"v": []}]}}]},
						{"v": null}
					]},
					{"f": [
						{"v": "new-1"},
						{"v": "New Row"},
						{"v": [{"v": {"f": [{"v": "1"}, {"v": "World"}, {"v": []}]}}]},
						{"v": "` + model.ShotGrammarVocabVersion + `"}
					]}
				]
			}`))
			return
		}
		http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}))
	defer srv.Close()

	ctx := context.Background()
	client, err := bigquery.NewClient(ctx, "p",
		option.WithEndpoint(srv.URL),
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatalf("bigquery.NewClient failed: %v", err)
	}
	defer client.Close()

	it, err := client.Query("SELECT id, title, segments, shot_grammar_vocab FROM t").Read(ctx)
	if err != nil {
		t.Fatalf("Query.Read failed: %v", err)
	}
	wantRows := []struct {
		id    string
		vocab string
	}{
		{"old-1", ""},
		{"new-1", model.ShotGrammarVocabVersion},
	}
	for _, tc := range wantRows {
		var row struct {
			model.Media
			ShotGrammarVocab bigquery.NullString `bigquery:"shot_grammar_vocab"`
		}
		if err := it.Next(&row); err != nil {
			t.Fatalf("it.Next(%s) failed: %v", tc.id, err)
		}
		got := row.Media
		if row.ShotGrammarVocab.Valid {
			got.ShotGrammarVocab = row.ShotGrammarVocab.StringVal
		}
		assert.Equal(t, tc.id, got.Id)
		assert.Equal(t, tc.vocab, got.ShotGrammarVocab)
		assert.Len(t, got.Segments, 1)
		assert.Empty(t, got.Segments[0].Shots)
	}

	// Also verify decoding when a query response omits the new columns entirely.
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"jobComplete": true,
			"jobReference": {"projectId": "p", "jobId": "j2"},
			"totalRows": "1",
			"schema": {"fields": [
				{"name": "id", "type": "STRING", "mode": "REQUIRED"},
				{"name": "segments", "type": "RECORD", "mode": "REPEATED", "fields": [
					{"name": "sequence", "type": "INTEGER", "mode": "REQUIRED"},
					{"name": "script", "type": "STRING", "mode": "NULLABLE"}
				]}
			]},
			"rows": [
				{"f": [
					{"v": "pre-pr3"},
					{"v": [{"v": {"f": [{"v": "1"}, {"v": "No shots column"}]}}]}
				]}
			]
		}`))
	}))
	defer oldSrv.Close()

	oldClient, err := bigquery.NewClient(ctx, "p",
		option.WithEndpoint(oldSrv.URL),
		option.WithHTTPClient(oldSrv.Client()),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatalf("bigquery.NewClient(oldSrv) failed: %v", err)
	}
	defer oldClient.Close()

	oldIt, err := oldClient.Query("SELECT id, segments FROM t").Read(ctx)
	if err != nil {
		t.Fatalf("Query.Read(oldSrv) failed: %v", err)
	}
	var pre model.Media
	if err := oldIt.Next(&pre); err != nil {
		t.Fatalf("oldIt.Next failed: %v", err)
	}
	assert.Equal(t, "pre-pr3", pre.Id)
	assert.Empty(t, pre.ShotGrammarVocab)
	assert.Len(t, pre.Segments, 1)
	assert.Nil(t, pre.Segments[0].Shots)
}

func TestShotEmbeddingBigQuerySchemaMatchesModel(t *testing.T) {
	tfSchema := loadTerraformTableSchema(t, "media_ds_shot_embeddings")
	inferred, err := bigquery.InferSchema(model.ShotEmbedding{})
	if err != nil {
		t.Fatalf("InferSchema(model.ShotEmbedding{}) failed: %v", err)
	}
	assertSchemaCovers(t, "media_ds_shot_embeddings", "", inferred, tfSchema)

	wantFields := map[string]struct {
		typ      bigquery.FieldType
		required bool
		repeated bool
	}{
		"media_id":        {bigquery.StringFieldType, true, false},
		"sequence_number": {bigquery.IntegerFieldType, true, false},
		"shot_index":      {bigquery.IntegerFieldType, true, false},
		"kind":            {bigquery.StringFieldType, true, false},
		"model_name":      {bigquery.StringFieldType, true, false},
		"embeddings":      {bigquery.FloatFieldType, false, true},
	}
	assert.Len(t, tfSchema, len(wantFields))
	for _, f := range tfSchema {
		want, ok := wantFields[f.Name]
		if !ok {
			t.Errorf("unexpected media_ds_shot_embeddings field %q", f.Name)
			continue
		}
		assert.Equal(t, want.typ, f.Type, "field %s type", f.Name)
		assert.Equal(t, want.required, f.Required, "field %s required", f.Name)
		assert.Equal(t, want.repeated, f.Repeated, "field %s repeated", f.Name)
	}

	row := &model.ShotEmbedding{
		MediaId:        "m1",
		SequenceNumber: 2,
		ShotIndex:      3,
		Kind:           model.ShotEmbeddingKindFrameMiddle,
		ModelName:      "gemini-embedding-2",
		Embeddings:     []float64{0.1, -0.2, 0.3},
	}
	if _, _, err := (&bigquery.StructSaver{Struct: row, Schema: tfSchema}).Save(); err != nil {
		t.Fatalf("StructSaver.Save(ShotEmbedding) failed: %v", err)
	}

	assert.Equal(t, "m1/2/3/frame_middle/gemini-embedding-2", row.InsertID())

	kinds := model.VisualShotEmbeddingKinds()
	assert.Equal(t, []string{
		model.ShotEmbeddingKindFrameFirst,
		model.ShotEmbeddingKindFrameMiddle,
		model.ShotEmbeddingKindFrameLast,
	}, kinds)
	// Returned slice must not share mutable package state.
	kinds[0] = "mutated"
	assert.Equal(t, model.ShotEmbeddingKindFrameFirst, model.VisualShotEmbeddingKinds()[0])
}

func TestFormatShotEmbedText(t *testing.T) {
	assert.Equal(t, "", model.FormatShotEmbedText(nil))
	assert.Equal(t, "", model.FormatShotEmbedText(&model.Shot{}))
	assert.Equal(t, "", model.FormatShotEmbedText(&model.Shot{
		Description:  "   ",
		People:       []string{"", " \t "},
		OnScreenText: "\n",
	}))
	assert.Equal(t, "A wide plaza at dusk.", model.FormatShotEmbedText(&model.Shot{
		Description: "  A wide plaza at dusk. ",
	}))
	assert.Equal(t, "A runner crosses the bridge.\nPeople: a runner, a cyclist\nOn-screen text: EXIT 4", model.FormatShotEmbedText(&model.Shot{
		Description:  " A runner crosses the bridge. ",
		People:       []string{" a runner ", "", "a cyclist"},
		OnScreenText: " EXIT 4 ",
	}))
	assert.Equal(t, "People: a presenter\nOn-screen text: LIVE", model.FormatShotEmbedText(&model.Shot{
		People:       []string{"a presenter"},
		OnScreenText: "LIVE",
	}))
}

func loadTerraformLocalSchema(t *testing.T, relPath []string, localName string) (bigquery.Schema, string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var tfPath string
	for {
		cand := filepath.Join(append([]string{dir}, relPath...)...)
		if _, err := os.Stat(cand); err == nil {
			tfPath = cand
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate %s", filepath.Join(relPath...))
		}
		dir = parent
	}
	raw, err := os.ReadFile(tfPath)
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?s)\b` + regexp.QuoteMeta(localName) + `\s*=\s*<<EOF\n(.*?)\nEOF`)
	m := re.FindSubmatch(raw)
	if m == nil {
		t.Fatalf("could not extract local %s schema heredoc from %s", localName, tfPath)
	}
	schema, err := bigquery.SchemaFromJSON(m[1])
	if err != nil {
		t.Fatalf("SchemaFromJSON(%s) failed: %v", localName, err)
	}
	return schema, string(raw)
}

func TestOntologyAndGroundingBigQuerySchemas(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	ontologyPath := []string{"build", "terraform", "modules", "ontology", "main.tf"}

	ontologyCases := []struct {
		localName string
		tables    []string
		sample    any
	}{
		{
			localName: "concepts_schema",
			tables:    []string{"ontology_concepts", "ontology_restricted_concepts"},
			sample: ontology.Concept{
				Scheme:         "km_trailer",
				SchemeVersion:  "1.0",
				ConceptID:      "title_card",
				PrefLabel:      "Title Card",
				AltLabels:      []string{"title slate"},
				Definition:     "Title display.",
				Broader:        []string{},
				Path:           []string{"Title Card"},
				Depth:          1,
				Status:         ontology.StatusActive,
				Flags:          []string{},
				Attributes:     bigquery.NullJSON{JSONVal: `{"profile":"trailer_promo"}`, Valid: true},
				Embedding:      []float64{0.1, 0.2},
				EmbeddingModel: "gemini-embedding-2",
				LoadedAt:       now,
			},
		},
		{
			localName: "mappings_schema",
			tables:    []string{"ontology_mappings", "ontology_restricted_mappings"},
			sample: ontology.Mapping{
				FromScheme:  "a",
				FromVersion: "1.0",
				FromID:      "1",
				Relation:    ontology.RelationExactMatch,
				ToScheme:    "b",
				ToVersion:   "1.0",
				ToID:        "2",
				Provenance:  "official",
			},
		},
		{
			localName: "manifests_schema",
			tables:    []string{"ontology_manifests", "ontology_restricted_manifests"},
			sample: ontology.ManifestRecord{
				Scheme:          "km_trailer",
				SchemeVersion:   "1.0",
				Tier:            1,
				Loader:          ontology.LoaderJSONL,
				Redistributable: true,
				SHA256:          strings.Repeat("0", 64),
				ConceptCount:    5,
				ActiveCount:     5,
				LoadedAt:        now,
			},
		},
	}

	for _, tc := range ontologyCases {
		tfSchema, raw := loadTerraformLocalSchema(t, ontologyPath, tc.localName)
		inferred, err := bigquery.InferSchema(tc.sample)
		if err != nil {
			t.Fatalf("InferSchema(%s) failed: %v", tc.localName, err)
		}
		assertSchemaCovers(t, tc.localName, "", inferred, tfSchema)
		assert.Len(t, tfSchema, len(inferred), "%s column count mismatch", tc.localName)
		if _, _, err := (&bigquery.StructSaver{Struct: tc.sample, Schema: tfSchema}).Save(); err != nil {
			t.Fatalf("StructSaver.Save(%s) failed: %v", tc.localName, err)
		}
		for _, resName := range tc.tables {
			re := regexp.MustCompile(`(?s)resource\s+"google_bigquery_table"\s+"` + regexp.QuoteMeta(resName) + `"\s*\{[^}]*schema\s*=\s*local\.` + regexp.QuoteMeta(tc.localName))
			assert.True(t, re.MatchString(raw), "table %s must reference local.%s", resName, tc.localName)
		}
	}

	// Verify null Attributes round-trips cleanly via StructSaver.
	conceptsSchema, _ := loadTerraformLocalSchema(t, ontologyPath, "concepts_schema")
	if _, _, err := (&bigquery.StructSaver{Struct: ontology.Concept{Scheme: "s", SchemeVersion: "1", ConceptID: "id"}, Schema: conceptsSchema}).Save(); err != nil {
		t.Fatalf("StructSaver.Save(zero Concept) failed: %v", err)
	}

	groundingCases := []struct {
		resource string
		sample   any
	}{
		{
			resource: "media_ds_asset_profile",
			sample: ontology.AssetProfile{
				MediaID:        "m1",
				ProfileID:      "film",
				ProfileVersion: "1.0",
				Method:         "hint",
				Confidence:     0.95,
				Evidence:       bigquery.NullJSON{JSONVal: `{"source":"sidecar"}`, Valid: true},
				Candidates:     bigquery.NullJSON{JSONVal: `["film"]`, Valid: true},
				RunID:          "run-1",
				CreatedAt:      now,
			},
		},
		{
			resource: "media_ds_segment_concepts",
			sample: ontology.SegmentConcept{
				MediaID:        "m1",
				SequenceNumber: 1,
				ProfileID:      "film",
				Axis:           "topic",
				Scheme:         "km_trailer",
				SchemeVersion:  "1.0",
				ConceptID:      "title_card",
				StartTC:        "00:00:01",
				EndTC:          "00:00:04",
				Confidence:     0.9,
				Evidence:       bigquery.NullJSON{JSONVal: `{"descriptor":1}`, Valid: true},
				Method:         "enum",
				CreatedAt:      now,
			},
		},
		{
			resource: "media_ds_grounding_rejects",
			sample: ontology.GroundingReject{
				MediaID:        "m1",
				SequenceNumber: 1,
				Axis:           "topic",
				Reason:         "unknown_concept_id",
				Payload:        bigquery.NullJSON{JSONVal: `{"raw":"invalid"}`, Valid: true},
				RunID:          "run-1",
				CreatedAt:      now,
			},
		},
	}

	for _, tc := range groundingCases {
		tfSchema := loadTerraformTableSchema(t, tc.resource)
		inferred, err := bigquery.InferSchema(tc.sample)
		if err != nil {
			t.Fatalf("InferSchema(%s) failed: %v", tc.resource, err)
		}
		assertSchemaCovers(t, tc.resource, "", inferred, tfSchema)
		assert.Len(t, tfSchema, len(inferred), "%s column count mismatch", tc.resource)
		if _, _, err := (&bigquery.StructSaver{Struct: tc.sample, Schema: tfSchema}).Save(); err != nil {
			t.Fatalf("StructSaver.Save(%s) failed: %v", tc.resource, err)
		}
	}
}

func TestAssetConceptsViewSelectsLatestRunFromAssetProfile(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var tfPath string
	for {
		cand := filepath.Join(dir, "build", "terraform", "modules", "bigquery", "main.tf")
		if _, err := os.Stat(cand); err == nil {
			tfPath = cand
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate build/terraform/modules/bigquery/main.tf")
		}
		dir = parent
	}
	raw, err := os.ReadFile(tfPath)
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?s)resource\s+"google_bigquery_table"\s+"media_ds_asset_concepts"\s*\{.*`)
	m := re.FindString(string(raw))
	if m == "" {
		t.Fatalf("could not locate media_ds_asset_concepts resource in %s", tfPath)
	}
	for _, want := range []string{
		"google_bigquery_table.media_ds_asset_profile",
		"google_bigquery_table.media_ds_segment_concepts",
		"FROM `${google_bigquery_table.media_ds_asset_profile.project}.${google_bigquery_table.media_ds_asset_profile.dataset_id}.${google_bigquery_table.media_ds_asset_profile.table_id}`",
		"ORDER BY created_at DESC, run_id DESC",
		"JOIN latest_runs AS lr",
		"sc.run_id = lr.run_id",
	} {
		assert.Contains(t, m, want, "media_ds_asset_concepts must select each asset's latest run from asset_profile and join segment_concepts on run_id")
	}
}
