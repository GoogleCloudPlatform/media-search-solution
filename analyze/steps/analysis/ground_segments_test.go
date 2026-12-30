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
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/profiles"
	"google.golang.org/api/option"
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
	commitErr       error
	commits         []groundingCommitRequest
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

func (f *fakeGroundingStore) CommitGroundingRun(_ context.Context, req groundingCommitRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commitErr != nil {
		return f.commitErr
	}
	f.commits = append(f.commits, req)
	f.profiles = append(f.profiles, req.AssetProfile)
	f.assertions = append(f.assertions, req.Assertions...)
	f.rejects = append(f.rejects, req.Rejects...)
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
	fn    func(ctx context.Context) (*genai.EmbedContentResponse, error)
}

func (e *fakeFallbackEmbedder) EmbedContent(ctx context.Context, _ string, _ []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
	e.calls.Add(1)
	if e.fn != nil {
		return e.fn(ctx)
	}
	if e.err != nil {
		return nil, e.err
	}
	return &genai.EmbedContentResponse{
		Embeddings: []*genai.ContentEmbedding{{Values: append([]float32(nil), e.vec...)}},
	}, nil
}

type fakeContentGenerator struct {
	fn func(ctx context.Context, sys, cache string, contents []*genai.Content, schema *genai.Schema) (*genai.GenerateContentResponse, error)
}

func (f fakeContentGenerator) GenerateContent(ctx context.Context, sys, cache string, contents []*genai.Content, schema *genai.Schema) (*genai.GenerateContentResponse, error) {
	return f.fn(ctx, sys, cache, contents, schema)
}

func TestRouteProfile(t *testing.T) {
	pf := &profiles.ProfileFile{
		Profiles: []profiles.Profile{
			{ID: "base", Version: "1.0"},
			{ID: "film", Version: "1.0", Extends: "base"},
			{ID: "trailer_promo", Version: "1.2", Extends: "base"},
			{ID: "bundled_only", Version: "1.0"},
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
		{"explicit bundled_only hint selects bundled_only", "movie", 5400, map[string]string{profileHintMetadataKey: "bundled_only"}, "bundled_only", "hint", 1.0, "", false},
		{"bundled_only category maps to bundled_only", "bundled_only", 120, nil, "bundled_only", "category_map", 0.8, "", false},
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
		{Axis: "topic", Scheme: "pub", SchemeVersion: "1.0", Method: profiles.MethodRetrieveVerify, MaxPicks: 2, MinConfidence: profiles.Float64Ptr(0.5)},
		{Axis: "empty_axis", Scheme: "pub", SchemeVersion: "1.0", Method: profiles.MethodEnum, MaxPicks: 1, MinConfidence: profiles.Float64Ptr(0.0)},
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
	for _, want := range []string{"Segment 3 (00:00:10 - 00:00:25)", "Transcript: Hello world.", "min_confidence=0.50", "- c1 | Alpha | ", "...", "- c2 | Beta\n"} {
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
			Method: profiles.MethodRetrieveVerify, MaxPicks: 2, MinConfidence: profiles.Float64Ptr(0.5),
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
			Method: profiles.MethodEnum, MaxPicks: 2, MinConfidence: profiles.Float64Ptr(0.5),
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

	// Markdown code fences (```json ... ``` and ``` ... ```) are stripped before unmarshaling.
	for _, fenced := range []string{
		"```json\n{\"topic\":[{\"concept_id\":\"c1\",\"confidence\":0.85,\"evidence\":\"fenced\"}],\"suitability\":[]}\n```",
		"  ```\n{\"topic\":[{\"concept_id\":\"c1\",\"confidence\":0.85,\"evidence\":\"bare fence\"}],\"suitability\":[]}\n```  ",
	} {
		fa, fr := validateVerifyResponse(fenced, "m1", "film", seg, axes, candSets, "m", "p", "s", "r", now)
		if len(fr) != 0 || len(fa) != 1 || fa[0].ConceptID != "c1" {
			t.Errorf("fenced response %q -> (%+v, %+v), want 1 assertion and 0 rejects", fenced, fa, fr)
		}
	}

	// Explicit min_confidence = 0.0 accepts confidence 0.0.
	zeroAxes := []axisContext{{
		axis: profiles.AxisConfig{
			Axis: "topic", Scheme: "pub", SchemeVersion: "1.0",
			Method: profiles.MethodEnum, MaxPicks: 1, MinConfidence: profiles.Float64Ptr(0.0),
		},
		byID: map[string]ontology.Concept{"c1": {ConceptID: "c1", Status: ontology.StatusActive}},
	}}
	za, zr := validateVerifyResponse(`{"topic":[{"concept_id":"c1","confidence":0.0,"evidence":"zero ok"}]}`,
		"m1", "base", seg, zeroAxes, map[string]map[string]struct{}{"topic": {"c1": {}}}, "m", "p", "s", "r", now)
	if len(zr) != 0 || len(za) != 1 || za[0].Confidence != 0.0 {
		t.Errorf("explicit min_confidence=0.0 -> (%+v, %+v), want 1 assertion with confidence 0.0", za, zr)
	}

	// safeJSONFloat guards NaN/Inf so JSON marshaling never drops payloads.
	if got := safeJSONFloat(math.NaN()); got != "NaN" {
		t.Errorf("safeJSONFloat(NaN) = %v, want NaN", got)
	}
	if got := safeJSONFloat(math.Inf(1)); got != "+Inf" {
		t.Errorf("safeJSONFloat(+Inf) = %v, want +Inf", got)
	}

	// Invalid JSON, null, arrays, and unclosed fences return invalid_json reject with zero assertions.
	for _, bad := range []string{"{not-json", "null", "[]", "```json\n{\"topic\":[]}"} {
		a, r := validateVerifyResponse(bad, "m1", "film", seg, axes, candSets, "m", "p", "s", "r", now)
		if len(a) != 0 || len(r) != 1 || r[0].Reason != rejectReasonInvalidJSON {
			t.Errorf("validateVerifyResponse(%q) = (%d assertions, %+v), want 1 invalid_json reject", bad, len(a), r)
		}
	}
}

func TestGroundSegmentsEndToEndAndConcurrency(t *testing.T) {
	cat := &ontology.Catalog{
		Schemes: []ontology.SchemeManifest{
			{Scheme: "pub_topic", Version: "1.0", Tier: 1, DefaultSource: "data/pub_topic.jsonl"},
			{Scheme: "pub_safety", Version: "1.0", Tier: 1, DefaultSource: "data/pub_safety.jsonl"},
			{Scheme: "iptc_mediatopic", Version: "2026-09-30", Tier: 1, DefaultSource: "", Options: map[string]string{"default_filename": "mediatopic.jsonld"}},
			{Scheme: "res_topic", Version: "3.1", Tier: 2},
		},
	}
	pf := &profiles.ProfileFile{
		Profiles: []profiles.Profile{
			{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "topic", Scheme: "pub_topic", SchemeVersion: "1.0", Method: profiles.MethodRetrieveVerify, TopK: 5, MaxPicks: 2, MinConfidence: profiles.Float64Ptr(0.5)},
					{Axis: "secondary_topic", Scheme: "pub_topic", SchemeVersion: "1.0", Method: profiles.MethodRetrieveVerify, TopK: 5, MaxPicks: 1, MinConfidence: profiles.Float64Ptr(0.5)},
					{Axis: "suitability", Scheme: "pub_safety", SchemeVersion: "1.0", Method: profiles.MethodEnum, MaxPicks: 2, MinConfidence: profiles.Float64Ptr(0.5)},
				},
			},
			{
				ID:      "restricted_film",
				Version: "1.0",
				Extends: "base",
				AxesAdd: []profiles.AxisConfig{
					{Axis: "topic", Scheme: "res_topic", SchemeVersion: "3.1", Method: profiles.MethodRetrieveVerify, TopK: 5, MaxPicks: 2, MinConfidence: profiles.Float64Ptr(0.5)},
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

	t.Run("reuses embeddings, caches concepts, isolates Tier 2, handles partial segment errors under concurrency", func(t *testing.T) {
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
		if resolved.ID != "restricted_film" || ap.Method != "hint" || ap.RunID != "run-fixed" {
			t.Errorf("unexpected route/run_id: %s (%s) run_id=%q", resolved.ID, ap.Method, ap.RunID)
		}
		if stats.segments != 12 || stats.failed != 2 || stats.assertions != 10*3 || stats.rejects != 2 {
			t.Errorf("unexpected stats: %+v", stats)
		}
		for k, cnt := range store.conceptLoads {
			if cnt != 1 {
				t.Errorf("conceptLoads[%s] = %d, want 1", k, cnt)
			}
		}
		if emb.calls.Load() != 11 {
			t.Errorf("fallback embed calls = %d, want 11", emb.calls.Load())
		}
		for _, req := range store.vectorReqs {
			if req.Scheme == "res_topic" && req.Dataset != "ontology_restricted" {
				t.Errorf("tier 2 vector search targeted %q, want ontology_restricted", req.Dataset)
			}
		}
		if len(store.commits) != 1 || !store.commits[0].ReplaceRun || store.commits[0].RunID != "run-fixed" {
			t.Errorf("unexpected commit metadata: %+v", store.commits)
		}
		if len(store.profiles) != 1 || len(store.assertions) != 30 || len(store.rejects) != 2 {
			t.Errorf("persisted counts: profiles=%d assertions=%d rejects=%d", len(store.profiles), len(store.assertions), len(store.rejects))
		}
	})

	t.Run("all segments failing verification returns error and persists nothing", func(t *testing.T) {
		tier1PF := &profiles.ProfileFile{
			Profiles: []profiles.Profile{{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "suitability", Scheme: "pub_safety", SchemeVersion: "1.0", Method: profiles.MethodEnum, MaxPicks: 1},
				},
			}},
		}
		store := newFakeGroundingStore()
		store.conceptsByKey["ontology:pub_safety@1.0"] = []ontology.Concept{
			{ConceptID: "s1", PrefLabel: "Safe", Status: ontology.StatusActive},
		}
		ver := &fakeVerifier{
			fn: func(_ context.Context, _, _ string, _ *genai.Schema) (string, error) {
				return "", errors.New("verify unavailable")
			},
		}
		segs := []*model.Segment{
			{SequenceNumber: 1, Start: "00:00:00", End: "00:00:05", Script: "One"},
			{SequenceNumber: 2, Start: "00:00:05", End: "00:00:10", Script: "Two"},
		}
		_, _, _, err := runGrounding(context.Background(), &model.Media{Id: "m1", Segments: segs}, nil, cloud.Ontology{}, cat, tier1PF, groundingOptions{
			store:    store,
			verifier: ver,
			logf:     func(string, ...any) {},
		})
		if err == nil || !strings.Contains(err.Error(), "all 2 segment(s) failed grounding") {
			t.Fatalf("expected all-failed error, got %v", err)
		}
		if len(store.commits) != 0 {
			t.Errorf("expected nothing persisted when all segments fail, got %d commits", len(store.commits))
		}
	})

	t.Run("all segments failing candidate retrieval on every axis returns error and persists nothing", func(t *testing.T) {
		rvPF := &profiles.ProfileFile{
			Profiles: []profiles.Profile{{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "topic", Scheme: "pub_topic", SchemeVersion: "1.0", Method: profiles.MethodRetrieveVerify, TopK: 5, MaxPicks: 1},
				},
			}},
		}
		segs := []*model.Segment{
			{SequenceNumber: 1, Start: "00:00:00", End: "00:00:05", Script: "Space flight"},
			{SequenceNumber: 2, Start: "00:00:05", End: "00:00:10", Script: "Rocket launch"},
		}

		// Case 1: vector search fails on every axis of every segment.
		store := newFakeGroundingStore()
		store.conceptsByKey["ontology:pub_topic@1.0"] = []ontology.Concept{
			{ConceptID: "t1", PrefLabel: "Astronomy", Status: ontology.StatusActive},
		}
		store.segEmbeddings[1] = []float64{0.1, 0.2}
		store.segEmbeddings[2] = []float64{0.3, 0.4}
		store.vectorErr = errors.New("bq vector search down")
		ver := &fakeVerifier{fn: func(_ context.Context, _, _ string, _ *genai.Schema) (string, error) {
			t.Error("verifier must not be called when all axes failed retrieval")
			return "{}", nil
		}}
		_, _, _, err := runGrounding(context.Background(), &model.Media{Id: "m1", Segments: segs}, nil, cloud.Ontology{}, cat, rvPF, groundingOptions{
			store:        store,
			verifier:     ver,
			embeddingCfg: cloud.VertexAiEmbeddingModel{Model: "gemini-embedding-2", OutputDimensionality: 2, MaxRequestsPerMinute: 60000},
			retryPolicy:  cloud.RetryPolicy{MaxAttempts: 1},
			logf:         func(string, ...any) {},
		})
		if err == nil || !strings.Contains(err.Error(), "all 2 segment(s) failed grounding") {
			t.Fatalf("vector-search all-retrieval-failed error = %v", err)
		}
		if len(store.commits) != 0 {
			t.Errorf("expected 0 commits on all-retrieval-failed, got %d", len(store.commits))
		}

		// Case 2: fallback embedding fails on every axis of every segment (and respects per-call timeout).
		store2 := newFakeGroundingStore()
		store2.conceptsByKey["ontology:pub_topic@1.0"] = []ontology.Concept{
			{ConceptID: "t1", PrefLabel: "Astronomy", Status: ontology.StatusActive},
		}
		slowEmb := &fakeFallbackEmbedder{
			fn: func(ctx context.Context) (*genai.EmbedContentResponse, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		start := time.Now()
		_, _, _, err = runGrounding(context.Background(), &model.Media{Id: "m1", Segments: segs[:1]}, nil, cloud.Ontology{}, cat, rvPF, groundingOptions{
			store:            store2,
			verifier:         ver,
			embedder:         slowEmb,
			embeddingCfg:     cloud.VertexAiEmbeddingModel{Model: "gemini-embedding-2", OutputDimensionality: 2, MaxRequestsPerMinute: 60000},
			embedCallTimeout: 40 * time.Millisecond,
			retryPolicy:      cloud.RetryPolicy{MaxAttempts: 1},
			logf:             func(string, ...any) {},
		})
		if err == nil || !strings.Contains(err.Error(), "all 1 segment(s) failed grounding") {
			t.Fatalf("embed-timeout all-retrieval-failed error = %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("fallback embed timeout took %v, expected prompt timeout", elapsed)
		}
		if len(store2.commits) != 0 {
			t.Errorf("expected 0 commits after fallback embed failure, got %d", len(store2.commits))
		}
	})

	t.Run("context cancellation returns ctx.Err and persists nothing", func(t *testing.T) {
		tier1PF := &profiles.ProfileFile{
			Profiles: []profiles.Profile{{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "suitability", Scheme: "pub_safety", SchemeVersion: "1.0", Method: profiles.MethodEnum, MaxPicks: 1},
				},
			}},
		}
		store := newFakeGroundingStore()
		store.conceptsByKey["ontology:pub_safety@1.0"] = []ontology.Concept{
			{ConceptID: "s1", PrefLabel: "Safe", Status: ontology.StatusActive},
		}
		segs := []*model.Segment{
			{SequenceNumber: 1, Start: "00:00:00", End: "00:00:05", Script: "One"},
			{SequenceNumber: 2, Start: "00:00:05", End: "00:00:10", Script: "Two"},
		}

		// Mid-run cancellation during Verify.
		ctx, cancel := context.WithCancel(context.Background())
		ver := &fakeVerifier{
			fn: func(vctx context.Context, _, _ string, _ *genai.Schema) (string, error) {
				cancel()
				return "", vctx.Err()
			},
		}
		_, _, _, err := runGrounding(ctx, &model.Media{Id: "m1", Segments: segs}, nil, cloud.Ontology{Concurrency: 1}, cat, tier1PF, groundingOptions{
			store:    store,
			verifier: ver,
			logf:     func(string, ...any) {},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if len(store.commits) != 0 {
			t.Errorf("expected 0 commits on cancellation, got %d", len(store.commits))
		}
	})

	t.Run("zero active concepts returns clear error naming scheme and fetch/load commands", func(t *testing.T) {
		iptcPF := &profiles.ProfileFile{
			Profiles: []profiles.Profile{{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "topic", Scheme: "iptc_mediatopic", SchemeVersion: "2026-09-30", Method: profiles.MethodRetrieveVerify, TopK: 5, MaxPicks: 1},
				},
			}},
		}
		store := newFakeGroundingStore()
		_, _, _, err := runGrounding(context.Background(), &model.Media{Id: "m1"}, nil, cloud.Ontology{}, cat, iptcPF, groundingOptions{
			store: store,
		})
		if err == nil {
			t.Fatal("expected 0 active concepts error, got nil")
		}
		for _, want := range []string{
			"0 active concepts",
			"iptc_mediatopic@2026-09-30",
			"scripts/fetch_taxonomies.sh",
			"msctl ontology load -scheme=iptc_mediatopic -source=/tmp/taxonomies/tier1/iptc/mediatopic.jsonld",
			"bundled_only",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("0-concepts error missing %q: %v", want, err)
			}
		}
		if len(store.commits) != 0 {
			t.Errorf("expected nothing persisted on empty ontology, got %d commits", len(store.commits))
		}

		// Bundled scheme suggests msctl ontology load without -source.
		bundledPF := &profiles.ProfileFile{
			Profiles: []profiles.Profile{{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "suitability", Scheme: "pub_safety", SchemeVersion: "1.0", Method: profiles.MethodEnum, MaxPicks: 1},
				},
			}},
		}
		_, _, _, err = runGrounding(context.Background(), &model.Media{Id: "m1"}, nil, cloud.Ontology{}, cat, bundledPF, groundingOptions{
			store: store,
		})
		if err == nil || !strings.Contains(err.Error(), "msctl ontology load -scheme=pub_safety") {
			t.Fatalf("expected bundled scheme remediation command, got %v", err)
		}
	})

	t.Run("runtime enum cap rejects more than 500 active concepts", func(t *testing.T) {
		enumPF := &profiles.ProfileFile{
			Profiles: []profiles.Profile{{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "topic", Scheme: "pub_topic", SchemeVersion: "1.0", Method: profiles.MethodEnum, MaxPicks: 1},
				},
			}},
		}
		store := newFakeGroundingStore()
		big := make([]ontology.Concept, profiles.MaxEnumConcepts+1)
		for i := range big {
			big[i] = ontology.Concept{ConceptID: fmt.Sprintf("c%04d", i), PrefLabel: "Label", Status: ontology.StatusActive}
		}
		store.conceptsByKey["ontology:pub_topic@1.0"] = big
		_, _, _, err := runGrounding(context.Background(), &model.Media{Id: "m1"}, nil, cloud.Ontology{}, cat, enumPF, groundingOptions{
			store: store,
		})
		if err == nil || !strings.Contains(err.Error(), "501 active concepts") || !strings.Contains(err.Error(), profiles.MethodRetrieveVerify) {
			t.Fatalf("expected runtime enum cap error, got %v", err)
		}
	})

	t.Run("root matching zero active concepts returns error", func(t *testing.T) {
		tier1PF := &profiles.ProfileFile{
			Profiles: []profiles.Profile{{
				ID:      "base",
				Version: "1.0",
				Axes: []profiles.AxisConfig{
					{Axis: "topic", Scheme: "pub_topic", SchemeVersion: "1.0", Root: "missing_root", Method: profiles.MethodEnum, MaxPicks: 1},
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
		store.commitErr = errors.New("bq write failed")
		_, _, _, err := runGrounding(context.Background(), &model.Media{Id: "m1"}, nil, cloud.Ontology{}, cat, tier1PF, groundingOptions{
			store: store,
		})
		if err == nil || !strings.Contains(err.Error(), "bq write failed") {
			t.Fatalf("expected commit error, got %v", err)
		}
	})

	t.Run("auto run_id sets ReplaceRun false and stamps asset_profile.run_id", func(t *testing.T) {
		tier1PF := &profiles.ProfileFile{Profiles: []profiles.Profile{{ID: "base", Version: "1.0"}}}
		store := newFakeGroundingStore()
		_, ap, _, err := runGrounding(context.Background(), &model.Media{Id: "m1"}, nil, cloud.Ontology{}, cat, tier1PF, groundingOptions{
			store: store,
		})
		if err != nil {
			t.Fatalf("runGrounding error: %v", err)
		}
		if ap.RunID == "" || len(store.commits) != 1 || store.commits[0].ReplaceRun || store.commits[0].RunID != ap.RunID {
			t.Errorf("unexpected auto run_id commit: ap=%+v commits=%+v", ap, store.commits)
		}
	})

	t.Run("equal datasets and invalid verify_thinking_level fail closed", func(t *testing.T) {
		if _, err := normalizeOntologyConfig(cloud.Ontology{Dataset: "same", RestrictedDataset: "same"}, time.Now()); err == nil || !strings.Contains(err.Error(), "must differ") {
			t.Fatalf("expected equal-dataset error, got %v", err)
		}
		if _, err := normalizeOntologyConfig(cloud.Ontology{VerifyThinkingLevel: "turbo"}, time.Now()); err == nil || !strings.Contains(err.Error(), "verify_thinking_level") {
			t.Fatalf("expected invalid verify_thinking_level error, got %v", err)
		}
	})
}

func TestVerifyModelTemperatureThinkingLevelAndTimeout(t *testing.T) {
	origBudget := int32(2048)
	origCfg := &genai.GenerateContentConfig{
		Temperature:      genai.Ptr[float32](0.7),
		ResponseMIMEType: "text/plain",
		ThinkingConfig:   &genai.ThinkingConfig{ThinkingBudget: &origBudget},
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

	vm, name, err := buildVerifyModel(runCfg, "critical-flash", "low")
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
	if vm.GenerativeContentConfig.ThinkingConfig == nil ||
		vm.GenerativeContentConfig.ThinkingConfig.ThinkingLevel != genai.ThinkingLevelLow ||
		vm.GenerativeContentConfig.ThinkingConfig.ThinkingBudget != nil {
		t.Errorf("verify ThinkingConfig = %+v, want ThinkingLevel=LOW and ThinkingBudget=nil", vm.GenerativeContentConfig.ThinkingConfig)
	}
	if vm.RateLimit.Burst() != defaultVerifyRateLimit {
		t.Errorf("verify burst = %d, want %d", vm.RateLimit.Burst(), defaultVerifyRateLimit)
	}
	// Original model config and ThinkingConfig must remain untouched.
	if *origCfg.Temperature != 0.7 || origCfg.ResponseMIMEType != "text/plain" ||
		origCfg.ThinkingConfig.ThinkingBudget == nil || *origCfg.ThinkingConfig.ThinkingBudget != 2048 ||
		origCfg.ThinkingConfig.ThinkingLevel != "" {
		t.Errorf("original GenerateContentConfig was mutated: %+v (thinking=%+v)", origCfg, origCfg.ThinkingConfig)
	}

	// "default" leaves ThinkingConfig untouched.
	vmDef, _, err := buildVerifyModel(runCfg, "critical-flash", "default")
	if err != nil {
		t.Fatalf("buildVerifyModel(default) failed: %v", err)
	}
	if vmDef.GenerativeContentConfig.ThinkingConfig == nil || vmDef.GenerativeContentConfig.ThinkingConfig.ThinkingBudget == nil {
		t.Errorf("expected default thinking_level to keep base ThinkingConfig, got %+v", vmDef.GenerativeContentConfig.ThinkingConfig)
	}

	if _, _, err := buildVerifyModel(runCfg, "critical-flash", "bogus"); err == nil {
		t.Error("expected error for invalid verify_thinking_level")
	}
	if _, _, err := buildVerifyModel(runCfg, "missing", "low"); err == nil {
		t.Error("expected error for missing verify_model")
	}

	// Verify per-call timeout cancels hanging GenerateContent promptly.
	tg := &timeoutContentGenerator{
		inner: fakeContentGenerator{fn: func(ctx context.Context, _, _ string, _ []*genai.Content, _ *genai.Schema) (*genai.GenerateContentResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		timeout: 40 * time.Millisecond,
	}
	start := time.Now()
	_, err = tg.GenerateContent(context.Background(), "", "", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeoutContentGenerator err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("timeoutContentGenerator took %v, expected prompt timeout", elapsed)
	}

	// Verify geminiSegmentVerifier attaches a per-attempt deadline inside GenerateMultiModalResponse.
	sentinel := errors.New("non-retryable probe")
	var gotDeadline bool
	gv := &geminiSegmentVerifier{
		model: fakeContentGenerator{fn: func(ctx context.Context, _, _ string, _ []*genai.Content, _ *genai.Schema) (*genai.GenerateContentResponse, error) {
			dl, ok := ctx.Deadline()
			if ok && time.Until(dl) <= 200*time.Millisecond {
				gotDeadline = true
			}
			return nil, sentinel
		}},
		counters:    &common.GenAICounter{},
		callTimeout: 100 * time.Millisecond,
	}
	_, err = gv.Verify(context.Background(), "sys", "prompt", nil)
	if !errors.Is(err, sentinel) {
		t.Errorf("gv.Verify err = %v, want sentinel", err)
	}
	if !gotDeadline {
		t.Error("expected geminiSegmentVerifier to set per-call deadline on model context")
	}
}

type groundingFakeBQ struct {
	mu             sync.Mutex
	createdTables  []string
	createdExps    []time.Time
	deletedTables  []string
	loadJobs       []groundingFakeLoadJob
	queryJobs      []groundingFakeQueryJob
	syncQueries    []groundingFakeQueryJob
	insertAllCalls int
	failLoadIdx    int // 1-based load index to fail (0 = never)
	jobCounter     int
	jobErrors      map[string]string
	pendingUploads map[string]groundingFakeLoadJob
}

type groundingFakeLoadJob struct {
	DestTable        string
	SourceFormat     string
	WriteDisposition string
	NDJSON           string
}

type groundingFakeQueryJob struct {
	Query  string
	Params map[string]string
}

func newGroundingFakeBQ(t *testing.T) (*groundingFakeBQ, *bigquery.Client, func()) {
	t.Helper()
	fb := &groundingFakeBQ{
		jobErrors:      map[string]string{},
		pendingUploads: map[string]groundingFakeLoadJob{},
	}

	schemas := map[string]string{
		"asset_profile": `{"fields":[
			{"name":"media_id","type":"STRING","mode":"REQUIRED"},
			{"name":"profile_id","type":"STRING","mode":"REQUIRED"},
			{"name":"profile_version","type":"STRING","mode":"NULLABLE"},
			{"name":"method","type":"STRING","mode":"NULLABLE"},
			{"name":"confidence","type":"FLOAT","mode":"NULLABLE"},
			{"name":"evidence","type":"JSON","mode":"NULLABLE"},
			{"name":"candidates","type":"JSON","mode":"NULLABLE"},
			{"name":"overridden_by","type":"STRING","mode":"NULLABLE"},
			{"name":"run_id","type":"STRING","mode":"NULLABLE"},
			{"name":"created_at","type":"TIMESTAMP","mode":"REQUIRED"}
		]}`,
		"segment_concepts": `{"fields":[
			{"name":"media_id","type":"STRING","mode":"REQUIRED"},
			{"name":"sequence_number","type":"INTEGER","mode":"REQUIRED"},
			{"name":"profile_id","type":"STRING","mode":"NULLABLE"},
			{"name":"axis","type":"STRING","mode":"REQUIRED"},
			{"name":"scheme","type":"STRING","mode":"REQUIRED"},
			{"name":"scheme_version","type":"STRING","mode":"REQUIRED"},
			{"name":"concept_id","type":"STRING","mode":"REQUIRED"},
			{"name":"start_tc","type":"STRING","mode":"NULLABLE"},
			{"name":"end_tc","type":"STRING","mode":"NULLABLE"},
			{"name":"confidence","type":"FLOAT","mode":"NULLABLE"},
			{"name":"evidence","type":"JSON","mode":"NULLABLE"},
			{"name":"method","type":"STRING","mode":"NULLABLE"},
			{"name":"model","type":"STRING","mode":"NULLABLE"},
			{"name":"prompt_hash","type":"STRING","mode":"NULLABLE"},
			{"name":"schema_hash","type":"STRING","mode":"NULLABLE"},
			{"name":"run_id","type":"STRING","mode":"NULLABLE"},
			{"name":"created_at","type":"TIMESTAMP","mode":"REQUIRED"}
		]}`,
		"grounding_rejects": `{"fields":[
			{"name":"media_id","type":"STRING","mode":"REQUIRED"},
			{"name":"sequence_number","type":"INTEGER","mode":"NULLABLE"},
			{"name":"axis","type":"STRING","mode":"NULLABLE"},
			{"name":"reason","type":"STRING","mode":"REQUIRED"},
			{"name":"payload","type":"JSON","mode":"NULLABLE"},
			{"name":"run_id","type":"STRING","mode":"NULLABLE"},
			{"name":"created_at","type":"TIMESTAMP","mode":"REQUIRED"}
		]}`,
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path

		if strings.Contains(p, "/insertAll") {
			fb.mu.Lock()
			fb.insertAllCalls++
			fb.mu.Unlock()
			http.Error(w, `{"error":{"code":400,"message":"insertAll must not be used"}}`, http.StatusBadRequest)
			return
		}

		// Sync query endpoint (used by q.Read in VectorSearchConcepts): POST .../queries
		if r.Method == http.MethodPost && strings.HasSuffix(p, "/queries") {
			raw, _ := io.ReadAll(r.Body)
			var qReq struct {
				Query           string `json:"query"`
				QueryParameters []struct {
					Name           string `json:"name"`
					ParameterValue struct {
						Value string `json:"value"`
					} `json:"parameterValue"`
				} `json:"queryParameters"`
			}
			_ = json.Unmarshal(raw, &qReq)
			pMap := make(map[string]string, len(qReq.QueryParameters))
			for _, qp := range qReq.QueryParameters {
				pMap[qp.Name] = qp.ParameterValue.Value
			}
			fb.mu.Lock()
			fb.syncQueries = append(fb.syncQueries, groundingFakeQueryJob{Query: qReq.Query, Params: pMap})
			fb.mu.Unlock()
			_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"test-proj","jobId":"sync-1"},"totalRows":"1","schema":{"fields":[{"name":"concept_id","type":"STRING","mode":"NULLABLE"}]},"rows":[{"f":[{"v":"c1"}]}]}`))
			return
		}

		// Resumable load completion: PUT /upload-session/{id}
		if r.Method == http.MethodPut && strings.HasPrefix(p, "/upload-session/") {
			sid := strings.TrimPrefix(p, "/upload-session/")
			ndjsonRaw, _ := io.ReadAll(r.Body)
			fb.mu.Lock()
			lj := fb.pendingUploads[sid]
			delete(fb.pendingUploads, sid)
			lj.NDJSON = string(ndjsonRaw)
			fb.loadJobs = append(fb.loadJobs, lj)
			fb.jobCounter++
			jobID := fmt.Sprintf("load-%d", fb.jobCounter)
			fail := fb.failLoadIdx > 0 && len(fb.loadJobs) == fb.failLoadIdx
			if fail {
				fb.jobErrors[jobID] = "simulated load failure"
			}
			fb.mu.Unlock()
			if fail {
				_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE","errorResult":{"reason":"invalid","message":"simulated load failure"}}}`, jobID)
				return
			}
			_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE"}}`, jobID)
			return
		}

		// Dataset metadata
		if r.Method == http.MethodGet && strings.Contains(p, "/datasets/") && !strings.Contains(p, "/tables") {
			ds := p[strings.LastIndex(p, "/")+1:]
			_, _ = fmt.Fprintf(w, `{"datasetReference":{"projectId":"test-proj","datasetId":%q},"location":"US"}`, ds)
			return
		}

		// Table metadata
		if r.Method == http.MethodGet && strings.Contains(p, "/tables/") {
			tbl := p[strings.LastIndex(p, "/")+1:]
			sc := schemas[tbl]
			if sc == "" {
				sc = `{"fields":[]}`
			}
			_, _ = fmt.Fprintf(w, `{"tableReference":{"projectId":"test-proj","datasetId":"media_ds","tableId":%q},"schema":%s}`, tbl, sc)
			return
		}

		// Table create
		if r.Method == http.MethodPost && strings.HasSuffix(p, "/tables") {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				TableReference struct {
					TableID string `json:"tableId"`
				} `json:"tableReference"`
				ExpirationTime string `json:"expirationTime"`
			}
			_ = json.Unmarshal(raw, &req)
			var exp time.Time
			if ms, err := strconv.ParseInt(req.ExpirationTime, 10, 64); err == nil {
				exp = time.UnixMilli(ms).UTC()
			}
			fb.mu.Lock()
			fb.createdTables = append(fb.createdTables, req.TableReference.TableID)
			fb.createdExps = append(fb.createdExps, exp)
			fb.mu.Unlock()
			_, _ = w.Write(raw)
			return
		}

		// Table delete
		if r.Method == http.MethodDelete && strings.Contains(p, "/tables/") {
			tbl := p[strings.LastIndex(p, "/")+1:]
			fb.mu.Lock()
			fb.deletedTables = append(fb.deletedTables, tbl)
			fb.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// Load job upload (multipart or resumable)
		if r.Method == http.MethodPost && strings.HasSuffix(p, "/jobs") && r.URL.Query().Get("uploadType") != "" {
			uploadType := r.URL.Query().Get("uploadType")
			mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			var jobMetaRaw, ndjsonRaw []byte
			if err == nil && strings.HasPrefix(mediaType, "multipart/") {
				mr := multipart.NewReader(r.Body, params["boundary"])
				if part1, err := mr.NextPart(); err == nil {
					jobMetaRaw, _ = io.ReadAll(part1)
				}
				if part2, err := mr.NextPart(); err == nil {
					ndjsonRaw, _ = io.ReadAll(part2)
				}
			} else {
				jobMetaRaw, _ = io.ReadAll(r.Body)
			}
			var jobReq struct {
				Configuration struct {
					Load struct {
						SourceFormat     string `json:"sourceFormat"`
						WriteDisposition string `json:"writeDisposition"`
						DestinationTable struct {
							TableID string `json:"tableId"`
						} `json:"destinationTable"`
					} `json:"load"`
				} `json:"configuration"`
			}
			_ = json.Unmarshal(jobMetaRaw, &jobReq)
			lj := groundingFakeLoadJob{
				DestTable:        jobReq.Configuration.Load.DestinationTable.TableID,
				SourceFormat:     jobReq.Configuration.Load.SourceFormat,
				WriteDisposition: jobReq.Configuration.Load.WriteDisposition,
				NDJSON:           string(ndjsonRaw),
			}
			if uploadType == "resumable" {
				fb.mu.Lock()
				fb.jobCounter++
				sid := fmt.Sprintf("sess-%d", fb.jobCounter)
				fb.pendingUploads[sid] = lj
				fb.mu.Unlock()
				w.Header().Set("Location", srv.URL+"/upload-session/"+sid)
				w.WriteHeader(http.StatusOK)
				return
			}
			fb.mu.Lock()
			fb.loadJobs = append(fb.loadJobs, lj)
			fb.jobCounter++
			jobID := fmt.Sprintf("load-%d", fb.jobCounter)
			fail := fb.failLoadIdx > 0 && len(fb.loadJobs) == fb.failLoadIdx
			if fail {
				fb.jobErrors[jobID] = "simulated load failure"
			}
			fb.mu.Unlock()
			if fail {
				_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE","errorResult":{"reason":"invalid","message":"simulated load failure"}}}`, jobID)
				return
			}
			_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE"}}`, jobID)
			return
		}

		// Query job (used by RunBQTransaction)
		if r.Method == http.MethodPost && strings.HasSuffix(p, "/jobs") {
			raw, _ := io.ReadAll(r.Body)
			var jobReq struct {
				Configuration struct {
					Query struct {
						Query           string `json:"query"`
						QueryParameters []struct {
							Name           string `json:"name"`
							ParameterValue struct {
								Value string `json:"value"`
							} `json:"parameterValue"`
						} `json:"queryParameters"`
					} `json:"query"`
				} `json:"configuration"`
			}
			_ = json.Unmarshal(raw, &jobReq)
			pMap := make(map[string]string, len(jobReq.Configuration.Query.QueryParameters))
			for _, qp := range jobReq.Configuration.Query.QueryParameters {
				pMap[qp.Name] = qp.ParameterValue.Value
			}
			fb.mu.Lock()
			fb.jobCounter++
			jobID := fmt.Sprintf("query-%d", fb.jobCounter)
			fb.queryJobs = append(fb.queryJobs, groundingFakeQueryJob{
				Query:  jobReq.Configuration.Query.Query,
				Params: pMap,
			})
			fb.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE"}}`, jobID)
			return
		}

		// Job poll
		if r.Method == http.MethodGet && strings.Contains(p, "/jobs/") {
			jobID := p[strings.LastIndex(p, "/")+1:]
			fb.mu.Lock()
			errMsg := fb.jobErrors[jobID]
			fb.mu.Unlock()
			if errMsg != "" {
				_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE","errorResult":{"reason":"invalid","message":%q}}}`, jobID, errMsg)
				return
			}
			_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE"}}`, jobID)
			return
		}

		http.Error(w, "unexpected request: "+r.Method+" "+p, http.StatusNotFound)
	}))

	client, err := bigquery.NewClient(context.Background(), "test-proj",
		option.WithEndpoint(srv.URL),
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
	)
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	return fb, client, func() {
		client.Close()
		srv.Close()
	}
}

func TestBQGroundingStoreCommitAndVectorSearch(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sampleAP := ontology.AssetProfile{
		MediaID:        "m1",
		ProfileID:      "film",
		ProfileVersion: "1.0",
		Method:         "category_map",
		Confidence:     0.8,
		Evidence:       bigquery.NullJSON{JSONVal: `{"category":"movie"}`, Valid: true},
		RunID:          "run-auto",
		CreatedAt:      now,
	}
	sampleSC := []ontology.SegmentConcept{{
		MediaID:        "m1",
		SequenceNumber: 1,
		ProfileID:      "film",
		Axis:           "topic",
		Scheme:         "pub",
		SchemeVersion:  "1.0",
		ConceptID:      "c1",
		Confidence:     0.9,
		Evidence:       bigquery.NullJSON{JSONVal: `{"snippet":"space"}`, Valid: true},
		RunID:          "run-auto",
		CreatedAt:      now,
	}}
	sampleGR := []ontology.GroundingReject{{
		MediaID:        "m1",
		SequenceNumber: 2,
		Axis:           "topic",
		Reason:         rejectReasonBelowConfidence,
		Payload:        bigquery.NullJSON{JSONVal: `{"confidence":0.2}`, Valid: true},
		RunID:          "run-auto",
		CreatedAt:      now,
	}}

	t.Run("auto run_id stages NDJSON load jobs and commits atomically without DELETE", func(t *testing.T) {
		fb, client, cleanup := newGroundingFakeBQ(t)
		defer cleanup()
		store := &bqGroundingStore{
			client:                client,
			mediaDataset:          "media_ds",
			assetProfileTable:     "asset_profile",
			segmentConceptsTable:  "segment_concepts",
			groundingRejectsTable: "grounding_rejects",
		}
		if err := store.CommitGroundingRun(context.Background(), groundingCommitRequest{
			MediaID:      "m1",
			RunID:        "run-auto",
			ReplaceRun:   false,
			AssetProfile: sampleAP,
			Assertions:   sampleSC,
			Rejects:      sampleGR,
		}); err != nil {
			t.Fatalf("CommitGroundingRun failed: %v", err)
		}
		if fb.insertAllCalls != 0 {
			t.Errorf("insertAllCalls = %d, want 0", fb.insertAllCalls)
		}
		if len(fb.createdTables) != 3 || len(fb.deletedTables) != 3 || len(fb.loadJobs) != 3 {
			t.Fatalf("created=%d deleted=%d loads=%d, want 3 each", len(fb.createdTables), len(fb.deletedTables), len(fb.loadJobs))
		}
		for i, tbl := range fb.createdTables {
			if !strings.HasPrefix(tbl, groundingStagePrefix+"_") {
				t.Errorf("staging table %q missing prefix %q", tbl, groundingStagePrefix+"_")
			}
			ttl := time.Until(fb.createdExps[i])
			if ttl < 55*time.Minute || ttl > 65*time.Minute {
				t.Errorf("staging table %q TTL = %v, want ~1h", tbl, ttl)
			}
		}
		// Verify NDJSON encodes JSON columns as native JSON objects and includes run_id on asset_profile.
		var apRow map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(fb.loadJobs[0].NDJSON)), &apRow); err != nil {
			t.Fatalf("asset_profile NDJSON invalid: %v (%s)", err, fb.loadJobs[0].NDJSON)
		}
		if apRow["run_id"] != "run-auto" {
			t.Errorf("asset_profile NDJSON run_id = %v, want run-auto", apRow["run_id"])
		}
		if _, isObj := apRow["evidence"].(map[string]any); !isObj {
			t.Errorf("asset_profile evidence should be native JSON object, got %T (%v)", apRow["evidence"], apRow["evidence"])
		}
		if len(fb.queryJobs) != 1 {
			t.Fatalf("len(queryJobs) = %d, want 1", len(fb.queryJobs))
		}
		q := fb.queryJobs[0].Query
		if !strings.Contains(q, "BEGIN TRANSACTION;") || !strings.Contains(q, "COMMIT TRANSACTION;") {
			t.Errorf("expected transaction wrapper in query:\n%s", q)
		}
		if strings.Contains(q, "DELETE FROM") {
			t.Errorf("auto run_id commit must not DELETE:\n%s", q)
		}
		for _, want := range []string{"`test-proj.media_ds.asset_profile`", "`test-proj.media_ds.segment_concepts`", "`test-proj.media_ds.grounding_rejects`"} {
			if !strings.Contains(q, "INSERT INTO "+want) {
				t.Errorf("transaction missing INSERT INTO %s:\n%s", want, q)
			}
		}
	})

	t.Run("fixed run_id deletes prior rows in the same transaction", func(t *testing.T) {
		fb, client, cleanup := newGroundingFakeBQ(t)
		defer cleanup()
		store := &bqGroundingStore{
			client:                client,
			mediaDataset:          "media_ds",
			assetProfileTable:     "asset_profile",
			segmentConceptsTable:  "segment_concepts",
			groundingRejectsTable: "grounding_rejects",
		}
		apFixed := sampleAP
		apFixed.RunID = "run-fixed"
		if err := store.CommitGroundingRun(context.Background(), groundingCommitRequest{
			MediaID:      "m1",
			RunID:        "run-fixed",
			ReplaceRun:   true,
			AssetProfile: apFixed,
		}); err != nil {
			t.Fatalf("CommitGroundingRun(fixed, 0 assertions) failed: %v", err)
		}
		// Only asset_profile is staged for a 0-assertion run.
		if len(fb.createdTables) != 1 || len(fb.deletedTables) != 1 || len(fb.loadJobs) != 1 {
			t.Fatalf("0-assertion run: created=%d deleted=%d loads=%d, want 1 each", len(fb.createdTables), len(fb.deletedTables), len(fb.loadJobs))
		}
		if len(fb.queryJobs) != 1 {
			t.Fatalf("len(queryJobs) = %d, want 1", len(fb.queryJobs))
		}
		qj := fb.queryJobs[0]
		for _, tbl := range []string{"asset_profile", "segment_concepts", "grounding_rejects"} {
			wantDel := fmt.Sprintf("DELETE FROM `test-proj.media_ds.%s` WHERE media_id = @media_id AND run_id = @run_id;", tbl)
			if !strings.Contains(qj.Query, wantDel) {
				t.Errorf("transaction missing %q:\n%s", wantDel, qj.Query)
			}
		}
		if qj.Params["media_id"] != "m1" || qj.Params["run_id"] != "run-fixed" {
			t.Errorf("transaction params = %+v, want media_id=m1 run_id=run-fixed", qj.Params)
		}
	})

	t.Run("staging load failure aborts before transaction and cleans up staging tables", func(t *testing.T) {
		fb, client, cleanup := newGroundingFakeBQ(t)
		defer cleanup()
		fb.failLoadIdx = 2 // fail on segment_concepts load after asset_profile staged
		store := &bqGroundingStore{
			client:                client,
			mediaDataset:          "media_ds",
			assetProfileTable:     "asset_profile",
			segmentConceptsTable:  "segment_concepts",
			groundingRejectsTable: "grounding_rejects",
		}
		err := store.CommitGroundingRun(context.Background(), groundingCommitRequest{
			MediaID:      "m1",
			RunID:        "run-auto",
			AssetProfile: sampleAP,
			Assertions:   sampleSC,
		})
		if err == nil || !strings.Contains(err.Error(), "simulated load failure") {
			t.Fatalf("expected simulated load failure, got %v", err)
		}
		if len(fb.queryJobs) != 0 {
			t.Errorf("expected 0 transaction queries after staging failure, got %d", len(fb.queryJobs))
		}
		if len(fb.createdTables) != 2 || len(fb.deletedTables) != 2 {
			t.Errorf("expected both staging tables cleaned up: created=%v deleted=%v", fb.createdTables, fb.deletedTables)
		}
	})

	t.Run("VectorSearchConcepts with root filters by subtree_ids only without redundant path check", func(t *testing.T) {
		fb, client, cleanup := newGroundingFakeBQ(t)
		defer cleanup()
		store := &bqGroundingStore{client: client}
		ids, err := store.VectorSearchConcepts(context.Background(), conceptSearchRequest{
			Dataset:       "ontology",
			Scheme:        "iptc_mediatopic",
			SchemeVersion: "2026-09-30",
			ModelName:     "gemini-embedding-2",
			Dims:          2,
			Vector:        []float64{0.1, 0.2},
			Root:          "medtop:15000000",
			SubtreeIDs:    []string{"medtop:15000000", "medtop:20000822"},
			TopK:          10,
		})
		if err != nil {
			t.Fatalf("VectorSearchConcepts failed: %v", err)
		}
		if !reflect.DeepEqual(ids, []string{"c1"}) {
			t.Errorf("ids = %v, want [c1]", ids)
		}
		if len(fb.syncQueries) != 1 {
			t.Fatalf("len(syncQueries) = %d, want 1", len(fb.syncQueries))
		}
		q := fb.syncQueries[0]
		if !strings.Contains(q.Query, "concept_id IN UNNEST(@subtree_ids)") {
			t.Errorf("query missing subtree_ids filter:\n%s", q.Query)
		}
		if strings.Contains(q.Query, "@root") || strings.Contains(q.Query, "UNNEST(path)") {
			t.Errorf("query should not contain redundant @root / UNNEST(path) predicate:\n%s", q.Query)
		}
		if _, hasRoot := q.Params["root"]; hasRoot {
			t.Errorf("unexpected @root query parameter: %+v", q.Params)
		}
	})
}
