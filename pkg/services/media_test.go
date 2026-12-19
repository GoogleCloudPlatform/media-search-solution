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
	"testing"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/api/option"
)

func TestMediaServiceGetShotGrammarVocab(t *testing.T) {
	tests := []struct {
		name      string
		vocabJSON string
		wantVocab string
		shotsJSON string
		wantShots int
	}{
		{
			name:      "legacy row with NULL shot_grammar_vocab and empty shots",
			vocabJSON: `null`,
			wantVocab: "",
			shotsJSON: `[]`,
			wantShots: 0,
		},
		{
			name:      "populated row with shot_grammar_vocab and one shot",
			vocabJSON: `"` + model.ShotGrammarVocabVersion + `"`,
			wantVocab: model.ShotGrammarVocabVersion,
			shotsJSON: `[{"v": {"f": [{"v": "1"}, {"v": "Wide Shot"}]}}]`,
			wantShots: 1,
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
								{"name": "shot_size", "type": "STRING", "mode": "NULLABLE"}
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

			svc := &MediaService{BigqueryClient: client, DatasetName: "media_ds", MediaTable: "media"}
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
		})
	}
}
