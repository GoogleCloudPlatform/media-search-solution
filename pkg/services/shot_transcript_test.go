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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

func newFakeBQClient(t *testing.T, payload string) *bigquery.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(srv.Close)

	client, err := bigquery.NewClient(context.Background(), "p",
		option.WithEndpoint(srv.URL),
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatalf("bigquery.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestMediaServiceGetShotTranscript(t *testing.T) {
	tests := []struct {
		name      string
		payload   string
		wantVocab string
		wantShots []model.Shot
	}{
		{
			name: "legacy shot row with NULL transcript fields",
			payload: `{
				"jobComplete": true,
				"jobReference": {"projectId": "p", "jobId": "j-null"},
				"totalRows": "1",
				"schema": {"fields": [
					{"name": "id", "type": "STRING", "mode": "REQUIRED"},
					{"name": "segments", "type": "RECORD", "mode": "REPEATED", "fields": [
						{"name": "sequence", "type": "INTEGER", "mode": "REQUIRED"},
						{"name": "script", "type": "STRING", "mode": "NULLABLE"},
						{"name": "shots", "type": "RECORD", "mode": "REPEATED", "fields": [
							{"name": "index", "type": "INTEGER", "mode": "NULLABLE"},
							{"name": "start_ms", "type": "INTEGER", "mode": "NULLABLE"},
							{"name": "end_ms", "type": "INTEGER", "mode": "NULLABLE"},
							{"name": "description", "type": "STRING", "mode": "NULLABLE"},
							{"name": "shot_size", "type": "STRING", "mode": "NULLABLE"},
							{"name": "people", "type": "STRING", "mode": "REPEATED"},
							{"name": "transcript", "type": "STRING", "mode": "NULLABLE"},
							{"name": "transcript_continues_prev", "type": "BOOLEAN", "mode": "NULLABLE"},
							{"name": "transcript_continues_next", "type": "BOOLEAN", "mode": "NULLABLE"}
						]}
					]},
					{"name": "shot_grammar_vocab", "type": "STRING", "mode": "NULLABLE"}
				]},
				"rows": [{"f": [
					{"v": "m-legacy"},
					{"v": [{"v": {"f": [
						{"v": "1"},
						{"v": "Scene text"},
						{"v": [{"v": {"f": [
							{"v": "1"},
							{"v": "0"},
							{"v": "2500"},
							{"v": "Quiet hallway."},
							{"v": "Wide Shot"},
							{"v": [{"v": "a visitor"}]},
							{"v": null},
							{"v": null},
							{"v": null}
						]}}]}
					]}}]},
					{"v": null}
				]}]
			}`,
			wantVocab: "",
			wantShots: []model.Shot{{
				Index:       1,
				StartMs:     0,
				EndMs:       2500,
				Description: "Quiet hallway.",
				ShotSize:    "Wide Shot",
				People:      []string{"a visitor"},
			}},
		},
		{
			name: "populated shot transcript and continuation flags",
			payload: `{
				"jobComplete": true,
				"jobReference": {"projectId": "p", "jobId": "j-pop"},
				"totalRows": "1",
				"schema": {"fields": [
					{"name": "id", "type": "STRING", "mode": "REQUIRED"},
					{"name": "segments", "type": "RECORD", "mode": "REPEATED", "fields": [
						{"name": "sequence", "type": "INTEGER", "mode": "REQUIRED"},
						{"name": "script", "type": "STRING", "mode": "NULLABLE"},
						{"name": "shots", "type": "RECORD", "mode": "REPEATED", "fields": [
							{"name": "index", "type": "INTEGER", "mode": "NULLABLE"},
							{"name": "transcript", "type": "STRING", "mode": "NULLABLE"},
							{"name": "transcript_continues_prev", "type": "BOOLEAN", "mode": "NULLABLE"},
							{"name": "transcript_continues_next", "type": "BOOLEAN", "mode": "NULLABLE"}
						]}
					]},
					{"name": "shot_grammar_vocab", "type": "STRING", "mode": "NULLABLE"}
				]},
				"rows": [{"f": [
					{"v": "m-pop"},
					{"v": [{"v": {"f": [
						{"v": "1"},
						{"v": "Dialogue scene"},
						{"v": [
							{"v": {"f": [{"v": "1"}, {"v": "Good morning"}, {"v": "false"}, {"v": "true"}]}},
							{"v": {"f": [{"v": "2"}, {"v": "everyone."}, {"v": "true"}, {"v": "false"}]}}
						]}
					]}}]},
					{"v": "` + model.ShotGrammarVocabVersion + `"}
				]}]
			}`,
			wantVocab: model.ShotGrammarVocabVersion,
			wantShots: []model.Shot{
				{Index: 1, Transcript: "Good morning", TranscriptContinuesNext: true},
				{Index: 2, Transcript: "everyone.", TranscriptContinuesPrev: true},
			},
		},
		{
			name: "older schema omitting shot transcript columns",
			payload: `{
				"jobComplete": true,
				"jobReference": {"projectId": "p", "jobId": "j-omit"},
				"totalRows": "1",
				"schema": {"fields": [
					{"name": "id", "type": "STRING", "mode": "REQUIRED"},
					{"name": "segments", "type": "RECORD", "mode": "REPEATED", "fields": [
						{"name": "sequence", "type": "INTEGER", "mode": "REQUIRED"},
						{"name": "script", "type": "STRING", "mode": "NULLABLE"},
						{"name": "shots", "type": "RECORD", "mode": "REPEATED", "fields": [
							{"name": "index", "type": "INTEGER", "mode": "NULLABLE"},
							{"name": "description", "type": "STRING", "mode": "NULLABLE"}
						]}
					]}
				]},
				"rows": [{"f": [
					{"v": "m-omit"},
					{"v": [{"v": {"f": [
						{"v": "1"},
						{"v": "Old scene"},
						{"v": [{"v": {"f": [{"v": "1"}, {"v": "Open field."}]}}]}
					]}}]}
				]}]
			}`,
			wantShots: []model.Shot{{Index: 1, Description: "Open field."}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &MediaService{
				BigqueryClient: newFakeBQClient(t, tc.payload),
				DatasetName:    "media_ds",
				MediaTable:     "media",
			}
			got, err := svc.Get(context.Background(), "m1")
			if err != nil {
				t.Fatalf("MediaService.Get: %v", err)
			}
			if got.ShotGrammarVocab != tc.wantVocab {
				t.Errorf("ShotGrammarVocab = %q, want %q", got.ShotGrammarVocab, tc.wantVocab)
			}
			if len(got.Segments) != 1 {
				t.Fatalf("len(Segments) = %d, want 1", len(got.Segments))
			}
			if len(got.Segments[0].Shots) != len(tc.wantShots) {
				t.Fatalf("len(Shots) = %d, want %d", len(got.Segments[0].Shots), len(tc.wantShots))
			}
			for i, want := range tc.wantShots {
				sh := got.Segments[0].Shots[i]
				if sh.Index != want.Index ||
					sh.StartMs != want.StartMs ||
					sh.EndMs != want.EndMs ||
					sh.Description != want.Description ||
					sh.ShotSize != want.ShotSize ||
					sh.Transcript != want.Transcript ||
					sh.TranscriptContinuesPrev != want.TranscriptContinuesPrev ||
					sh.TranscriptContinuesNext != want.TranscriptContinuesNext ||
					len(sh.People) != len(want.People) {
					t.Errorf("shot[%d] = %+v, want %+v", i, *sh, want)
				}
			}
		})
	}
}

func TestMediaServiceGetNotFound(t *testing.T) {
	payload := `{
		"jobComplete": true,
		"jobReference": {"projectId": "p", "jobId": "j-empty"},
		"totalRows": "0",
		"schema": {"fields": [{"name": "id", "type": "STRING", "mode": "REQUIRED"}]}
	}`
	svc := &MediaService{
		BigqueryClient: newFakeBQClient(t, payload),
		DatasetName:    "media_ds",
		MediaTable:     "media",
	}
	_, err := svc.Get(context.Background(), "missing")
	if !errors.Is(err, iterator.Done) {
		t.Fatalf("err = %v, want iterator.Done", err)
	}
}
