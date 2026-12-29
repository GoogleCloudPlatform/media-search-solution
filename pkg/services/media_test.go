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

package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/api/option"
)

func TestMediaServiceGetShotGrammarVocab(t *testing.T) {
	tests := []struct {
		name           string
		vocabJSON      string
		wantVocab      string
		shotsJSON      string
		wantShots      int
		exposeInferred bool
		wantInferred   []string
	}{
		{
			name:      "legacy row with NULL shot_grammar_vocab and empty shots",
			vocabJSON: `null`,
			wantVocab: "",
			shotsJSON: `[]`,
			wantShots: 0,
		},
		{
			name:           "populated row strips inferred_names by default",
			vocabJSON:      `"` + model.ShotGrammarVocabVersion + `"`,
			wantVocab:      model.ShotGrammarVocabVersion,
			shotsJSON:      `[{"v": {"f": [{"v": "1"}, {"v": "Wide Shot"}, {"v": [{"v": "Alice"}]}]}}]`,
			wantShots:      1,
			exposeInferred: false,
			wantInferred:   nil,
		},
		{
			name:           "populated row exposes inferred_names when enabled",
			vocabJSON:      `"` + model.ShotGrammarVocabVersion + `"`,
			wantVocab:      model.ShotGrammarVocabVersion,
			shotsJSON:      `[{"v": {"f": [{"v": "1"}, {"v": "Wide Shot"}, {"v": [{"v": "Alice"}]}]}}]`,
			wantShots:      1,
			exposeInferred: true,
			wantInferred:   []string{"Alice"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"jobComplete": true,
					"jobReference": {"projectId": "p", "jobId": "j1"},
					"totalRows": "1",
					"schema": {"fields": [
						{"name": "id", "type": "STRING", "mode": "REQUIRED"},
						{"name": "segments", "type": "RECORD", "mode": "REPEATED", "fields": [
							{"name": "sequence", "type": "INTEGER", "mode": "REQUIRED"},
							{"name": "script", "type": "STRING", "mode": "NULLABLE"},
							{"name": "shots", "type": "RECORD", "mode": "REPEATED", "fields": [
								{"name": "index", "type": "INTEGER", "mode": "NULLABLE"},
								{"name": "shot_size", "type": "STRING", "mode": "NULLABLE"},
								{"name": "inferred_names", "type": "STRING", "mode": "REPEATED"}
							]}
						]},
						{"name": "shot_grammar_vocab", "type": "STRING", "mode": "NULLABLE"}
					]},
					"rows": [{"f": [
						{"v": "m1"},
						{"v": [{"v": {"f": [{"v": "1"}, {"v": "Scene text"}, {"v": ` + tc.shotsJSON + `}]}}]},
						{"v": ` + tc.vocabJSON + `}
					]}]
				}`))
			}))
			defer srv.Close()

			ctx := context.Background()
			client, err := bigquery.NewClient(ctx, "p",
				option.WithEndpoint(srv.URL),
				option.WithHTTPClient(srv.Client()),
				option.WithoutAuthentication(),
			)
			if err != nil {
				t.Fatalf("bigquery.NewClient: %v", err)
			}
			defer client.Close()

			svc := &MediaService{
				BigqueryClient:      client,
				DatasetName:         "media_ds",
				MediaTable:          "media",
				ExposeInferredNames: tc.exposeInferred,
			}
			got, err := svc.Get(ctx, "m1")
			if err != nil {
				t.Fatalf("MediaService.Get: %v", err)
			}
			if got.ShotGrammarVocab != tc.wantVocab {
				t.Errorf("ShotGrammarVocab = %q, want %q", got.ShotGrammarVocab, tc.wantVocab)
			}
			if len(got.Segments) != 1 || len(got.Segments[0].Shots) != tc.wantShots {
				t.Fatalf("segments = %+v, want 1 segment with %d shots", got.Segments, tc.wantShots)
			}
			if tc.wantShots > 0 && !slices.Equal(got.Segments[0].Shots[0].InferredNames, tc.wantInferred) {
				t.Errorf("InferredNames = %v, want %v", got.Segments[0].Shots[0].InferredNames, tc.wantInferred)
			}
		})
	}
}

func TestMediaServiceGetSegmentShotsAndInferredNames(t *testing.T) {
	for _, tc := range []struct {
		name           string
		exposeInferred bool
		wantInferred   []string
	}{
		{"default omits inferred_names", false, nil},
		{"enabled returns inferred_names", true, []string{"Alice"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"jobComplete": true,
					"jobReference": {"projectId": "p", "jobId": "j2"},
					"totalRows": "1",
					"schema": {"fields": [
						{"name": "sequence", "type": "INTEGER", "mode": "REQUIRED"},
						{"name": "start", "type": "STRING", "mode": "NULLABLE"},
						{"name": "end", "type": "STRING", "mode": "NULLABLE"},
						{"name": "script", "type": "STRING", "mode": "NULLABLE"},
						{"name": "shots", "type": "RECORD", "mode": "REPEATED", "fields": [
							{"name": "index", "type": "INTEGER", "mode": "NULLABLE"},
							{"name": "shot_size", "type": "STRING", "mode": "NULLABLE"},
							{"name": "inferred_names", "type": "STRING", "mode": "REPEATED"}
						]}
					]},
					"rows": [{"f": [
						{"v": "1"},
						{"v": "00:00:00"},
						{"v": "00:00:10"},
						{"v": "Scene text"},
						{"v": [{"v": {"f": [{"v": "1"}, {"v": "Wide Shot"}, {"v": [{"v": "Alice"}]}]}}]}
					]}]
				}`))
			}))
			defer srv.Close()

			ctx := context.Background()
			client, err := bigquery.NewClient(ctx, "p",
				option.WithEndpoint(srv.URL),
				option.WithHTTPClient(srv.Client()),
				option.WithoutAuthentication(),
			)
			if err != nil {
				t.Fatalf("bigquery.NewClient: %v", err)
			}
			defer client.Close()

			svc := &MediaService{
				BigqueryClient:      client,
				DatasetName:         "media_ds",
				MediaTable:          "media",
				ExposeInferredNames: tc.exposeInferred,
			}
			seg, err := svc.GetSegment(ctx, "m1", 1)
			if err != nil {
				t.Fatalf("MediaService.GetSegment: %v", err)
			}
			if len(seg.Shots) != 1 || seg.Shots[0].ShotSize != "Wide Shot" {
				t.Fatalf("seg.Shots = %+v, want 1 Wide Shot", seg.Shots)
			}
			if !slices.Equal(seg.Shots[0].InferredNames, tc.wantInferred) {
				t.Errorf("InferredNames = %v, want %v", seg.Shots[0].InferredNames, tc.wantInferred)
			}
		})
	}
}
