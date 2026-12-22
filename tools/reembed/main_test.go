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
//
// Author: kingman (Charlie Wang)

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"golang.org/x/time/rate"
	"google.golang.org/api/option"
	"google.golang.org/genai"
)

func TestEmbeddingValues(t *testing.T) {
	resp := func(values ...float32) *genai.EmbedContentResponse {
		return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{{Values: values}}}
	}
	tests := []struct {
		name    string
		resp    *genai.EmbedContentResponse
		dims    int
		want    []float64
		wantErr bool
	}{
		{name: "matching_dims", resp: resp(0.5, -1, 2), dims: 3, want: []float64{0.5, -1, 2}},
		{name: "model_default_dims", resp: resp(1, 2), dims: 0, want: []float64{1, 2}},
		{name: "dimension_mismatch", resp: resp(1, 2), dims: 768, wantErr: true},
		{name: "no_embeddings", resp: &genai.EmbedContentResponse{}, dims: 3, wantErr: true},
		{name: "nil_response", resp: nil, dims: 3, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := embeddingValues(tc.resp, tc.dims)
			if (err != nil) != tc.wantErr {
				t.Fatalf("embeddingValues(%v, %d) error = %v, wantErr %v", tc.resp, tc.dims, err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("embeddingValues(%v, %d) = %v, want %v", tc.resp, tc.dims, got, tc.want)
			}
		})
	}
}

func TestRunValidatesFlags(t *testing.T) {
	tests := []struct {
		name string
		opts options
	}{
		{name: "missing_project", opts: options{rpm: 100}},
		{name: "non_positive_rpm", opts: options{project: "p", rpm: 0}},
		{name: "invalid_target", opts: options{project: "p", rpm: 100, target: "videos"}},
		{name: "missing_shot_table", opts: options{project: "p", rpm: 100, target: "shots"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := run(context.Background(), tc.opts); err == nil {
				t.Errorf("run(%+v) = nil, want error", tc.opts)
			}
		})
	}
}

func TestParseTarget(t *testing.T) {
	tests := []struct {
		in              string
		wantSeg, wantSh bool
		wantErr         bool
	}{
		{"", true, false, false},
		{"segments", true, false, false},
		{"shots", false, true, false},
		{"both", true, true, false},
		{"unknown", false, false, true},
	}
	for _, tc := range tests {
		seg, sh, err := parseTarget(tc.in)
		if (err != nil) != tc.wantErr || seg != tc.wantSeg || sh != tc.wantSh {
			t.Errorf("parseTarget(%q) = (%v, %v, %v), want (%v, %v, err=%v)", tc.in, seg, sh, err, tc.wantSeg, tc.wantSh, tc.wantErr)
		}
	}
}

func TestEmbedSegmentsBatchingAndFlush(t *testing.T) {
	limiter := rate.NewLimiter(rate.Inf, 1)
	todo := []missingSegment{
		{MediaID: "m1", SequenceNumber: 1, Script: "First segment."},
		{MediaID: "m1", SequenceNumber: 2, Script: "   "},
		{MediaID: "m1", SequenceNumber: 3, Script: "Third segment."},
	}
	var batchSizes []int
	inserted, skipped, err := embedSegments(context.Background(), todo, "gemini-embedding-2", limiter, 1,
		func(_ context.Context, text string) ([]float64, error) { return []float64{float64(len(text))}, nil },
		func(_ context.Context, rows []*model.SegmentEmbedding) error {
			batchSizes = append(batchSizes, len(rows))
			return nil
		})
	if err != nil {
		t.Fatalf("embedSegments error = %v", err)
	}
	if inserted != 2 || skipped != 1 || !reflect.DeepEqual(batchSizes, []int{1, 1}) {
		t.Errorf("got inserted=%d skipped=%d batches=%v, want 2, 1, [1 1]", inserted, skipped, batchSizes)
	}
}

func TestEmbedShotsBatchingAndFlush(t *testing.T) {
	limiter := rate.NewLimiter(rate.Inf, 1)
	todo := []missingShot{
		{MediaID: "m1", SequenceNumber: 1, ShotIndex: 1, Description: "First shot.", People: []string{"speaker"}},
		{MediaID: "m1", SequenceNumber: 1, ShotIndex: 2, Description: "  ", People: []string{" "}}, // skipped
		{MediaID: "m1", SequenceNumber: 1, ShotIndex: 3, OnScreenText: "TITLE"},
		{MediaID: "m1", SequenceNumber: 2, ShotIndex: 1, Description: "Fourth shot."},
	}
	var (
		embeddedTexts []string
		batchSizes    []int
		allRows       []*model.ShotEmbedding
	)
	embed := func(_ context.Context, text string) ([]float64, error) {
		embeddedTexts = append(embeddedTexts, text)
		return []float64{float64(len(text))}, nil
	}
	insert := func(_ context.Context, rows []*model.ShotEmbedding) error {
		batchSizes = append(batchSizes, len(rows))
		allRows = append(allRows, rows...)
		return nil
	}

	inserted, skipped, err := embedShots(context.Background(), todo, "gemini-embedding-2", limiter, 2, embed, insert)
	if err != nil {
		t.Fatalf("embedShots error = %v", err)
	}
	if inserted != 3 || skipped != 1 {
		t.Errorf("got inserted=%d skipped=%d, want 3, 1", inserted, skipped)
	}
	if !reflect.DeepEqual(batchSizes, []int{2, 1}) {
		t.Errorf("batchSizes = %v, want [2 1]", batchSizes)
	}
	wantTexts := []string{
		"First shot.\nPeople: speaker",
		"On-screen text: TITLE",
		"Fourth shot.",
	}
	if !reflect.DeepEqual(embeddedTexts, wantTexts) {
		t.Errorf("embeddedTexts = %v, want %v", embeddedTexts, wantTexts)
	}
	for _, r := range allRows {
		if r.Kind != model.ShotEmbeddingKindText || r.ModelName != "gemini-embedding-2" {
			t.Errorf("unexpected row metadata: %+v", r)
		}
	}

	// Partial batch is flushed when a later embedding fails.
	var flushed int
	boom := errors.New("boom")
	_, _, err = embedShots(context.Background(), todo, "gemini-embedding-2", limiter, 10, func(_ context.Context, text string) ([]float64, error) {
		if text == "Fourth shot." {
			return nil, boom
		}
		return []float64{1}, nil
	}, func(_ context.Context, rows []*model.ShotEmbedding) error {
		flushed += len(rows)
		return nil
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if flushed != 2 {
		t.Errorf("flushed = %d, want 2 before error", flushed)
	}
}

func TestMissingShotsQuery(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotQuery = body.Query
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"p","jobId":"j1"},"totalRows":"2","schema":{"fields":[{"name":"media_id","type":"STRING"},{"name":"sequence_number","type":"INTEGER"},{"name":"shot_index","type":"INTEGER"},{"name":"description","type":"STRING"},{"name":"people","type":"STRING","mode":"REPEATED"},{"name":"on_screen_text","type":"STRING"}]},"rows":[{"f":[{"v":"m1"},{"v":"1"},{"v":"1"},{"v":"Shot 1"},{"v":[]},{"v":""}]},{"f":[{"v":"m1"},{"v":"1"},{"v":"2"},{"v":"Shot 2"},{"v":[]},{"v":""}]}]}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	bq, err := bigquery.NewClient(ctx, "p",
		option.WithEndpoint(srv.URL),
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer bq.Close()

	got, err := missingShots(ctx, bq, options{
		dataset:            "media_ds",
		mediaTable:         "media",
		shotEmbeddingTable: "shot_embeddings",
		model:              "gemini-embedding-2",
		dims:               768,
		limit:              1,
	})
	if err != nil {
		t.Fatalf("missingShots error = %v", err)
	}
	if len(got) != 1 || got[0].ShotIndex != 1 {
		t.Errorf("got = %+v, want 1 row limited by -limit=1", got)
	}
	if !strings.Contains(gotQuery, "EXISTS(SELECT 1 FROM UNNEST(sh.people) AS p WHERE TRIM(p) != '')") {
		t.Errorf("missingShotsQuery missing trimmed-people check:\n%s", gotQuery)
	}
}

func TestEmbedShotsIncludesTranscript(t *testing.T) {
	if !strings.Contains(missingShotsQuery, "IFNULL(sh.transcript, '') AS transcript") ||
		!strings.Contains(missingShotsQuery, "TRIM(IFNULL(sh.transcript, '')) != ''") {
		t.Errorf("missingShotsQuery does not select/filter sh.transcript:\n%s", missingShotsQuery)
	}

	limiter := rate.NewLimiter(rate.Inf, 1)
	todo := []missingShot{
		{MediaID: "m1", SequenceNumber: 1, ShotIndex: 1, Description: "Anchor speaks.", Transcript: "Good evening."},
		{MediaID: "m1", SequenceNumber: 1, ShotIndex: 2, Transcript: "Spoken only line."},
		{MediaID: "m1", SequenceNumber: 1, ShotIndex: 3, Transcript: "   "}, // skipped
	}
	var gotTexts []string
	inserted, skipped, err := embedShots(context.Background(), todo, "gemini-embedding-2", limiter, 10,
		func(_ context.Context, text string) ([]float64, error) {
			gotTexts = append(gotTexts, text)
			return []float64{1}, nil
		},
		func(_ context.Context, _ []*model.ShotEmbedding) error { return nil },
	)
	if err != nil {
		t.Fatalf("embedShots error = %v", err)
	}
	if inserted != 2 || skipped != 1 {
		t.Errorf("got inserted=%d skipped=%d, want 2, 1", inserted, skipped)
	}
	want := []string{
		"Anchor speaks.\nSpoken: Good evening.",
		"Spoken: Spoken only line.",
	}
	if !reflect.DeepEqual(gotTexts, want) {
		t.Errorf("gotTexts = %v, want %v", gotTexts, want)
	}
}
