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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/profiles"
	"google.golang.org/genai"
)

type fakeGroundingStore struct {
	mu              sync.Mutex
	conceptsByKey   map[string][]ontology.Concept // "dataset:scheme@version"
	conceptLoads    map[string]int
	segEmbeddings   map[int][]float64
	vectorHitsByReq map[string][]string // "scheme@version"
	vectorCalls     int
	vectorReqs      []conceptSearchRequest
	vectorErr       error
	insertProfErr   error
	insertConcErr   error
	insertRejErr    error
	profiles        []ontology.AssetProfile
	assertions      []ontology.SegmentConcept
	rejects         []ontology.GroundingReject
}

func newFakeGroundingStore() *fakeGroundingStore {
	return &fakeGroundingStore{
		conceptsByKey:   map[string][]ontology.Concept{},
		conceptLoads:    map[string]int{},
		segEmbeddings:   map[int][]float64{},
		vectorHitsByReq: map[string][]string{},
	}
}

func (f *fakeGroundingStore) LoadActiveConcepts(_ context.Context, dataset, scheme, schemeVersion string) ([]ontology.Concept, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := dataset + ":" + scheme + "@" + schemeVersion
	f.conceptLoads[key]++
	return append([]ontology.Concept(nil), f.conceptsByKey[key]...), nil
}

func (f *fakeGroundingStore) LoadSegmentEmbeddings(_ context.Context, _, _ string, _ int) (map[int][]float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[int][]float64, len(f.segEmbeddings))
	for k, v := range f.segEmbeddings {
		out[k] = append([]float64(nil), v...)
	}
	return out, nil
}

func (f *fakeGroundingStore) VectorSearchConcepts(_ context.Context, req conceptSearchRequest) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vectorCalls++
	f.vectorReqs = append(f.vectorReqs, req)
	if f.vectorErr != nil {
		return nil, f.vectorErr
	}
	return append([]string(nil), f.vectorHitsByReq[req.Scheme+"@"+req.SchemeVersion]...), nil
}

func (f *fakeGroundingStore) InsertAssetProfile(_ context.Context, row ontology.AssetProfile) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.insertProfErr != nil {
		return f.insertProfErr
	}
	f.profiles = append(f.profiles, row)
	return nil
}

func (f *fakeGroundingStore) InsertSegmentConcepts(_ context.Context, rows []ontology.SegmentConcept) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.insertConcErr != nil {
		return f.insertConcErr
	}
	f.assertions = append(f.assertions, rows...)
	return nil
}

func (f *fakeGroundingStore) InsertGroundingRejects(_ context.Context, rows []ontology.GroundingReject) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.insertRejErr != nil {
		return f.insertRejErr
	}
	f.rejects = append(f.rejects, rows...)
	return nil
}

type fakeVerifier struct {
	fn    func(ctx context.Context, sys, prompt string, schema *genai.Schema) (string, error)
	calls atomic.Int64
}

func (v *fakeVerifier) Verify(ctx context.Context, sys, prompt string, schema *genai.Schema) (string, error) {
	v.calls.Add(1)
	return v.fn(ctx, sys, prompt, schema)
}

type fakeFallbackEmbedder struct {
	calls atomic.Int64
	vec   []float32
	err   error
}

func (e *fakeFallbackEmbedder) EmbedContent(_ context.Context, _ string, _ []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
	e.calls.Add(1)
	if e.err != nil {
		return nil, e.err
	}
	return &genai.EmbedContentResponse{
		Embeddings: []*genai.ContentEmbedding{{Values: append([]float32(nil), e.vec...)}},
	}, nil
}

func TestRouteProfile(t *testing.T) {
	pf := &profiles.ProfileFile{
		Profiles: []profiles.Profile{
			{ID: "base", Version: "1.0"},
			{ID: "film", Version: "1.0", Extends: "base"},
			{ID: "trailer_promo", Version: "1.2", Extends: "base"},
		},
	}
	now := time.Date(2026, 12, 19, 1, 2, 3, 0, time.UTC)

	tests := []struct {
		name         string
		category     string
		durationS    int
		meta         map[string]string
		wantID       string
		wantMethod   string
		wantConf     float64
		wantHint     string
		wantDurGuard bool
	}{
		{"valid hint wins", "trailer", 5400, map[string]string{profileHintMetadataKey: "film"}, "film", "hint", 1.0, "", false},
		{"explicit trailer_promo hint overrides duration", "trailer", 5400, map[string]string{profileHintMetadataKey: "trailer_promo"}, "trailer_promo", "hint", 1.0, "", false},
		{"unknown hint falls back to category", "movie", 0, map[string]string{profileHintMetadataKey: "unknown"}, "film", "category_map", 0.8, "unknown", false},
		{"movie maps to film", "Movie", 5400, nil, "film", "category_map", 0.8, "", false},
		{"film maps to film", "film", 0, nil, "film", "category_map", 0.8, "", false},
		{"trailer unknown duration maps to trailer_promo", "trailer", 0, nil, "trailer_promo", "category_map", 0.8, "", false},
		{"trailer 150s maps to trailer_promo", "trailer", 150, nil, "trailer_promo", "category_map", 0.8, "", false},
		{"trailer 600s maps to trailer_promo", "trailer", 600, nil, "trailer_promo", "category_map", 0.8, "", false},
		{"trailer 601s guarded to base", "trailer", 601, nil, "base", "category_map", 0.5, "", true},
		{"trailer 1799s guarded to base", "trailer", 1799, nil, "base", "category_map", 0.5, "", true},
		{"trailer 1800s guarded to film", "trailer", 1800, nil, "film", "category_map", 0.6, "", true},
		{"trailer 5400s guarded to film", "trailer", 5400, nil, "film", "category_map", 0.6, "", true},
		{"trailer_comp maps to trailer_promo", "trailer_comp", 300, nil, "trailer_promo", "category_map", 0.8, "", false},
		{"trailer_comp 5400s guarded to film", "trailer_comp", 5400, nil, "film", "category_map", 0.6, "", true},
		{"unknown category defaults to base", "documentary", 0, nil, "base", "category_map", 0.5, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resolved, ap, err := routeProfile(pf, &model.Media{Id: "m1", Category: tc.category, LengthInSeconds: tc.durationS}, tc.meta, now)
			if err != nil {
				t.Fatalf("routeProfile error: %v", err)
			}
			if resolved.ID != tc.wantID || ap.ProfileID != tc.wantID || ap.Method != tc.wantMethod || ap.Confidence != tc.wantConf {
				t.Errorf("got (%s, %s, %.1f), want (%s, %s, %.1f)",
					ap.ProfileID, ap.Method, ap.Confidence, tc.wantID, tc.wantMethod, tc.wantConf)
			}
			if !ap.Evidence.Valid || !json.Valid([]byte(ap.Evidence.JSONVal)) {
				t.Errorf("expected valid JSON evidence, got %+v", ap.Evidence)
			}
			var ev map[string]any
			if err := json.Unmarshal([]byte(ap.Evidence.JSONVal), &ev); err != nil {
				t.Fatalf("unmarshal evidence: %v", err)
			}
			gotGuard, _ := ev["duration_guard"].(bool)
			if gotGuard != tc.wantDurGuard {
				t.Errorf("evidence duration_guard = %v, want %v (evidence=%s)", gotGuard, tc.wantDurGuard, ap.Evidence.JSONVal)
			}
			if tc.wantDurGuard {
				if gotDur, _ := ev["duration_s"].(float64); int(gotDur) != tc.durationS {
					t.Errorf("evidence duration_s = %v, want %d", ev["duration_s"], tc.durationS)
				}
			}
			if tc.wantHint != "" && !strings.Contains(ap.Evidence.JSONVal, tc.wantHint) {
				t.Errorf("expected ignored_hint %q in evidence %s", tc.wantHint, ap.Evidence.JSONVal)
			}
		})
	}
}

func TestGroundFilterSubtree(t *testing.T) {
	concepts := []ontology.Concept{
		{ConceptID: "c1", PrefLabel: "Sport", Path: []string{"Sport"}, Status: ontology.StatusActive},
		{ConceptID: "c2", PrefLabel: "Football", Broader: []string{"c1"}, Path: []string{"Sport", "Football"}, Status: ontology.StatusActive},
		{ConceptID: "c3", PrefLabel: "League", Broader: []string{"c2", "c1"}, Path: []string{"Sport", "Football", "League"}, Status: ontology.StatusActive},
		{ConceptID: "c4", PrefLabel: "Music", Path: []string{"Music"}, Status: ontology.StatusActive},
	}
	gotByID := filterSubtree(concepts, "c1")
	if len(gotByID) != 3 {
		t.Fatalf("filterSubtree(c1) len = %d, want 3: %+v", len(gotByID), gotByID)
	}
	gotByLabel := filterSubtree(concepts, "Football")
	if len(gotByLabel) != 2 {
		t.Fatalf("filterSubtree(Football) len = %d, want 2: %+v", len(gotByLabel), gotByLabel)
	}
	gotMissing := filterSubtree(concepts, "nonexistent")
	if len(gotMissing) != 0 {
		t.Fatalf("filterSubtree(nonexistent) len = %d, want 0 (fail-closed)", len(gotMissing))
	}
}

func TestLexicalMatches(t *testing.T) {
	concepts := []ontology.Concept{
		{ConceptID: "t1", PrefLabel: "Climate Change", AltLabels: []string{"global warming"}, Status: ontology.StatusActive},
		{ConceptID: "t2", PrefLabel: "Climate Policy", Status: ontology.StatusActive},
		{ConceptID: "t3", PrefLabel: "Ocean Conservation", Status: ontology.StatusActive},
		{ConceptID: "t4", PrefLabel: "The Art", Status: ontology.StatusActive},
	}
	idx := buildLexicalIndex(concepts)
	got := lexicalMatches("A documentary about climate change and global warming in the arctic.", idx, map[string]bool{"t3": true}, 2)
	if len(got) != 2 || got[0].ConceptID != "t1" || got[1].ConceptID != "t2" {
		t.Fatalf("lexicalMatches = %+v, want [t1, t2]", got)
	}
	// Excluded IDs are not returned.
	gotExcl := lexicalMatches("ocean conservation efforts", idx, map[string]bool{"t3": true}, 5)
	if len(gotExcl) != 0 {
		t.Fatalf("expected excluded concept omitted, got %+v", gotExcl)
	}
}

func TestVerifySchemaAndPrompt(t *testing.T) {
	axes := []profiles.AxisConfig{
		{Axis: "topic", Scheme: "pub", SchemeVersion: "1.0", Method: profiles.MethodRetrieveVerify, MaxPicks: 2, MinConfidence: 0.5},
		{Axis: "empty_axis", Scheme: "pub", SchemeVersion: "1.0", Method: profiles.MethodEnum, MaxPicks: 1, MinConfidence: 0.5},
	}
	longDef := strings.Repeat("x", maxDefinitionRunes+50)
	cands := map[string][]ontology.Concept{
		"topic": {
			{ConceptID: "c1", PrefLabel: "Alpha", Definition: longDef},
			{ConceptID: "c2", PrefLabel: "Beta"},
		},
	}
	schema := buildVerifySchema(axes, cands)
	if !reflect.DeepEqual(schema.Required, []string{"topic"}) {
		t.Errorf("Required = %v, want [topic]", schema.Required)
	}
	if _, ok := schema.Properties["empty_axis"]; ok {
		t.Error("empty_axis must be omitted from schema")
	}
	enum := schema.Properties["topic"].Items.Properties["concept_id"].Enum
	if !reflect.DeepEqual(enum, []string{"c1", "c2"}) {
		t.Errorf("enum = %v, want [c1 c2]", enum)
	}

	b1, _ := json.Marshal(schema)
	b2, _ := json.Marshal(buildVerifySchema(axes, cands))
	if shortSHA256(b1) != shortSHA256(b2) || len(shortSHA256(b1)) != shortHashHexLen {
		t.Errorf("schema hash not deterministic or wrong length: %s vs %s", shortSHA256(b1), shortSHA256(b2))
	}

	seg := &model.Segment{SequenceNumber: 3, Start: "00:00:10", End: "00:00:25", Script: "A city street.", Transcript: "Hello world."}
	prompt := buildVerifyPrompt(seg, axes, cands)
	for _, want := range []string{"Segment 3 (00:00:10 - 00:00:25)", "Transcript: Hello world.", "- c1 | Alpha | ", "...", "- c2 | Beta\n"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, longDef) {
		t.Error("expected long definition to be truncated")
	}
}

func TestValidateVerifyResponse(t *testing.T) {
	now := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
	seg := &model.Segment{SequenceNumber: 2, Start: "00:00:05", End: "00:00:15", Script: "Scene text."}
	axes := []axisContext{{
		axis: profiles.AxisConfig{
			Axis: "topic", Scheme: "pub", SchemeVersion: "1.0",
			Method: profiles.MethodRetrieveVerify, MaxPicks: 2, MinConfidence: 0.5,
		},
		byID: map[string]ontology.Concept{
			"c1":        {ConceptID: "c1", Status: ontology.StatusActive},
			"c2":        {ConceptID: "c2", Status: ontology.StatusActive},
			"c3":        {ConceptID: "c3", Status: ontology.StatusActive},
			"not_shown": {ConceptID: "not_shown", Status: ontology.StatusActive},
			"retired":   {ConceptID: "retired", Status: ontology.StatusDeprecated},
		},
	}, {
		axis: profiles.AxisConfig{
			Axis: "suitability", Scheme: "safety", SchemeVersion: "1.0",
			Method: profiles.MethodEnum, MaxPicks: 2, MinConfidence: 0.5,
		},
		byID: map[string]ontology.Concept{
			"s1": {ConceptID: "s1", Status: ontology.StatusActive},
		},
	}}
	candSets := map[string]map[string]struct{}{
		"topic":       {"c1": {}, "c2": {}, "c3": {}, "retired": {}},
		"suitability": {"s1": {}},
	}

	raw := `{
		"topic": [
			{"concept_id": "c1", "confidence": 0.6, "evidence": "first"},
			{"concept_id": "c1", "confidence": 0.9, "evidence": "stronger dup"},
			{"concept_id": "c2", "confidence": 0.8, "evidence": "second"},
			{"concept_id": "c3", "confidence": 0.7, "evidence": "third dropped by max_picks"},
			{"concept_id": "hallucinated", "confidence": 0.95, "evidence": "bad"},
			{"concept_id": "not_shown", "confidence": 0.95, "evidence": "not a candidate"},
			{"concept_id": "retired", "confidence": 0.95, "evidence": "inactive"},
			{"concept_id": "c2", "confidence": 1.2, "evidence": "too high"},
			{"concept_id": "c2", "confidence": -0.1, "evidence": "negative"},
			{"concept_id": "c2", "confidence": 0.49, "evidence": "below threshold"}
		],
		"suitability": [
			{"concept_id": "s1", "confidence": 0.2, "evidence": "weak"}
		]
	}`

	assertions, rejects := validateVerifyResponse(raw, "m1", "film", seg, axes, candSets, "gemini-test", "phash", "shash", "run-1", now)
	if len(assertions) != 2 {
		t.Fatalf("len(assertions) = %d, want 2: %+v", len(assertions), assertions)
	}
	if assertions[0].ConceptID != "c1" || assertions[0].Confidence != 0.9 || !strings.Contains(assertions[0].Evidence.JSONVal, "stronger dup") {
		t.Errorf("unexpected assertions[0]: %+v", assertions[0])
	}
	if assertions[0].Model != "gemini-test" || assertions[0].PromptHash != "phash" || assertions[0].SchemaHash != "shash" || assertions[0].RunID != "run-1" || assertions[0].StartTC != "00:00:05" {
		t.Errorf("missing provenance on assertions[0]: %+v", assertions[0])
	}
	if assertions[1].ConceptID != "c2" || assertions[1].Confidence != 0.8 {
		t.Errorf("unexpected assertions[1]: %+v", assertions[1])
	}

	reasonCounts := map[string]int{}
	for _, r := range rejects {
		reasonCounts[r.Reason]++
		if !r.Payload.Valid || !json.Valid([]byte(r.Payload.JSONVal)) {
			t.Errorf("reject payload invalid JSON: %+v", r)
		}
	}
	if reasonCounts[rejectReasonUnknownConceptID] != 3 || reasonCounts[rejectReasonInvalidConfidence] != 2 || reasonCounts[rejectReasonBelowConfidence] != 2 {
		t.Errorf("unexpected reject counts: %+v", reasonCounts)
	}

	// safeJSONFloat guards NaN/Inf so JSON marshaling never drops payloads.
	if got := safeJSONFloat(math.NaN()); got != "NaN" {
		t.Errorf("safeJSONFloat(NaN) = %v, want NaN", got)
	}
	if got := safeJSONFloat(math.Inf(1)); got != "+Inf" {
		t.Errorf("safeJSONFloat(+Inf) = %v, want +Inf", got)
	}

	// Invalid JSON and null return invalid_json reject with zero assertions.
	for _, bad := range []string{"{not-json", "null", "[]"} {
		a, r := validateVerifyResponse(bad, "m1", "film", seg, axes, candSets, "m", "p", "s", "r", now)
		if len(a) != 0 || len(r) != 1 || r[0].Reason != rejectReasonInvalidJSON {
			t.Errorf("validateVerifyResponse(%q) = (%d assertions, %+v), want 1 invalid_json reject", bad, len(a), r)
		}
	}
}

func TestGroundSegmentsEndToEndAndConcurrency(t *testing.T) {
	cat := &ontology.Catalog{
		Schemes: []ontology.SchemeManifest{
			{Scheme: "pub_topic", Version: "1.0", Tier: 1},
			{Scheme: "pub_safety", Version: "1.0", Tier: 1},
			{Scheme: "res_topic", Version: "3.1", Tier: 2},
		},
	}
	pf := &profiles.ProfileFile{
		Profiles: []profiles.Profile{
			{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "topic", Scheme: "pub_topic", SchemeVersion: "1.0", Method: profiles.MethodRetrieveVerify, TopK: 5, MaxPicks: 2, MinConfidence: 0.5},
					{Axis: "secondary_topic", Scheme: "pub_topic", SchemeVersion: "1.0", Method: profiles.MethodRetrieveVerify, TopK: 5, MaxPicks: 1, MinConfidence: 0.5},
					{Axis: "suitability", Scheme: "pub_safety", SchemeVersion: "1.0", Method: profiles.MethodEnum, MaxPicks: 2, MinConfidence: 0.5},
				},
			},
			{
				ID:      "restricted_film",
				Version: "1.0",
				Extends: "base",
				AxesAdd: []profiles.AxisConfig{
					{Axis: "topic", Scheme: "res_topic", SchemeVersion: "3.1", Method: profiles.MethodRetrieveVerify, TopK: 5, MaxPicks: 2, MinConfidence: 0.5},
				},
			},
		},
	}

	t.Run("tier 2 profile fails closed when include_restricted is false", func(t *testing.T) {
		store := newFakeGroundingStore()
		_, _, _, err := runGrounding(context.Background(), &model.Media{Id: "m1"}, nil, cloud.Ontology{IncludeRestricted: false}, cat, pf, groundingOptions{
			store: store,
		})
		if err == nil || !strings.Contains(err.Error(), "tier 2") {
			t.Fatalf("expected tier 2 fail-closed error, got %v", err)
		}
	})

	t.Run("reuses embeddings, caches concepts, isolates Tier 2, handles segment errors under concurrency", func(t *testing.T) {
		store := newFakeGroundingStore()
		store.conceptsByKey["ontology_restricted:res_topic@3.1"] = []ontology.Concept{
			{ConceptID: "r1", PrefLabel: "Space Exploration", Status: ontology.StatusActive},
			{ConceptID: "r2", PrefLabel: "Orbital Launch", Status: ontology.StatusActive},
		}
		store.conceptsByKey["ontology:pub_topic@1.0"] = []ontology.Concept{
			{ConceptID: "t1", PrefLabel: "Astronomy", Status: ontology.StatusActive},
		}
		store.conceptsByKey["ontology:pub_safety@1.0"] = []ontology.Concept{
			{ConceptID: "s1", PrefLabel: "Safe", Status: ontology.StatusActive},
		}
		store.vectorHitsByReq["res_topic@3.1"] = []string{"r1"}
		store.vectorHitsByReq["pub_topic@1.0"] = []string{"t1"}

		// Segment 1 has a precomputed embedding; segments 2..12 need fallback embedding (once each).
		store.segEmbeddings[1] = []float64{0.1, 0.2}
		segs := make([]*model.Segment, 12)
		for i := range segs {
			segs[i] = &model.Segment{
				SequenceNumber: i + 1,
				Start:          fmt.Sprintf("00:00:%02d", i),
				End:            fmt.Sprintf("00:00:%02d", i+1),
				Script:         fmt.Sprintf("Segment %d about orbital launch.", i+1),
			}
		}
		emb := &fakeFallbackEmbedder{vec: []float32{0.3, 0.4}}
		ver := &fakeVerifier{
			fn: func(_ context.Context, _, prompt string, _ *genai.Schema) (string, error) {
				if strings.Contains(prompt, "Segment 5 (") {
					return "", errors.New("boom")
				}
				if strings.Contains(prompt, "Segment 6 (") {
					return "not-json", nil
				}
				// r2 enters via lexical match on "orbital launch".
				return `{"topic":[{"concept_id":"r1","confidence":0.9,"evidence":"vec"},{"concept_id":"r2","confidence":0.8,"evidence":"lex"}],"secondary_topic":[],"suitability":[{"concept_id":"s1","confidence":0.7,"evidence":"ok"}]}`, nil
			},
		}

		ontCfg := cloud.Ontology{
			IncludeRestricted: true,
			Concurrency:       4,
			RunID:             "run-fixed",
		}
		resolved, ap, stats, err := runGrounding(
			context.Background(),
			&model.Media{Id: "m-race", Category: "movie", Segments: segs},
			map[string]string{profileHintMetadataKey: "restricted_film"},
			ontCfg, cat, pf,
			groundingOptions{
				store:        store,
				verifier:     ver,
				modelName:    "gemini-test",
				embedder:     emb,
				embeddingCfg: cloud.VertexAiEmbeddingModel{Model: "gemini-embedding-2", OutputDimensionality: 2, MaxRequestsPerMinute: 60000},
				retryPolicy:  cloud.RetryPolicy{MaxAttempts: 1},
				logf:         func(string, ...any) {},
			},
		)
		if err != nil {
			t.Fatalf("runGrounding failed: %v", err)
		}
		if resolved.ID != "restricted_film" || ap.Method != "hint" {
			t.Errorf("unexpected route: %s (%s)", resolved.ID, ap.Method)
		}
		if stats.segments != 12 || stats.failed != 2 || stats.assertions != 10*3 || stats.rejects != 2 {
			t.Errorf("unexpected stats: %+v", stats)
		}
		// Each scheme should be loaded exactly once.
		for k, cnt := range store.conceptLoads {
			if cnt != 1 {
				t.Errorf("conceptLoads[%s] = %d, want 1", k, cnt)
			}
		}
		// Fallback embedder called once per missing segment (11), not twice for the 2 retrieve_verify axes.
		if emb.calls.Load() != 11 {
			t.Errorf("fallback embed calls = %d, want 11", emb.calls.Load())
		}
		// Tier 2 vector search must target ontology_restricted only.
		for _, req := range store.vectorReqs {
			if req.Scheme == "res_topic" && req.Dataset != "ontology_restricted" {
				t.Errorf("tier 2 vector search targeted %q, want ontology_restricted", req.Dataset)
			}
		}
		if len(store.profiles) != 1 || len(store.assertions) != 30 || len(store.rejects) != 2 {
			t.Errorf("persisted counts: profiles=%d assertions=%d rejects=%d", len(store.profiles), len(store.assertions), len(store.rejects))
		}
	})

	t.Run("zero active concepts for required axis returns error", func(t *testing.T) {
		tier1PF := &profiles.ProfileFile{
			Profiles: []profiles.Profile{{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "suitability", Scheme: "pub_safety", SchemeVersion: "1.0", Method: profiles.MethodEnum, MaxPicks: 1, MinConfidence: 0.5},
				},
			}},
		}
		store := newFakeGroundingStore()
		_, _, _, err := runGrounding(context.Background(), &model.Media{Id: "m1"}, nil, cloud.Ontology{}, cat, tier1PF, groundingOptions{
			store: store,
		})
		if err == nil || !strings.Contains(err.Error(), "0 active concepts") {
			t.Fatalf("expected 0 active concepts error, got %v", err)
		}
		if len(store.profiles) != 0 || len(store.assertions) != 0 {
			t.Errorf("expected nothing persisted on empty ontology, got profiles=%d assertions=%d", len(store.profiles), len(store.assertions))
		}
	})

	t.Run("root matching zero active concepts returns error", func(t *testing.T) {
		tier1PF := &profiles.ProfileFile{
			Profiles: []profiles.Profile{{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "topic", Scheme: "pub_topic", SchemeVersion: "1.0", Root: "missing_root", Method: profiles.MethodEnum, MaxPicks: 1, MinConfidence: 0.5},
				},
			}},
		}
		store := newFakeGroundingStore()
		store.conceptsByKey["ontology:pub_topic@1.0"] = []ontology.Concept{
			{ConceptID: "t1", PrefLabel: "Astronomy", Status: ontology.StatusActive},
		}
		_, _, _, err := runGrounding(context.Background(), &model.Media{Id: "m1"}, nil, cloud.Ontology{}, cat, tier1PF, groundingOptions{
			store: store,
		})
		if err == nil || !strings.Contains(err.Error(), "matched 0 active concepts") {
			t.Fatalf("expected root-matched 0 active concepts error, got %v", err)
		}
	})

	t.Run("persistence failure returns error", func(t *testing.T) {
		tier1PF := &profiles.ProfileFile{Profiles: []profiles.Profile{{ID: "base", Version: "1.0"}}}
		store := newFakeGroundingStore()
		store.insertProfErr = errors.New("bq write failed")
		_, _, _, err := runGrounding(context.Background(), &model.Media{Id: "m1"}, nil, cloud.Ontology{}, cat, tier1PF, groundingOptions{
			store: store,
		})
		if err == nil || !strings.Contains(err.Error(), "bq write failed") {
			t.Fatalf("expected insert error, got %v", err)
		}
	})

	t.Run("equal datasets fail closed", func(t *testing.T) {
		_, err := normalizeOntologyConfig(cloud.Ontology{Dataset: "same", RestrictedDataset: "same"}, time.Now())
		if err == nil || !strings.Contains(err.Error(), "must differ") {
			t.Fatalf("expected equal-dataset error, got %v", err)
		}
	})
}

func TestVerifyModelTemperatureOverride(t *testing.T) {
	origCfg := &genai.GenerateContentConfig{
		Temperature:      genai.Ptr[float32](0.7),
		ResponseMIMEType: "text/plain",
	}
	base := cloud.NewQuotaAwareModel(origCfg, "gemini-3.8-flash", nil, 0)
	runCfg := &common.GenaiRunConfig{
		CloudConfig: &cloud.Config{
			AgentModels: map[string]cloud.VertexAiLLMModel{
				"critical-flash": {Model: "gemini-3.8-flash", RateLimit: 0},
			},
		},
		AgentModels: map[string]*cloud.QuotaAwareGenerativeAIModel{
			"critical-flash": base,
		},
	}
	vm, name, err := buildVerifyModel(runCfg, "critical-flash")
	if err != nil {
		t.Fatalf("buildVerifyModel failed: %v", err)
	}
	if name != "gemini-3.8-flash" {
		t.Errorf("modelName = %q, want gemini-3.8-flash", name)
	}
	if vm.GenerativeContentConfig.Temperature == nil || *vm.GenerativeContentConfig.Temperature != 0.0 {
		t.Errorf("verify temperature = %v, want 0.0", vm.GenerativeContentConfig.Temperature)
	}
	if vm.GenerativeContentConfig.ResponseMIMEType != "application/json" {
		t.Errorf("verify ResponseMIMEType = %q, want application/json", vm.GenerativeContentConfig.ResponseMIMEType)
	}
	if vm.RateLimit.Burst() != defaultVerifyRateLimit {
		t.Errorf("verify burst = %d, want %d", vm.RateLimit.Burst(), defaultVerifyRateLimit)
	}
	// Original model config must remain untouched.
	if *origCfg.Temperature != 0.7 || origCfg.ResponseMIMEType != "text/plain" {
		t.Errorf("original GenerateContentConfig was mutated: %+v", origCfg)
	}
	if _, _, err := buildVerifyModel(runCfg, "missing"); err == nil {
		t.Error("expected error for missing verify_model")
	}
}
