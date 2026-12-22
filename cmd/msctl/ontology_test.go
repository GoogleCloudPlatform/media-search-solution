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
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
	"golang.org/x/time/rate"
	"google.golang.org/genai"
)

type fakeStore struct {
	existing map[string]bool
	partial  map[string]int64
	concepts map[string][]ontology.Concept
	mappings map[string][]ontology.Mapping
	manifest map[string][]ontology.ManifestRecord
	deleted  []string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		existing: map[string]bool{},
		partial:  map[string]int64{},
		concepts: map[string][]ontology.Concept{},
		mappings: map[string][]ontology.Mapping{},
		manifest: map[string][]ontology.ManifestRecord{},
	}
}

func (f *fakeStore) ManifestExists(_ context.Context, dataset, scheme, version string) (bool, error) {
	return f.existing[dataset+":"+scheme+"@"+version], nil
}

func (f *fakeStore) CountSchemeVersionRows(_ context.Context, dataset, scheme, mappingFromScheme, version string) (int64, error) {
	n := f.partial[dataset+":"+scheme+"@"+version]
	for _, c := range f.concepts[dataset] {
		if c.Scheme == scheme && c.SchemeVersion == version {
			n++
		}
	}
	for _, m := range f.mappings[dataset] {
		if m.FromScheme == mappingFromScheme && m.FromVersion == version {
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) DeleteSchemeVersion(_ context.Context, dataset, scheme, mappingFromScheme, version string) error {
	f.deleted = append(f.deleted, dataset+":"+scheme+"/"+mappingFromScheme+"@"+version)
	delete(f.existing, dataset+":"+scheme+"@"+version)
	delete(f.partial, dataset+":"+scheme+"@"+version)
	var keptC []ontology.Concept
	for _, c := range f.concepts[dataset] {
		if c.Scheme != scheme || c.SchemeVersion != version {
			keptC = append(keptC, c)
		}
	}
	f.concepts[dataset] = keptC
	var keptM []ontology.Mapping
	for _, m := range f.mappings[dataset] {
		if m.FromScheme != mappingFromScheme || m.FromVersion != version {
			keptM = append(keptM, m)
		}
	}
	f.mappings[dataset] = keptM
	return nil
}

func (f *fakeStore) InsertConcepts(_ context.Context, dataset string, rows []ontology.Concept) error {
	f.concepts[dataset] = append(f.concepts[dataset], rows...)
	return nil
}

func (f *fakeStore) InsertMappings(_ context.Context, dataset string, rows []ontology.Mapping) error {
	f.mappings[dataset] = append(f.mappings[dataset], rows...)
	return nil
}

func (f *fakeStore) InsertManifest(_ context.Context, dataset string, rec ontology.ManifestRecord) error {
	f.manifest[dataset] = append(f.manifest[dataset], rec)
	f.existing[dataset+":"+rec.Scheme+"@"+rec.SchemeVersion] = true
	return nil
}

func (f *fakeStore) Close() error { return nil }

type fakeEmbedder struct {
	calls int
	vec   []float64
}

func (e *fakeEmbedder) Embed(_ context.Context, _ string) ([]float64, error) {
	e.calls++
	return append([]float64(nil), e.vec...), nil
}

func findCatalogPath(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		cand := filepath.Join(dir, "configs", "ontologies", "catalog.toml")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate configs/ontologies/catalog.toml")
		}
		dir = parent
	}
}

func TestValidateBundledSchemes(t *testing.T) {
	catPath := findCatalogPath(t)
	var out, errBuf bytes.Buffer
	err := runCLI(context.Background(), []string{
		"ontology", "validate", "-catalog=" + catPath, "-scheme=all",
	}, &out, &errBuf, defaultDeps())
	if err != nil {
		t.Fatalf("validate failed: %v\nstderr: %s", err, errBuf.String())
	}
	for _, want := range []string{"brand_safety_matrix@1.0", "km_trailer@1.0", "km_episodic@1.0", "movielabs_creative_vocabulary@1.0"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout missing %s:\n%s", want, out.String())
		}
	}
}

func TestTier2GuardsAndRouting(t *testing.T) {
	dir := t.TempDir()
	catFile := filepath.Join(dir, "catalog.toml")
	t1File := filepath.Join(dir, "t1.jsonl")
	t2File := filepath.Join(dir, "t2.tsv")

	if err := os.WriteFile(catFile, []byte(`
[[schemes]]
scheme = "pub_vocab"
version = "1.0"
tier = 1
loader = "jsonl"
default_source = "t1.jsonl"
redistributable = true

[[schemes]]
scheme = "res_vocab"
version = "2.0"
tier = 2
loader = "iab_tsv"
redistributable = false
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(t1File, []byte(
		`{"concept_id":"a","pref_label":"Alpha","definition":"Active."}`+"\n"+
			`{"concept_id":"b","pref_label":"Beta","status":"deprecated"}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(t2File, []byte("Unique ID\tParent\tName\tTier 1\n1\t\tRestricted Root\tRestricted Root\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Refuses equal datasets.
	var out, errBuf bytes.Buffer
	err := runCLI(context.Background(), []string{
		"ontology", "load", "-catalog=" + catFile, "-scheme=pub_vocab",
		"-dataset=same", "-restricted-dataset=same", "-dry-run",
	}, &out, &errBuf, defaultDeps())
	if err == nil || !strings.Contains(err.Error(), "must differ") {
		t.Fatalf("expected equal-dataset error, got %v", err)
	}

	// Refuses Tier 2 without -include-tier2 even on -dry-run.
	err = runCLI(context.Background(), []string{
		"ontology", "load", "-catalog=" + catFile, "-scheme=res_vocab", "-source=" + t2File, "-dry-run",
	}, &out, &errBuf, defaultDeps())
	if err == nil || !strings.Contains(err.Error(), "tier 2") {
		t.Fatalf("expected tier 2 guard error, got %v", err)
	}

	// Routes Tier 1 -> ontology and Tier 2 -> ontology_restricted.
	store := newFakeStore()
	emb := &fakeEmbedder{vec: []float64{0.1, 0.2}}
	deps := cliDeps{
		now: func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) },
		newStore: func(context.Context, string) (ontologyStore, error) {
			return store, nil
		},
		newEmbedder: func(context.Context, string, string, string, int, int) (textEmbedder, error) {
			return emb, nil
		},
	}

	if err := runCLI(context.Background(), []string{
		"ontology", "load", "-catalog=" + catFile, "-scheme=pub_vocab", "-project=p", "-dims=2",
	}, &out, &errBuf, deps); err != nil {
		t.Fatalf("tier 1 load failed: %v", err)
	}
	if len(store.concepts["ontology"]) != 2 || len(store.concepts["ontology_restricted"]) != 0 {
		t.Fatalf("unexpected tier 1 placement: %+v", store.concepts)
	}
	// Only active concept should be embedded.
	if emb.calls != 1 {
		t.Errorf("embed calls = %d, want 1 (deprecated skipped)", emb.calls)
	}

	// Repeated load without -replace aborts.
	err = runCLI(context.Background(), []string{
		"ontology", "load", "-catalog=" + catFile, "-scheme=pub_vocab", "-project=p", "-skip-embed",
	}, &out, &errBuf, deps)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected duplicate load error, got %v", err)
	}

	// Repeated load with -replace deletes first and inserts cleanly.
	if err := runCLI(context.Background(), []string{
		"ontology", "load", "-catalog=" + catFile, "-scheme=pub_vocab", "-project=p", "-skip-embed", "-replace",
	}, &out, &errBuf, deps); err != nil {
		t.Fatalf("replace load failed: %v", err)
	}
	if len(store.deleted) != 1 || store.deleted[0] != "ontology:pub_vocab/pub_vocab@1.0" {
		t.Errorf("deleted = %v", store.deleted)
	}

	// Tier 2 with -include-tier2 routes strictly to restricted dataset.
	if err := runCLI(context.Background(), []string{
		"ontology", "load", "-catalog=" + catFile, "-scheme=res_vocab", "-source=" + t2File,
		"-project=p", "-skip-embed", "-include-tier2",
	}, &out, &errBuf, deps); err != nil {
		t.Fatalf("tier 2 load failed: %v", err)
	}
	if len(store.concepts["ontology_restricted"]) != 1 {
		t.Fatalf("expected tier 2 row in ontology_restricted, got %d", len(store.concepts["ontology_restricted"]))
	}
	for _, c := range store.concepts["ontology"] {
		if c.Scheme == "res_vocab" {
			t.Fatal("tier 2 concept leaked into ontology dataset")
		}
	}
}

func TestDryRunAndGCSSource(t *testing.T) {
	dir := t.TempDir()
	catFile := filepath.Join(dir, "catalog.toml")
	if err := os.WriteFile(catFile, []byte(`
[[schemes]]
scheme = "remote_vocab"
version = "1.0"
tier = 1
loader = "jsonl"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	calledGCS := ""
	deps := cliDeps{
		now: func() time.Time { return time.Unix(0, 0).UTC() },
		newStore: func(context.Context, string) (ontologyStore, error) {
			t.Fatal("dry-run must not open BigQuery store")
			return nil, nil
		},
		newEmbedder: func(context.Context, string, string, string, int, int) (textEmbedder, error) {
			t.Fatal("dry-run must not open embedder")
			return nil, nil
		},
		loadGCS: func(_ context.Context, m ontology.SchemeManifest, uri string, _ ontology.LoadOptions) (*ontology.LoadResult, string, error) {
			calledGCS = uri
			return &ontology.LoadResult{
				Concepts: []ontology.Concept{{
					Scheme: m.Scheme, SchemeVersion: m.Version, ConceptID: "r1", PrefLabel: "Remote", Tier: 1, Status: ontology.StatusActive,
				}},
			}, strings.Repeat("a", 64), nil
		},
	}
	var out, errBuf bytes.Buffer
	if err := runCLI(context.Background(), []string{
		"ontology", "load", "-catalog=" + catFile, "-scheme=remote_vocab",
		"-source=gs://example-bucket/path/remote.jsonl", "-dry-run",
	}, &out, &errBuf, deps); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if calledGCS != "gs://example-bucket/path/remote.jsonl" {
		t.Errorf("calledGCS = %q", calledGCS)
	}
	if !strings.Contains(out.String(), "DRY-RUN remote_vocab@1.0 -> ontology") {
		t.Errorf("unexpected stdout: %s", out.String())
	}
}

func TestEBUSchemesRequireTier2OptIn(t *testing.T) {
	catPath := filepath.Join("..", "..", "configs", "ontologies", "catalog.toml")
	cat, err := ontology.LoadCatalog(catPath)
	if err != nil {
		t.Fatalf("LoadCatalog(%q) failed: %v", catPath, err)
	}
	ebuSchemes := []string{"ebu_content_genre", "ebu_role_code", "ebu_intended_audience"}

	// -scheme=all without -include-tier2 excludes all three EBU schemes.
	selected, err := selectSchemes(cat, "all", false, true)
	if err != nil {
		t.Fatalf("selectSchemes(all, false) failed: %v", err)
	}
	selectedSet := make(map[string]bool, len(selected))
	for _, m := range selected {
		selectedSet[m.Scheme] = true
	}
	for _, name := range ebuSchemes {
		if selectedSet[name] {
			t.Errorf("scheme %q included in -scheme=all without -include-tier2", name)
		}
		if _, err := selectSchemes(cat, name, false, true); err == nil || !strings.Contains(err.Error(), "tier 2") {
			t.Errorf("selectSchemes(%q, false, true) error = %v, want tier 2 guard error", name, err)
		}
		got, err := selectSchemes(cat, name, true, true)
		if err != nil || len(got) != 1 || got[0].Tier != 2 {
			t.Errorf("selectSchemes(%q, true, true) = (%+v, %v), want 1 tier-2 entry", name, got, err)
		}
	}
}

func TestVertexEmbedderEmptyValuesReturnsErrEmptyResponse(t *testing.T) {
	cases := []struct {
		name string
		resp *genai.EmbedContentResponse
	}{
		{"nil response", nil},
		{"no embeddings", &genai.EmbedContentResponse{}},
		{"nil embedding entry", &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{nil}}},
		{"empty values slice", &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: []float32{}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			emb := &vertexEmbedder{
				model:   "gemini-embedding-2",
				dims:    0,
				limiter: rate.NewLimiter(rate.Inf, 1),
				retry:   cloud.RetryPolicy{MaxAttempts: 1},
				embedFn: func(context.Context, string, []*genai.Content, *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
					return tc.resp, nil
				},
			}
			_, err := emb.Embed(context.Background(), "hello")
			if !errors.Is(err, cloud.ErrEmptyResponse) {
				t.Errorf("Embed() error = %v, want ErrEmptyResponse", err)
			}
		})
	}
}

func TestOntologyLoadRejectsPartialRowsWithoutManifest(t *testing.T) {
	dir := t.TempDir()
	dataFile := filepath.Join(dir, "vocab.jsonl")
	if err := os.WriteFile(dataFile, []byte(`{"concept_id":"c1","pref_label":"One"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	catFile := filepath.Join(dir, "catalog.toml")
	if err := os.WriteFile(catFile, []byte(`
[[schemes]]
scheme = "pub_vocab"
version = "1.0"
tier = 1
loader = "jsonl"
default_source = "vocab.jsonl"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	store := newFakeStore()
	// Simulate partial concepts left by an earlier failed load with no manifest row.
	store.partial["ontology:pub_vocab@1.0"] = 3
	emb := &fakeEmbedder{vec: []float64{0.1, 0.2}}
	deps := cliDeps{
		now:         func() time.Time { return time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC) },
		newStore:    func(context.Context, string) (ontologyStore, error) { return store, nil },
		newEmbedder: func(context.Context, string, string, string, int, int) (textEmbedder, error) { return emb, nil },
	}

	var out, errBuf bytes.Buffer
	err := runCLI(context.Background(), []string{
		"ontology", "load", "-catalog=" + catFile, "-scheme=pub_vocab", "-project=p", "-dims=2",
	}, &out, &errBuf, deps)
	if err == nil || !strings.Contains(err.Error(), "without a manifest") || !strings.Contains(err.Error(), "-replace") {
		t.Fatalf("expected partial-rows error mentioning -replace, got %v", err)
	}
	if emb.calls != 0 || len(store.concepts["ontology"]) != 0 {
		t.Errorf("expected fail-fast before embedding/inserting; emb.calls=%d concepts=%d", emb.calls, len(store.concepts["ontology"]))
	}

	// Passing -replace deletes the orphaned rows and succeeds.
	if err := runCLI(context.Background(), []string{
		"ontology", "load", "-catalog=" + catFile, "-scheme=pub_vocab", "-project=p", "-dims=2", "-replace",
	}, &out, &errBuf, deps); err != nil {
		t.Fatalf("expected -replace load to succeed, got %v", err)
	}
	if len(store.deleted) != 1 || len(store.concepts["ontology"]) != 1 || len(store.manifest["ontology"]) != 1 {
		t.Errorf("unexpected state after -replace: deleted=%v concepts=%d manifests=%d",
			store.deleted, len(store.concepts["ontology"]), len(store.manifest["ontology"]))
	}
}
