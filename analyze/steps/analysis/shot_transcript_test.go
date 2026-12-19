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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

func TestSliceShotTranscript(t *testing.T) {
	t.Run("empty or invalid span", func(t *testing.T) {
		words := []Word{{Text: "hello", StartMs: 100, EndMs: 400}}
		utts := []Utterance{{ID: "U1", StartMs: 100, EndMs: 400, Text: "hello"}}

		if txt, cp, cn := sliceShotTranscript(nil, utts, 0, 1000, false); txt != "" || cp || cn {
			t.Errorf("nil words: got (%q, %v, %v)", txt, cp, cn)
		}
		if txt, cp, cn := sliceShotTranscript(words, utts, 500, 500, true); txt != "" || cp || cn {
			t.Errorf("zero span: got (%q, %v, %v)", txt, cp, cn)
		}
		if txt, cp, cn := sliceShotTranscript(words, utts, 800, 200, true); txt != "" || cp || cn {
			t.Errorf("inverted span: got (%q, %v, %v)", txt, cp, cn)
		}
		blank := []Word{{Text: "  ", StartMs: 100, EndMs: 200}, {Text: "\t", StartMs: 300, EndMs: 400}}
		if txt, cp, cn := sliceShotTranscript(blank, utts, 0, 1000, false); txt != "" || cp || cn {
			t.Errorf("blank words: got (%q, %v, %v)", txt, cp, cn)
		}
	})

	t.Run("exact single-shot utterance trims words", func(t *testing.T) {
		words := []Word{
			{Text: " Good ", StartMs: 100, EndMs: 300, Speaker: "S1"},
			{Text: "  ", StartMs: 310, EndMs: 320, Speaker: "S1"},
			{Text: "morning.", StartMs: 350, EndMs: 700, Speaker: "S1"},
		}
		utts := []Utterance{{ID: "U1", StartMs: 100, EndMs: 700, Speaker: "S1", Text: "Good morning."}}

		txt, cp, cn := sliceShotTranscript(words, utts, 0, 1000, false)
		if txt != "Good morning." || cp || cn {
			t.Errorf("got (%q, %v, %v), want (%q, false, false)", txt, cp, cn, "Good morning.")
		}
	})

	t.Run("midpoint boundary tie-breaking and zero-duration words", func(t *testing.T) {
		words := []Word{
			{Text: "before", StartMs: 799, EndMs: 1200}, // mid = 999 -> shot 1
			{Text: "exact", StartMs: 800, EndMs: 1200},  // mid = 1000 -> shot 2
			{Text: "point", StartMs: 1000, EndMs: 1000}, // mid = 1000 -> shot 2
		}
		t1, _, _ := sliceShotTranscript(words, nil, 0, 1000, false)
		t2, _, _ := sliceShotTranscript(words, nil, 1000, 2000, false)
		if t1 != "before" {
			t.Errorf("shot 1 = %q, want %q", t1, "before")
		}
		if t2 != "exact point" {
			t.Errorf("shot 2 = %q, want %q", t2, "exact point")
		}
	})

	t.Run("final shot inclusive end", func(t *testing.T) {
		words := []Word{
			{Text: "last", StartMs: 1800, EndMs: 2200, Speaker: "S1"}, // mid = 2000
			{Text: "dot", StartMs: 2000, EndMs: 2000, Speaker: "S1"},  // mid = 2000
		}
		utts := []Utterance{{ID: "U1", StartMs: 1800, EndMs: 2200, Speaker: "S1", Text: "last dot"}}

		if txt, cp, cn := sliceShotTranscript(words, utts, 1000, 2000, false); txt != "" || cp || cn {
			t.Errorf("non-final: got (%q, %v, %v), want empty", txt, cp, cn)
		}
		if txt, cp, cn := sliceShotTranscript(words, utts, 1000, 2000, true); txt != "last dot" || cp || cn {
			t.Errorf("final: got (%q, %v, %v), want (%q, false, false)", txt, cp, cn, "last dot")
		}

		// With an extra word strictly past endMs, continuesNext is true even on includeEnd.
		words = append(words, Word{Text: "extra", StartMs: 2001, EndMs: 2300, Speaker: "S1"})
		utts[0].EndMs = 2300
		if txt, cp, cn := sliceShotTranscript(words, utts, 1000, 2000, true); txt != "last dot" || cp || !cn {
			t.Errorf("final with trailing spillover: got (%q, %v, %v), want (%q, false, true)", txt, cp, cn, "last dot")
		}
	})

	t.Run("cross-cut utterance across three shots", func(t *testing.T) {
		words := []Word{
			{Text: "we", StartMs: 200, EndMs: 400, Speaker: "S1"},
			{Text: "leave", StartMs: 500, EndMs: 800, Speaker: "S1"},
			{Text: "at", StartMs: 1100, EndMs: 1300, Speaker: "S1"},
			{Text: "dawn", StartMs: 2200, EndMs: 2600, Speaker: "S1"},
		}
		utts := []Utterance{{ID: "U1", StartMs: 200, EndMs: 2600, Speaker: "S1", Text: "we leave at dawn"}}

		t1, p1, n1 := sliceShotTranscript(words, utts, 0, 1000, false)
		t2, p2, n2 := sliceShotTranscript(words, utts, 1000, 2000, false)
		t3, p3, n3 := sliceShotTranscript(words, utts, 2000, 3000, true)

		if t1 != "we leave" || p1 || !n1 {
			t.Errorf("shot 1: got (%q, %v, %v), want (we leave, false, true)", t1, p1, n1)
		}
		if t2 != "at" || !p2 || !n2 {
			t.Errorf("shot 2: got (%q, %v, %v), want (at, true, true)", t2, p2, n2)
		}
		if t3 != "dawn" || !p3 || n3 {
			t.Errorf("shot 3: got (%q, %v, %v), want (dawn, true, false)", t3, p3, n3)
		}
	})

	t.Run("single word straddling boundary without prior word does not continue", func(t *testing.T) {
		words := []Word{
			{Text: "start", StartMs: 900, EndMs: 1200, Speaker: "S1"}, // mid = 1050
		}
		utts := []Utterance{{ID: "U1", StartMs: 900, EndMs: 1200, Speaker: "S1", Text: "start"}}

		txt, cp, cn := sliceShotTranscript(words, utts, 1000, 2000, false)
		if txt != "start" || cp || cn {
			t.Errorf("got (%q, %v, %v), want (start, false, false)", txt, cp, cn)
		}
	})

	t.Run("silent reaction shot between two halves of an utterance", func(t *testing.T) {
		words := []Word{
			{Text: "wait", StartMs: 100, EndMs: 400, Speaker: "S1"},
			{Text: "here", StartMs: 3100, EndMs: 3400, Speaker: "S1"},
		}
		utts := []Utterance{{ID: "U1", StartMs: 100, EndMs: 3400, Speaker: "S1", Text: "wait here"}}

		txt, cp, cn := sliceShotTranscript(words, utts, 1000, 2500, false)
		if txt != "" || cp || cn {
			t.Errorf("silent shot: got (%q, %v, %v), want empty false/false", txt, cp, cn)
		}
		// Flanking shots still see the utterance continuing across the silent reaction shot.
		if t1, p1, n1 := sliceShotTranscript(words, utts, 0, 1000, false); t1 != "wait" || p1 || !n1 {
			t.Errorf("shot 1: got (%q, %v, %v), want (wait, false, true)", t1, p1, n1)
		}
		if t3, p3, n3 := sliceShotTranscript(words, utts, 2500, 4000, true); t3 != "here" || !p3 || n3 {
			t.Errorf("shot 3: got (%q, %v, %v), want (here, true, false)", t3, p3, n3)
		}
	})

	t.Run("distinct speakers and blank utterances do not falsely link", func(t *testing.T) {
		words := []Word{
			{Text: "hi", StartMs: 100, EndMs: 500, Speaker: "S1"},
			{Text: "hey", StartMs: 1100, EndMs: 1500, Speaker: "S2"},
		}
		utts := []Utterance{
			{ID: "U1", StartMs: 100, EndMs: 1600, Speaker: "S1", Text: "hi"},
			{ID: "U2", StartMs: 1100, EndMs: 1500, Speaker: "S2", Text: "hey"},
			{ID: "U3", StartMs: 0, EndMs: 2000, Text: "   "},
		}
		if txt, cp, cn := sliceShotTranscript(words, utts, 1000, 2000, true); txt != "hey" || cp || cn {
			t.Errorf("got (%q, %v, %v), want (hey, false, false)", txt, cp, cn)
		}
	})
}

func TestApplyShotTranscriptsDisjointnessAndOrdering(t *testing.T) {
	// Words spanning interior shot boundary (2000), segment boundary (5000),
	// and final media end (10000).
	words := []Word{
		{Text: "one", StartMs: 0, EndMs: 0},          // mid 0
		{Text: "two", StartMs: 1000, EndMs: 1400},    // mid 1200
		{Text: "three", StartMs: 1800, EndMs: 2200},  // mid 2000 (shot boundary)
		{Text: "four", StartMs: 4000, EndMs: 4600},   // mid 4300
		{Text: "five", StartMs: 4800, EndMs: 5200},   // mid 5000 (segment boundary)
		{Text: "six", StartMs: 7000, EndMs: 7400},    // mid 7200
		{Text: "seven", StartMs: 9800, EndMs: 10200}, // mid 10000 (final end)
		{Text: "eight", StartMs: 10000, EndMs: 10000},
	}
	utts := []Utterance{
		{ID: "U1", StartMs: 0, EndMs: 5200, Text: "one two three four five"},
		{ID: "U2", StartMs: 7000, EndMs: 10200, Text: "six seven eight"},
	}

	seg1 := &model.Segment{
		SequenceNumber: 1,
		StartMs:        0,
		EndMs:          5000,
		Shots: []*model.Shot{
			{Index: 1, StartMs: 0, EndMs: 2000},
			{Index: 2, StartMs: 2000, EndMs: 5000},
		},
	}
	seg2 := &model.Segment{
		SequenceNumber: 2,
		StartMs:        5000,
		EndMs:          10000,
		Shots: []*model.Shot{
			{Index: 1, StartMs: 5000, EndMs: 8000},
			{Index: 2, StartMs: 8000, EndMs: 10000},
		},
	}

	// Pass segments out of chronological order to verify lastShot selection.
	applyShotTranscripts([]*model.Segment{seg2, nil, seg1}, words, utts)

	var collected []string
	for _, seg := range []*model.Segment{seg1, seg2} {
		for _, sh := range seg.Shots {
			if sh.Transcript != "" {
				collected = append(collected, strings.Fields(sh.Transcript)...)
			}
		}
	}
	wantAll := "one two three four five six seven eight"
	if got := strings.Join(collected, " "); got != wantAll {
		t.Fatalf("disjointness violated: got %q, want %q", got, wantAll)
	}
	if len(collected) != len(words) {
		t.Fatalf("word count = %d, want %d", len(collected), len(words))
	}

	// Segment boundary word "five" (mid=5000) lands only in seg2 shot 1.
	if seg1.Shots[1].Transcript != "three four" || !seg1.Shots[1].TranscriptContinuesPrev || !seg1.Shots[1].TranscriptContinuesNext {
		t.Errorf("seg1 shot 2 = %+v", *seg1.Shots[1])
	}
	if seg2.Shots[0].Transcript != "five six" || !seg2.Shots[0].TranscriptContinuesPrev || !seg2.Shots[0].TranscriptContinuesNext {
		t.Errorf("seg2 shot 1 = %+v", *seg2.Shots[0])
	}
	if seg2.Shots[1].Transcript != "seven eight" || !seg2.Shots[1].TranscriptContinuesPrev || seg2.Shots[1].TranscriptContinuesNext {
		t.Errorf("seg2 shot 2 = %+v", *seg2.Shots[1])
	}

	// Empty words leaves shots untouched.
	untouched := &model.Segment{Shots: []*model.Shot{{Index: 1, StartMs: 0, EndMs: 1000}}}
	applyShotTranscripts([]*model.Segment{untouched}, nil, utts)
	if untouched.Shots[0].Transcript != "" || untouched.Shots[0].TranscriptContinuesPrev || untouched.Shots[0].TranscriptContinuesNext {
		t.Errorf("empty words modified shot: %+v", *untouched.Shots[0])
	}
}

func TestAnalysisScanMediaRowLegacyNull(t *testing.T) {
	payload := `{
		"jobComplete": true,
		"jobReference": {"projectId": "p", "jobId": "j1"},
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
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

	it, err := client.Query("SELECT * FROM t").Read(ctx)
	if err != nil {
		t.Fatalf("Query.Read: %v", err)
	}

	legacy, err := scanMediaRow(it)
	if err != nil {
		t.Fatalf("scanMediaRow(legacy): %v", err)
	}
	if legacy.Id != "legacy" || legacy.ShotGrammarVocab != "" || len(legacy.Segments) != 1 || len(legacy.Segments[0].Shots) != 1 {
		t.Fatalf("unexpected legacy media: %+v", legacy)
	}
	lsh := legacy.Segments[0].Shots[0]
	if lsh.Description != "Desk lamp." || lsh.Transcript != "" || lsh.TranscriptContinuesPrev || lsh.TranscriptContinuesNext {
		t.Errorf("unexpected legacy shot: %+v", *lsh)
	}

	cur, err := scanMediaRow(it)
	if err != nil {
		t.Fatalf("scanMediaRow(current): %v", err)
	}
	csh := cur.Segments[0].Shots[0]
	if cur.ShotGrammarVocab != model.ShotGrammarVocabVersion || csh.Transcript != "Turn it on." || !csh.TranscriptContinuesPrev || csh.TranscriptContinuesNext {
		t.Errorf("unexpected current shot: %+v", *csh)
	}
	// Verify the scanned shot flows directly into FormatShotEmbedText with Spoken:.
	if got := model.FormatShotEmbedText(csh); got != "Desk lamp.\nSpoken: Turn it on." {
		t.Errorf("FormatShotEmbedText = %q", got)
	}

	if _, err := scanMediaRow(it); !errors.Is(err, iterator.Done) {
		t.Fatalf("expected iterator.Done, got %v", err)
	}
}
