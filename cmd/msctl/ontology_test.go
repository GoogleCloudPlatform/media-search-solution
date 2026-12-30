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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
	"golang.org/x/time/rate"
	"google.golang.org/api/option"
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

func (f *fakeStore) CommitSchemeVersion(_ context.Context, req commitRequest) error {
	if req.Replace {
		f.deleted = append(f.deleted, req.Dataset+":"+req.Scheme+"/"+req.MappingFromScheme+"@"+req.Version)
		delete(f.existing, req.Dataset+":"+req.Scheme+"@"+req.Version)
		delete(f.partial, req.Dataset+":"+req.Scheme+"@"+req.Version)
		var keptC []ontology.Concept
		for _, c := range f.concepts[req.Dataset] {
			if c.Scheme != req.Scheme || c.SchemeVersion != req.Version {
				keptC = append(keptC, c)
			}
		}
		f.concepts[req.Dataset] = keptC
		var keptM []ontology.Mapping
		for _, m := range f.mappings[req.Dataset] {
			if m.FromScheme != req.MappingFromScheme || m.FromVersion != req.Version {
				keptM = append(keptM, m)
			}
		}
		f.mappings[req.Dataset] = keptM
	}
	f.concepts[req.Dataset] = append(f.concepts[req.Dataset], req.Concepts...)
	f.mappings[req.Dataset] = append(f.mappings[req.Dataset], req.Mappings...)
	f.manifest[req.Dataset] = append(f.manifest[req.Dataset], req.Manifest)
	f.existing[req.Dataset+":"+req.Manifest.Scheme+"@"+req.Manifest.SchemeVersion] = true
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
					Scheme: m.Scheme, SchemeVersion: m.Version, ConceptID: "r1", PrefLabel: "Remote", Depth: 1, Status: ontology.StatusActive,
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

func TestSourceFlagRejectedForMultipleOrAllSchemes(t *testing.T) {
	catPath := findCatalogPath(t)
	tmpSrc := filepath.Join(t.TempDir(), "custom.jsonl")
	if err := os.WriteFile(tmpSrc, []byte(`{"concept_id":"c1","pref_label":"One"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := [][]string{
		{"ontology", "load", "-catalog=" + catPath, "-scheme=all", "-source=" + tmpSrc, "-dry-run"},
		{"ontology", "load", "-catalog=" + catPath, "-scheme=km_trailer,km_episodic", "-source=" + tmpSrc, "-dry-run"},
		{"ontology", "validate", "-catalog=" + catPath, "-scheme=all", "-source=" + tmpSrc},
		{"ontology", "validate", "-catalog=" + catPath, "-scheme=km_trailer,km_episodic", "-source=" + tmpSrc},
	}
	for _, args := range cases {
		var out, errBuf bytes.Buffer
		err := runCLI(context.Background(), args, &out, &errBuf, defaultDeps())
		if err == nil || !strings.Contains(err.Error(), "-source can only be used when selecting a single scheme") {
			t.Errorf("runCLI(%v) err = %v, want single-scheme -source error", args, err)
		}
	}
}

func TestLoadDefaultRPMAndEmbedTimeout(t *testing.T) {
	catPath := findCatalogPath(t)
	gotRPM := 0
	store := newFakeStore()
	deps := cliDeps{
		now:      func() time.Time { return time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC) },
		newStore: func(context.Context, string) (ontologyStore, error) { return store, nil },
		newEmbedder: func(_ context.Context, _, _, _ string, _, rpm int) (textEmbedder, error) {
			gotRPM = rpm
			return &fakeEmbedder{vec: []float64{0.1, 0.2}}, nil
		},
	}
	var out, errBuf bytes.Buffer
	if err := runCLI(context.Background(), []string{
		"ontology", "load", "-catalog=" + catPath, "-scheme=km_trailer", "-project=p", "-dims=2",
	}, &out, &errBuf, deps); err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if gotRPM != 300 {
		t.Errorf("default -rpm = %d, want 300", gotRPM)
	}

	// Verify per-call timeout bounds hanging EmbedContent calls.
	emb := &vertexEmbedder{
		model:       "gemini-embedding-2",
		dims:        2,
		limiter:     rate.NewLimiter(rate.Inf, 1),
		retry:       cloud.RetryPolicy{MaxAttempts: 1},
		callTimeout: 40 * time.Millisecond,
		embedFn: func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	start := time.Now()
	_, err := emb.Embed(context.Background(), "hello")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Embed() error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Embed() took %v, expected prompt timeout", elapsed)
	}
}

type fakeBQServer struct {
	mu             sync.Mutex
	createdTables  []fakeBQTableCreate
	deletedTables  []string
	loadJobs       []fakeBQLoadJob
	queryJobs      []fakeBQQueryJob
	insertAllCalls int
	failNextLoad   bool
	jobCounter     int
	jobErrors      map[string]string
	pendingUploads map[string]fakeBQLoadJob
}

type fakeBQTableCreate struct {
	TableID        string
	ExpirationTime time.Time
	FieldCount     int
}

type fakeBQLoadJob struct {
	DestTable        string
	SourceFormat     string
	WriteDisposition string
	NDJSON           string
}

type fakeBQQueryJob struct {
	Query      string
	ParamNames map[string]string
}

func newFakeBQServer(t *testing.T) (*fakeBQServer, *bigquery.Client, func()) {
	t.Helper()
	fb := &fakeBQServer{
		jobErrors:      map[string]string{},
		pendingUploads: map[string]fakeBQLoadJob{},
	}

	tableSchemas := map[string]string{
		"concepts": `{"fields":[
			{"name":"scheme","type":"STRING","mode":"REQUIRED"},
			{"name":"scheme_version","type":"STRING","mode":"REQUIRED"},
			{"name":"concept_id","type":"STRING","mode":"REQUIRED"},
			{"name":"pref_label","type":"STRING","mode":"NULLABLE"},
			{"name":"alt_labels","type":"STRING","mode":"REPEATED"},
			{"name":"definition","type":"STRING","mode":"NULLABLE"},
			{"name":"broader","type":"STRING","mode":"REPEATED"},
			{"name":"path","type":"STRING","mode":"REPEATED"},
			{"name":"depth","type":"INTEGER","mode":"NULLABLE"},
			{"name":"status","type":"STRING","mode":"NULLABLE"},
			{"name":"replaced_by","type":"STRING","mode":"NULLABLE"},
			{"name":"flags","type":"STRING","mode":"REPEATED"},
			{"name":"attributes","type":"JSON","mode":"NULLABLE"},
			{"name":"embedding","type":"FLOAT","mode":"REPEATED"},
			{"name":"embedding_model","type":"STRING","mode":"NULLABLE"},
			{"name":"loaded_at","type":"TIMESTAMP","mode":"NULLABLE"}
		]}`,
		"mappings": `{"fields":[
			{"name":"from_scheme","type":"STRING","mode":"REQUIRED"},
			{"name":"from_version","type":"STRING","mode":"REQUIRED"},
			{"name":"from_id","type":"STRING","mode":"REQUIRED"},
			{"name":"relation","type":"STRING","mode":"REQUIRED"},
			{"name":"to_scheme","type":"STRING","mode":"REQUIRED"},
			{"name":"to_version","type":"STRING","mode":"NULLABLE"},
			{"name":"to_id","type":"STRING","mode":"REQUIRED"},
			{"name":"provenance","type":"STRING","mode":"NULLABLE"},
			{"name":"approved_by","type":"STRING","mode":"NULLABLE"}
		]}`,
		"manifests": `{"fields":[
			{"name":"scheme","type":"STRING","mode":"REQUIRED"},
			{"name":"scheme_version","type":"STRING","mode":"REQUIRED"},
			{"name":"tier","type":"INTEGER","mode":"REQUIRED"},
			{"name":"loader","type":"STRING","mode":"REQUIRED"},
			{"name":"publisher","type":"STRING","mode":"NULLABLE"},
			{"name":"source_url","type":"STRING","mode":"NULLABLE"},
			{"name":"source_path","type":"STRING","mode":"NULLABLE"},
			{"name":"license","type":"STRING","mode":"NULLABLE"},
			{"name":"redistributable","type":"BOOLEAN","mode":"NULLABLE"},
			{"name":"sha256","type":"STRING","mode":"REQUIRED"},
			{"name":"concept_count","type":"INTEGER","mode":"REQUIRED"},
			{"name":"active_count","type":"INTEGER","mode":"REQUIRED"},
			{"name":"mapping_count","type":"INTEGER","mode":"REQUIRED"},
			{"name":"skipped_count","type":"INTEGER","mode":"REQUIRED"},
			{"name":"warning_count","type":"INTEGER","mode":"REQUIRED"},
			{"name":"embedding_model","type":"STRING","mode":"NULLABLE"},
			{"name":"loaded_at","type":"TIMESTAMP","mode":"REQUIRED"}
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
			http.Error(w, `{"error":{"code":400,"message":"streaming insertAll must not be used"}}`, http.StatusBadRequest)
			return
		}

		// Resumable load upload completion: PUT /upload-session/{id}
		if r.Method == http.MethodPut && strings.HasPrefix(p, "/upload-session/") {
			sessionID := strings.TrimPrefix(p, "/upload-session/")
			ndjsonRaw, _ := io.ReadAll(r.Body)
			fb.mu.Lock()
			lj := fb.pendingUploads[sessionID]
			delete(fb.pendingUploads, sessionID)
			lj.NDJSON = string(ndjsonRaw)
			fb.jobCounter++
			jobID := fmt.Sprintf("load-%d", fb.jobCounter)
			fb.loadJobs = append(fb.loadJobs, lj)
			fail := fb.failNextLoad
			fb.failNextLoad = false
			if fail {
				fb.jobErrors[jobID] = "simulated load job failure"
			}
			fb.mu.Unlock()
			if fail {
				_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE","errorResult":{"reason":"invalid","message":"simulated load job failure"}}}`, jobID)
				return
			}
			_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE"}}`, jobID)
			return
		}

		// Dataset metadata: GET .../datasets/{ds}
		if r.Method == http.MethodGet && strings.Contains(p, "/datasets/") && !strings.Contains(p, "/tables") {
			ds := p[strings.LastIndex(p, "/")+1:]
			_, _ = fmt.Fprintf(w, `{"datasetReference":{"projectId":"test-proj","datasetId":%q},"location":"US"}`, ds)
			return
		}

		// Table metadata: GET .../tables/{tbl}
		if r.Method == http.MethodGet && strings.Contains(p, "/tables/") {
			tbl := p[strings.LastIndex(p, "/")+1:]
			schemaJSON, ok := tableSchemas[tbl]
			if !ok {
				schemaJSON = `{"fields":[]}`
			}
			_, _ = fmt.Fprintf(w, `{"tableReference":{"projectId":"test-proj","datasetId":"ontology","tableId":%q},"schema":%s}`, tbl, schemaJSON)
			return
		}

		// Table create: POST .../tables
		if r.Method == http.MethodPost && strings.HasSuffix(p, "/tables") {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				TableReference struct {
					TableID string `json:"tableId"`
				} `json:"tableReference"`
				ExpirationTime string `json:"expirationTime"`
				Schema         struct {
					Fields []any `json:"fields"`
				} `json:"schema"`
			}
			_ = json.Unmarshal(raw, &req)
			var exp time.Time
			if ms, err := strconv.ParseInt(req.ExpirationTime, 10, 64); err == nil {
				exp = time.UnixMilli(ms).UTC()
			}
			fb.mu.Lock()
			fb.createdTables = append(fb.createdTables, fakeBQTableCreate{
				TableID:        req.TableReference.TableID,
				ExpirationTime: exp,
				FieldCount:     len(req.Schema.Fields),
			})
			fb.mu.Unlock()
			_, _ = w.Write(raw)
			return
		}

		// Table delete: DELETE .../tables/{tbl}
		if r.Method == http.MethodDelete && strings.Contains(p, "/tables/") {
			tbl := p[strings.LastIndex(p, "/")+1:]
			fb.mu.Lock()
			fb.deletedTables = append(fb.deletedTables, tbl)
			fb.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// Load job upload (multipart or resumable): POST .../jobs?uploadType=...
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
			lj := fakeBQLoadJob{
				DestTable:        jobReq.Configuration.Load.DestinationTable.TableID,
				SourceFormat:     jobReq.Configuration.Load.SourceFormat,
				WriteDisposition: jobReq.Configuration.Load.WriteDisposition,
				NDJSON:           string(ndjsonRaw),
			}

			if uploadType == "resumable" {
				fb.mu.Lock()
				fb.jobCounter++
				sessionID := fmt.Sprintf("sess-%d", fb.jobCounter)
				fb.pendingUploads[sessionID] = lj
				fb.mu.Unlock()
				w.Header().Set("Location", srv.URL+"/upload-session/"+sessionID)
				w.WriteHeader(http.StatusOK)
				return
			}

			fb.mu.Lock()
			fb.jobCounter++
			jobID := fmt.Sprintf("load-%d", fb.jobCounter)
			fb.loadJobs = append(fb.loadJobs, lj)
			fail := fb.failNextLoad
			fb.failNextLoad = false
			if fail {
				fb.jobErrors[jobID] = "simulated load job failure"
			}
			fb.mu.Unlock()

			if fail {
				_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE","errorResult":{"reason":"invalid","message":"simulated load job failure"}}}`, jobID)
				return
			}
			_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE"}}`, jobID)
			return
		}

		// Query job: POST .../jobs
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
			fb.queryJobs = append(fb.queryJobs, fakeBQQueryJob{
				Query:      jobReq.Configuration.Query.Query,
				ParamNames: pMap,
			})
			fb.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"test-proj","jobId":%q,"location":"US"},"status":{"state":"DONE"}}`, jobID)
			return
		}

		// Job status poll: GET .../jobs/{jobId}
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

		http.Error(w, "unexpected BigQuery request: "+r.Method+" "+p, http.StatusNotFound)
	}))

	client, err := bigquery.NewClient(context.Background(), "test-proj",
		option.WithEndpoint(srv.URL),
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
	)
	if err != nil {
		srv.Close()
		t.Fatalf("bigquery.NewClient failed: %v", err)
	}
	return fb, client, func() {
		client.Close()
		srv.Close()
	}
}

func TestBigQueryStoreLoadJobsAndTransactionalReplace(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sampleConcepts := []ontology.Concept{
		{
			Scheme:        "pub_vocab",
			SchemeVersion: "1.0",
			ConceptID:     "c1",
			PrefLabel:     "One",
			Depth:         1,
			Status:        ontology.StatusActive,
			Attributes:    bigquery.NullJSON{JSONVal: "{\n  \"k\": \"v\"\n}", Valid: true},
			LoadedAt:      now,
		},
		{
			Scheme:        "pub_vocab",
			SchemeVersion: "1.0",
			ConceptID:     "c2",
			PrefLabel:     "Two",
			Depth:         1,
			Status:        ontology.StatusActive,
			LoadedAt:      now,
		},
	}
	sampleMappings := []ontology.Mapping{
		{FromScheme: "pub_vocab", FromVersion: "1.0", FromID: "c1", Relation: ontology.RelationExactMatch, ToScheme: "wikidata", ToID: "Q1"},
	}
	sampleManifest := ontology.ManifestRecord{
		Scheme:          "pub_vocab",
		SchemeVersion:   "1.0",
		Tier:            1,
		Loader:          ontology.LoaderJSONL,
		Redistributable: true,
		SHA256:          strings.Repeat("a", 64),
		ConceptCount:    2,
		ActiveCount:     2,
		MappingCount:    1,
		LoadedAt:        now,
	}

	t.Run("replace path uses staging load jobs and single multi-statement transaction", func(t *testing.T) {
		fb, client, closeFn := newFakeBQServer(t)
		defer closeFn()
		store := &bigQueryStore{client: client}

		before := time.Now().UTC()
		err := store.CommitSchemeVersion(context.Background(), commitRequest{
			Dataset:           "ontology",
			Scheme:            "pub_vocab",
			MappingFromScheme: "pub_vocab",
			Version:           "1.0",
			Replace:           true,
			Concepts:          sampleConcepts,
			Mappings:          sampleMappings,
			Manifest:          sampleManifest,
		})
		if err != nil {
			t.Fatalf("CommitSchemeVersion(replace=true) failed: %v", err)
		}
		if fb.insertAllCalls != 0 {
			t.Fatalf("insertAllCalls = %d, want 0 (must use load jobs)", fb.insertAllCalls)
		}
		if len(fb.createdTables) != 2 || len(fb.deletedTables) != 2 {
			t.Fatalf("staging tables created=%d deleted=%d, want 2 and 2", len(fb.createdTables), len(fb.deletedTables))
		}
		for _, ct := range fb.createdTables {
			if !strings.HasPrefix(ct.TableID, "_msctl_staging_") {
				t.Errorf("unexpected staging table ID %q", ct.TableID)
			}
			ttl := ct.ExpirationTime.Sub(before)
			if ttl < 55*time.Minute || ttl > 65*time.Minute {
				t.Errorf("staging table %q expiration TTL = %v, want ~1h", ct.TableID, ttl)
			}
		}
		if len(fb.loadJobs) != 2 {
			t.Fatalf("loadJobs = %d, want 2 (concepts + mappings)", len(fb.loadJobs))
		}
		for _, lj := range fb.loadJobs {
			if lj.SourceFormat != "NEWLINE_DELIMITED_JSON" || lj.WriteDisposition != "WRITE_APPEND" {
				t.Errorf("load job config = (%q, %q), want (NEWLINE_DELIMITED_JSON, WRITE_APPEND)", lj.SourceFormat, lj.WriteDisposition)
			}
		}
		// Verify concept NDJSON is compact single-line per row with raw JSON attributes object (not escaped string) and depth field.
		conceptLines := strings.Split(strings.TrimSpace(fb.loadJobs[0].NDJSON), "\n")
		if len(conceptLines) != 2 {
			t.Fatalf("concept NDJSON lines = %d, want 2:\n%s", len(conceptLines), fb.loadJobs[0].NDJSON)
		}
		if !strings.Contains(conceptLines[0], `"attributes":{"k":"v"}`) || !strings.Contains(conceptLines[0], `"depth":1`) {
			t.Errorf("unexpected concept[0] NDJSON: %s", conceptLines[0])
		}
		if strings.Contains(conceptLines[1], `"attributes"`) {
			t.Errorf("expected null attributes omitted in concept[1] NDJSON: %s", conceptLines[1])
		}

		// Verify single multi-statement transaction with DELETE + INSERT...SELECT + INSERT manifest.
		if len(fb.queryJobs) != 1 {
			t.Fatalf("queryJobs = %d, want 1 multi-statement transaction", len(fb.queryJobs))
		}
		qj := fb.queryJobs[0]
		for _, want := range []string{
			"BEGIN TRANSACTION;",
			"DELETE FROM `test-proj.ontology.concepts` WHERE scheme = @scheme AND scheme_version = @scheme_version;",
			"DELETE FROM `test-proj.ontology.mappings` WHERE from_scheme = @from_scheme AND from_version = @scheme_version;",
			"DELETE FROM `test-proj.ontology.manifests` WHERE scheme = @scheme AND scheme_version = @scheme_version;",
			"INSERT INTO `test-proj.ontology.concepts`",
			"SELECT `scheme`,",
			fb.createdTables[0].TableID,
			"INSERT INTO `test-proj.ontology.mappings`",
			fb.createdTables[1].TableID,
			"INSERT INTO `test-proj.ontology.manifests`",
			"COMMIT TRANSACTION;",
		} {
			if !strings.Contains(qj.Query, want) {
				t.Errorf("transaction SQL missing %q:\n%s", want, qj.Query)
			}
		}
		if qj.ParamNames["scheme"] != "pub_vocab" || qj.ParamNames["from_scheme"] != "pub_vocab" || qj.ParamNames["scheme_version"] != "1.0" {
			t.Errorf("unexpected transaction params: %+v", qj.ParamNames)
		}
	})

	t.Run("non-replace omits DELETE and staging load failure aborts before transaction", func(t *testing.T) {
		fb, client, closeFn := newFakeBQServer(t)
		defer closeFn()
		store := &bigQueryStore{client: client}

		if err := store.CommitSchemeVersion(context.Background(), commitRequest{
			Dataset:           "ontology",
			Scheme:            "pub_vocab",
			MappingFromScheme: "pub_vocab",
			Version:           "1.0",
			Replace:           false,
			Concepts:          sampleConcepts,
			Manifest:          sampleManifest,
		}); err != nil {
			t.Fatalf("CommitSchemeVersion(replace=false) failed: %v", err)
		}
		if len(fb.queryJobs) != 1 || strings.Contains(fb.queryJobs[0].Query, "DELETE FROM") {
			t.Errorf("non-replace transaction should not DELETE:\n%+v", fb.queryJobs)
		}

		// Simulate staging load failure: no transaction query may run, staging table must still be cleaned up.
		fb.mu.Lock()
		fb.failNextLoad = true
		prevQueries := len(fb.queryJobs)
		prevDeletes := len(fb.deletedTables)
		fb.mu.Unlock()
		err := store.CommitSchemeVersion(context.Background(), commitRequest{
			Dataset:           "ontology",
			Scheme:            "pub_vocab",
			MappingFromScheme: "pub_vocab",
			Version:           "1.0",
			Replace:           true,
			Concepts:          sampleConcepts,
			Manifest:          sampleManifest,
		})
		if err == nil || !strings.Contains(err.Error(), "simulated load job failure") {
			t.Fatalf("expected staging load failure, got %v", err)
		}
		if len(fb.queryJobs) != prevQueries {
			t.Errorf("transaction executed despite staging load failure")
		}
		if len(fb.deletedTables) != prevDeletes+1 {
			t.Errorf("staging table was not cleaned up after load failure")
		}
	})

	t.Run("standalone InsertConcepts, InsertMappings, InsertManifest use load jobs", func(t *testing.T) {
		fb, client, closeFn := newFakeBQServer(t)
		defer closeFn()
		store := &bigQueryStore{client: client}
		ctx := context.Background()

		if err := store.InsertConcepts(ctx, "ontology", sampleConcepts); err != nil {
			t.Fatalf("InsertConcepts failed: %v", err)
		}
		if err := store.InsertMappings(ctx, "ontology", sampleMappings); err != nil {
			t.Fatalf("InsertMappings failed: %v", err)
		}
		if err := store.InsertManifest(ctx, "ontology", sampleManifest); err != nil {
			t.Fatalf("InsertManifest failed: %v", err)
		}
		if fb.insertAllCalls != 0 {
			t.Fatalf("insertAllCalls = %d, want 0", fb.insertAllCalls)
		}
		if len(fb.loadJobs) != 3 {
			t.Fatalf("loadJobs = %d, want 3", len(fb.loadJobs))
		}
		wantTables := []string{"concepts", "mappings", "manifests"}
		for i, want := range wantTables {
			lj := fb.loadJobs[i]
			if lj.DestTable != want || lj.SourceFormat != "NEWLINE_DELIMITED_JSON" || lj.WriteDisposition != "WRITE_APPEND" {
				t.Errorf("loadJobs[%d] = %+v, want dest=%s NDJSON WRITE_APPEND", i, lj, want)
			}
		}
	})
}

func TestFetchTaxonomiesGuards(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found in PATH")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found in PATH")
	}

	catPath := findCatalogPath(t)
	repoRoot := filepath.Dir(filepath.Dir(filepath.Dir(catPath)))
	srcScript := filepath.Join(repoRoot, "scripts", "fetch_taxonomies.sh")
	scriptBytes, err := os.ReadFile(srcScript)
	if err != nil {
		t.Fatalf("reading %s: %v", srcScript, err)
	}

	base := t.TempDir()
	fakeRepo := filepath.Join(base, "repo")
	scriptsDir := filepath.Join(fakeRepo, "scripts")
	if err := os.MkdirAll(scriptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmdInit := exec.Command("git", "init", "-q", fakeRepo)
	if out, err := cmdInit.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, out)
	}
	dstScript := filepath.Join(scriptsDir, "fetch_taxonomies.sh")
	if err := os.WriteFile(dstScript, scriptBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	// ".." escape through a nonexistent sibling directory back into the repo must be refused.
	// Build with raw string concatenation (not filepath.Join, which cleans "..").
	escapePath := base + "/nonexistent/../repo/escaped_out"
	out, err := exec.Command("bash", dstScript, escapePath).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "refusing to write fetched taxonomies inside git repository") {
		t.Errorf("expected .. escape path %q to be refused, got err=%v out=%s", escapePath, err, out)
	}

	// Nested ".." escape from a nonexistent subdir under the repo back into the repo must also be refused.
	nestedEscape := fakeRepo + "/a/b/../../inside"
	out, err = exec.Command("bash", dstScript, nestedEscape).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "refusing to write fetched taxonomies inside git repository") {
		t.Errorf("expected nested .. path %q to be refused, got err=%v out=%s", nestedEscape, err, out)
	}

	// --include-ebu-sa without --accept-tier2-license must fail closed with exit 2.
	outside := filepath.Join(base, "outside")
	out, err = exec.Command("bash", dstScript, "--include-ebu-sa", "--ebu-cs-sha", strings.Repeat("a", 40), outside).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "--accept-tier2-license") {
		t.Errorf("expected --include-ebu-sa without --accept-tier2-license to fail, got err=%v out=%s", err, out)
	}
}
