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

package bqrows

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

func fakeIterator(t *testing.T, payload string) *bigquery.RowIterator {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(srv.Close)

	ctx := context.Background()
	client, err := bigquery.NewClient(ctx, "p",
		option.WithEndpoint(srv.URL),
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatalf("bigquery.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	it, err := client.Query("SELECT * FROM t").Read(ctx)
	if err != nil {
		t.Fatalf("Query.Read: %v", err)
	}
	return it
}

func TestScanMediaRow(t *testing.T) {
	payload := `{
		"jobComplete": true,
		"jobReference": {"projectId": "p", "jobId": "j-media"},
		"totalRows": "2",
		"schema": {"fields": [
			{"name": "id", "type": "STRING", "mode": "REQUIRED"},
			{"name": "shot_grammar_vocab", "type": "STRING", "mode": "NULLABLE"},
			{"name": "segments", "type": "RECORD", "mode": "REPEATED", "fields": [
				{"name": "sequence", "type": "INTEGER", "mode": "REQUIRED"},
				{"name": "shots", "type": "RECORD", "mode": "REPEATED", "fields": [
					{"name": "index", "type": "INTEGER", "mode": "NULLABLE"},
					{"name": "description", "type": "STRING", "mode": "NULLABLE"},
					{"name": "transcript", "type": "STRING", "mode": "NULLABLE"},
					{"name": "transcript_continues_prev", "type": "BOOLEAN", "mode": "NULLABLE"},
					{"name": "transcript_continues_next", "type": "BOOLEAN", "mode": "NULLABLE"}
				]}
			]}
		]},
		"rows": [
			{"f": [
				{"v": "legacy"},
				{"v": null},
				{"v": [{"v": {"f": [
					{"v": "1"},
					{"v": [{"v": {"f": [{"v": "1"}, {"v": "Desk lamp."}, {"v": null}, {"v": null}, {"v": null}]}}]}
				]}}]}
			]},
			{"f": [
				{"v": "current"},
				{"v": "` + model.ShotGrammarVocabVersion + `"},
				{"v": [{"v": {"f": [
					{"v": "1"},
					{"v": [{"v": {"f": [{"v": "1"}, {"v": "Desk lamp."}, {"v": "Turn it on."}, {"v": "true"}, {"v": "false"}]}}]}
				]}}]}
			]}
		]
	}`
	it := fakeIterator(t, payload)

	legacy, err := ScanMediaRow(it)
	if err != nil {
		t.Fatalf("ScanMediaRow(legacy): %v", err)
	}
	if legacy.Id != "legacy" || legacy.ShotGrammarVocab != "" || len(legacy.Segments) != 1 || len(legacy.Segments[0].Shots) != 1 {
		t.Fatalf("unexpected legacy media: %+v", legacy)
	}
	lsh := legacy.Segments[0].Shots[0]
	if lsh.Description != "Desk lamp." || lsh.Transcript != "" || lsh.TranscriptContinuesPrev || lsh.TranscriptContinuesNext {
		t.Errorf("unexpected legacy shot: %+v", *lsh)
	}

	cur, err := ScanMediaRow(it)
	if err != nil {
		t.Fatalf("ScanMediaRow(current): %v", err)
	}
	csh := cur.Segments[0].Shots[0]
	if cur.ShotGrammarVocab != model.ShotGrammarVocabVersion || csh.Transcript != "Turn it on." || !csh.TranscriptContinuesPrev || csh.TranscriptContinuesNext {
		t.Errorf("unexpected current shot: %+v", *csh)
	}
	if got := model.FormatShotEmbedText(csh); got != "Desk lamp.\nSpoken: Turn it on." {
		t.Errorf("FormatShotEmbedText = %q", got)
	}

	if got, err := ScanMediaRow(it); !errors.Is(err, iterator.Done) || got != nil {
		t.Fatalf("after end: got (%v, %v), want (nil, iterator.Done)", got, err)
	}
}

func TestScanSegmentRow(t *testing.T) {
	payload := `{
		"jobComplete": true,
		"jobReference": {"projectId": "p", "jobId": "j-seg"},
		"totalRows": "2",
		"schema": {"fields": [
			{"name": "sequence", "type": "INTEGER", "mode": "REQUIRED"},
			{"name": "start", "type": "STRING", "mode": "NULLABLE"},
			{"name": "end", "type": "STRING", "mode": "NULLABLE"},
			{"name": "script", "type": "STRING", "mode": "NULLABLE"},
			{"name": "shots", "type": "RECORD", "mode": "REPEATED", "fields": [
				{"name": "index", "type": "INTEGER", "mode": "NULLABLE"},
				{"name": "description", "type": "STRING", "mode": "NULLABLE"},
				{"name": "transcript", "type": "STRING", "mode": "NULLABLE"},
				{"name": "transcript_continues_prev", "type": "BOOLEAN", "mode": "NULLABLE"},
				{"name": "transcript_continues_next", "type": "BOOLEAN", "mode": "NULLABLE"}
			]}
		]},
		"rows": [
			{"f": [
				{"v": "1"}, {"v": "00:00:00"}, {"v": "00:00:05"}, {"v": "Legacy segment"},
				{"v": [{"v": {"f": [{"v": "1"}, {"v": "Hallway."}, {"v": null}, {"v": null}, {"v": null}]}}]}
			]},
			{"f": [
				{"v": "2"}, {"v": "00:00:05"}, {"v": "00:00:10"}, {"v": "Current segment"},
				{"v": [{"v": {"f": [{"v": "1"}, {"v": "Kitchen."}, {"v": "Coffee is ready."}, {"v": "false"}, {"v": "true"}]}}]}
			]}
		]
	}`
	it := fakeIterator(t, payload)

	legacy, err := ScanSegmentRow(it)
	if err != nil {
		t.Fatalf("ScanSegmentRow(legacy): %v", err)
	}
	if legacy.SequenceNumber != 1 || len(legacy.Shots) != 1 {
		t.Fatalf("unexpected legacy segment: %+v", legacy)
	}
	if lsh := legacy.Shots[0]; lsh.Description != "Hallway." || lsh.Transcript != "" || lsh.TranscriptContinuesPrev || lsh.TranscriptContinuesNext {
		t.Errorf("unexpected legacy shot: %+v", *lsh)
	}

	cur, err := ScanSegmentRow(it)
	if err != nil {
		t.Fatalf("ScanSegmentRow(current): %v", err)
	}
	if cur.SequenceNumber != 2 || len(cur.Shots) != 1 {
		t.Fatalf("unexpected current segment: %+v", cur)
	}
	if csh := cur.Shots[0]; csh.Description != "Kitchen." || csh.Transcript != "Coffee is ready." || csh.TranscriptContinuesPrev || !csh.TranscriptContinuesNext {
		t.Errorf("unexpected current shot: %+v", *csh)
	}

	if got, err := ScanSegmentRow(it); !errors.Is(err, iterator.Done) || got != nil {
		t.Fatalf("after end: got (%v, %v), want (nil, iterator.Done)", got, err)
	}
}
