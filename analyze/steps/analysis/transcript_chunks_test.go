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
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"google.golang.org/genai"
)

func words(starts ...int64) []Word {
	var out []Word
	for _, s := range starts {
		out = append(out, Word{Text: fmt.Sprintf("w%d", s), StartMs: s, EndMs: s + 400})
	}
	return out
}

// dense returns word starts every 10 s from from to to (inclusive).
func dense(from, to int64) []int64 {
	var out []int64
	for s := from; s <= to; s += 10_000 {
		out = append(out, s)
	}
	return out
}

func TestSuspiciousSpans(t *testing.T) {
	c := Interval{0, 840_000}
	cat := func(parts ...[]int64) []Word { return words(slices.Concat(parts...)...) }
	tests := []struct {
		name     string
		words    []Word
		finish   string
		silences []Interval
		want     []Interval
	}{
		{"complete chunk", cat(dense(1_000, 831_000), []int64{838_500}), "STOP", nil, nil},
		{"long tail without words after the last word", cat(dense(1_000, 31_000)), "STOP", nil, []Interval{{31_400, 840_000}}},
		{"tail mostly covered by silence is accepted", cat(dense(1_000, 31_000)), "STOP", []Interval{{31_000, 600_000}}, nil},
		{"finish reason other than STOP re-requests the tail", cat(dense(1_000, 801_000)), "MAX_TOKENS", nil, []Interval{{801_400, 840_000}}},
		{"tail shorter than 2 s is not worth a request", cat(dense(1_000, 831_000), []int64{838_500}), "MAX_TOKENS", nil, nil},
		{"gap of more than 60 s between words", cat(dense(1_000, 31_000), dense(101_000, 831_000), []int64{838_500}), "STOP", nil, []Interval{{31_400, 101_000}}},
		{"gap of exactly 60 s is fine", cat(dense(1_000, 31_000), dense(91_400, 831_400), []int64{838_500}), "STOP", nil, nil},
		{"long head gap before the first word", cat(dense(70_000, 830_000), []int64{838_500}), "STOP", nil, []Interval{{0, 70_000}}},
		{"no words at all", nil, "STOP", nil, []Interval{{0, 840_000}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := suspiciousSpans(c, tc.words, tc.finish, tc.silences)
			if !slices.Equal(got, tc.want) {
				t.Errorf("suspiciousSpans(%v, finish=%q, silences=%v) = %v, want %v", c, tc.finish, tc.silences, got, tc.want)
			}
		})
	}
}

// scriptedTranscriber returns queued results and records the requested spans.
type scriptedTranscriber struct {
	results []ChunkResult
	errs    []error
	spans   []Interval
}

func (s *scriptedTranscriber) Transcribe(_ context.Context, span Interval, quick bool) (ChunkResult, error) {
	if quick != (len(s.spans) > 0) {
		return ChunkResult{}, fmt.Errorf("Transcribe call %d for span %v: quick = %v, want %v", len(s.spans)+1, span, quick, len(s.spans) > 0)
	}
	i := len(s.spans)
	s.spans = append(s.spans, span)
	if i >= len(s.results) {
		return ChunkResult{}, fmt.Errorf("unexpected Transcribe call %d for span %v", i+1, span)
	}
	return s.results[i], s.errs[i]
}

func TestTranscribeComplete(t *testing.T) {
	c := Interval{825_000, 1_559_000}
	errUnavailable := errors.New("503")
	fewWords := []int64{826_000, 826_500, 827_000} // speech at the start, then nothing
	tests := []struct {
		name          string
		tr            *scriptedTranscriber
		wantErr       bool
		wantSpans     []Interval // requested spans, in order
		wantStarts    []int64    // start times of the returned words
		wantNonSpeech []Interval
		wantUnchecked []Interval
	}{
		{
			name:       "complete on the first request",
			tr:         &scriptedTranscriber{results: []ChunkResult{{Words: words(dense(826_000, 1_556_000)...), FinishReason: "STOP"}}, errs: []error{nil}},
			wantSpans:  []Interval{c},
			wantStarts: dense(826_000, 1_556_000),
		},
		{
			// Words stop at about 846 s although speech continues; the tail re-request returns the rest.
			name: "stopped early: tail re-requested and merged",
			tr: &scriptedTranscriber{
				results: []ChunkResult{{Words: words(dense(826_000, 846_000)...), FinishReason: "STOP"}, {Words: words(dense(870_000, 1_520_000)...), FinishReason: "STOP"}},
				errs:    []error{nil, nil},
			},
			wantSpans:  []Interval{c, {846_400, 1_559_000}},
			wantStarts: slices.Concat(dense(826_000, 846_000), dense(870_000, 1_520_000)),
		},
		{
			name:          "re-request without words: accepted as non-speech",
			tr:            &scriptedTranscriber{results: []ChunkResult{{Words: words(fewWords...), FinishReason: "STOP"}, {}}, errs: []error{nil, nil}},
			wantSpans:     []Interval{c, {827_400, 1_559_000}},
			wantStarts:    fewWords,
			wantNonSpeech: []Interval{{827_400, 1_559_000}},
		},
		{
			name:       "words outside the re-requested span are ignored",
			tr:         &scriptedTranscriber{results: []ChunkResult{{Words: words(fewWords...), FinishReason: "STOP"}, {Words: words(100, 900_000)}}, errs: []error{nil, nil}},
			wantSpans:  []Interval{c, {827_400, 1_559_000}},
			wantStarts: append(slices.Clone(fewWords), 900_000),
		},
		{
			// Music or ambience: the model finished normally with no words; the
			// chunk isn't paid for twice.
			name:          "no words, finished normally: not re-requested, whole chunk non-speech",
			tr:            &scriptedTranscriber{results: []ChunkResult{{FinishReason: "STOP"}}, errs: []error{nil}},
			wantSpans:     []Interval{c},
			wantNonSpeech: []Interval{c},
		},
		{
			name:          "no words, finish reason not reported: not re-requested",
			tr:            &scriptedTranscriber{results: []ChunkResult{{}}, errs: []error{nil}},
			wantSpans:     []Interval{c},
			wantNonSpeech: []Interval{c},
		},
		{
			// Two words and then STOP may be speech cut off early, so the rest is checked.
			name:          "two words then STOP: tail still re-requested",
			tr:            &scriptedTranscriber{results: []ChunkResult{{Words: words(826_000, 826_500), FinishReason: "STOP"}, {}}, errs: []error{nil, nil}},
			wantSpans:     []Interval{c, {826_900, 1_559_000}},
			wantStarts:    []int64{826_000, 826_500},
			wantNonSpeech: []Interval{{826_900, 1_559_000}},
		},
		{
			// Stopped early (for example MAX_TOKENS) before any word: the rest is still requested.
			name:       "no words, stopped early: tail re-requested",
			tr:         &scriptedTranscriber{results: []ChunkResult{{FinishReason: "MAX_TOKENS"}, {Words: words(dense(830_000, 850_000)...)}}, errs: []error{nil, nil}},
			wantSpans:  []Interval{c, c},
			wantStarts: dense(830_000, 850_000),
		},
		{
			name:      "first request fails",
			tr:        &scriptedTranscriber{results: []ChunkResult{{}}, errs: []error{errUnavailable}},
			wantErr:   true,
			wantSpans: []Interval{c},
		},
		{
			// Re-requests are best effort: the main words are kept and the span is reported.
			name:          "re-request fails: main words kept, span unchecked",
			tr:            &scriptedTranscriber{results: []ChunkResult{{Words: words(fewWords...), FinishReason: "STOP"}, {}}, errs: []error{nil, errUnavailable}},
			wantSpans:     []Interval{c, {827_400, 1_559_000}},
			wantStarts:    fewWords,
			wantUnchecked: []Interval{{827_400, 1_559_000}},
		},
		{
			name: "one of two re-requests fails: the other is still merged",
			tr: &scriptedTranscriber{
				results: []ChunkResult{{Words: words(slices.Concat(dense(826_000, 846_000), dense(1_000_000, 1_100_000), dense(1_200_000, 1_550_000))...), FinishReason: "STOP"}, {}, {Words: words(1_150_000)}},
				errs:    []error{nil, errUnavailable, nil},
			},
			wantSpans:     []Interval{c, {846_400, 1_000_000}, {1_100_400, 1_200_000}},
			wantStarts:    slices.Concat(dense(826_000, 846_000), dense(1_000_000, 1_100_000), []int64{1_150_000}, dense(1_200_000, 1_550_000)),
			wantUnchecked: []Interval{{846_400, 1_000_000}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := transcribeComplete(context.Background(), tc.tr, c, nil)
			var starts []int64
			for _, w := range res.Words {
				starts = append(starts, w.StartMs)
			}
			if (err != nil) != tc.wantErr || !slices.Equal(tc.tr.spans, tc.wantSpans) || !slices.Equal(starts, tc.wantStarts) ||
				!slices.Equal(res.NonSpeech, tc.wantNonSpeech) || !slices.Equal(res.Unchecked, tc.wantUnchecked) {
				t.Errorf("transcribeComplete() = word starts %v, non-speech %v, unchecked %v, err %v, requested %v; want %v, %v, %v, error=%v, requested %v",
					starts, res.NonSpeech, res.Unchecked, err, tc.tr.spans, tc.wantStarts, tc.wantNonSpeech, tc.wantUnchecked, tc.wantErr, tc.wantSpans)
			}
		})
	}
}

// cancellingTranscriber returns words for the main request, then cancels the
// context and fails the re-request, like a job that is shutting down.
type cancellingTranscriber struct{ cancel context.CancelFunc }

func (c *cancellingTranscriber) Transcribe(_ context.Context, span Interval, quick bool) (ChunkResult, error) {
	if !quick {
		return ChunkResult{Words: words(826_000), FinishReason: "STOP"}, nil
	}
	c.cancel()
	return ChunkResult{}, context.Canceled
}

func TestTranscribeCompleteCancelledDuringRerequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := transcribeComplete(ctx, &cancellingTranscriber{cancel: cancel}, Interval{825_000, 1_559_000}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("transcribeComplete(cancelled during re-request) error = %v, want context.Canceled", err)
	}
}

func TestTranscribeCompleteRepetitionLoop(t *testing.T) {
	c := Interval{0, 60_000}
	before := words(dense(1_000, 20_000)...)
	after := words(dense(35_000, 55_000)...)
	// 15 "ah" words spanning 22_000..29_100 ms (7.1 s >= minRerequestMs).
	loop := repeatPhrase([]string{"ah"}, 15, 22_000, 500)
	loopSpan := Interval{22_000, 29_100}
	mainWords := slices.Concat(before, loop, after)

	t.Run("re-request also loops: dropped and marked unchecked", func(t *testing.T) {
		tr := &scriptedTranscriber{
			results: []ChunkResult{
				{Words: mainWords, FinishReason: "STOP"},
				{Words: repeatPhrase([]string{"oh"}, 15, 22_500, 400), FinishReason: "STOP"},
			},
			errs: []error{nil, nil},
		}
		res, err := transcribeComplete(context.Background(), tr, c, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		if want := []Interval{c, loopSpan}; !slices.Equal(tr.spans, want) {
			t.Errorf("requested spans = %v, want %v", tr.spans, want)
		}
		if want := []Interval{loopSpan}; !slices.Equal(res.Unchecked, want) {
			t.Errorf("unchecked = %v, want %v", res.Unchecked, want)
		}
		if res.Repetitions != 30 {
			t.Errorf("Repetitions = %d, want 30", res.Repetitions)
		}
		wantKept := len(before) + len(after)
		if len(res.Words) != wantKept {
			t.Errorf("kept %d words, want %d (surrounding speech preserved)", len(res.Words), wantKept)
		}
		// Assembling carries chunk-level Repetitions without double-counting and marks partial.
		a := assembleTranscript([]chunkOutcome{{Interval: c, Words: res.Words, Repetitions: res.Repetitions, Unchecked: res.Unchecked}}, 60_000)
		if a.Report.Repetitions != 30 || a.Status != TranscriptPartial {
			t.Errorf("assembleTranscript() Repetitions=%d, Status=%q; want 30, %q", a.Report.Repetitions, a.Status, TranscriptPartial)
		}
	})

	t.Run("re-request returns clean speech: merged in", func(t *testing.T) {
		tr := &scriptedTranscriber{
			results: []ChunkResult{
				{Words: mainWords, FinishReason: "STOP"},
				{Words: words(24_000, 26_000), FinishReason: "STOP"},
			},
			errs: []error{nil, nil},
		}
		res, err := transcribeComplete(context.Background(), tr, c, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		if len(res.Unchecked) != 0 || res.Repetitions != 15 || len(res.Words) != len(before)+2+len(after) {
			t.Errorf("got unchecked=%v, Repetitions=%d, words=%d; want nil, 15, %d",
				res.Unchecked, res.Repetitions, len(res.Words), len(before)+2+len(after))
		}
	})

	t.Run("re-request fails: dropped and marked unchecked", func(t *testing.T) {
		tr := &scriptedTranscriber{
			results: []ChunkResult{{Words: mainWords, FinishReason: "STOP"}, {}},
			errs:    []error{nil, errors.New("503")},
		}
		res, err := transcribeComplete(context.Background(), tr, c, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		if want := []Interval{loopSpan}; !slices.Equal(res.Unchecked, want) || res.Repetitions != 15 || len(res.Words) != len(before)+len(after) {
			t.Errorf("got unchecked=%v, Repetitions=%d, words=%d; want %v, 15, %d",
				res.Unchecked, res.Repetitions, len(res.Words), want, len(before)+len(after))
		}
	})

	t.Run("loop inside a long tail gap merges into one re-request", func(t *testing.T) {
		longChunk := Interval{0, 200_000}
		sparse := slices.Concat(words(10_000), repeatPhrase([]string{"ah"}, 15, 22_000, 500))
		tr := &scriptedTranscriber{
			results: []ChunkResult{{Words: sparse, FinishReason: "STOP"}, {FinishReason: "STOP"}},
			errs:    []error{nil, nil},
		}
		res, err := transcribeComplete(context.Background(), tr, longChunk, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		wantSpan := Interval{10_400, 200_000}
		if want := []Interval{longChunk, wantSpan}; !slices.Equal(tr.spans, want) {
			t.Errorf("requested spans = %v, want %v", tr.spans, want)
		}
		if want := []Interval{wantSpan}; !slices.Equal(res.NonSpeech, want) || len(res.Words) != 1 || res.Repetitions != 15 {
			t.Errorf("got non-speech=%v, words=%d, Repetitions=%d; want %v, 1, 15", res.NonSpeech, len(res.Words), res.Repetitions, want)
		}
	})

	t.Run("short loop span (< 2 s) is dropped without re-request or unchecked", func(t *testing.T) {
		shortLoop := make([]Word, 21)
		for i := range shortLoop {
			s := int64(22_000 + i*25) // 500 ms zero-duration burst (< minRerequestMs)
			shortLoop[i] = Word{Text: fmt.Sprintf("z%d", i), StartMs: s, EndMs: s}
		}
		tr := &scriptedTranscriber{
			results: []ChunkResult{{Words: slices.Concat(before, shortLoop, after), FinishReason: "STOP"}},
			errs:    []error{nil},
		}
		res, err := transcribeComplete(context.Background(), tr, c, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		if len(tr.spans) != 1 || len(res.Unchecked) != 0 || res.Repetitions != 21 || len(res.Words) != len(before)+len(after) {
			t.Errorf("got spans=%v, unchecked=%v, Repetitions=%d, words=%d; want 1 span, nil, 21, %d",
				tr.spans, res.Unchecked, res.Repetitions, len(res.Words), len(before)+len(after))
		}
	})

	t.Run("merged tail re-request keeps clean words and marks only looping sub-span unchecked", func(t *testing.T) {
		longChunk := Interval{0, 200_000}
		sparse := slices.Concat(words(10_000), repeatPhrase([]string{"ah"}, 15, 22_000, 500))
		cleanBefore := words(dense(15_000, 95_000)...)
		cleanAfter := words(dense(125_000, 195_000)...)
		cleanTail := slices.Concat(cleanBefore, cleanAfter)
		// Include an overlapping duplicate in the re-request alongside a localized loop.
		cleanWithDup := append(slices.Clone(cleanTail), Word{Text: cleanBefore[0].Text, StartMs: cleanBefore[0].StartMs + 20, EndMs: cleanBefore[0].EndMs})
		localizedLoop := repeatPhrase([]string{"oh"}, 15, 110_000, 500) // [110_000, 117_100]
		tr := &scriptedTranscriber{
			results: []ChunkResult{
				{Words: sparse, FinishReason: "STOP"},
				{Words: slices.Concat(cleanWithDup, localizedLoop), FinishReason: "STOP"},
			},
			errs: []error{nil, nil},
		}
		res, err := transcribeComplete(context.Background(), tr, longChunk, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		wantUnchecked := []Interval{{110_000, 117_100}}
		if !slices.Equal(res.Unchecked, wantUnchecked) || res.Duplicates != 1 || res.Repetitions != 30 || len(res.Words) != 1+len(cleanTail) {
			t.Errorf("got unchecked=%v, Duplicates=%d, Repetitions=%d, words=%d; want %v, 1, 30, %d",
				res.Unchecked, res.Duplicates, res.Repetitions, len(res.Words), wantUnchecked, 1+len(cleanTail))
		}
	})

	t.Run("excited 2-gram x8 is kept without re-request", func(t *testing.T) {
		excited := repeatPhrase([]string{"We", "won,"}, 8, 22_000, 340) // 16 words across ~5.2 s
		for i := range excited {
			if i%2 == 0 {
				excited[i].EndMs = excited[i].StartMs + 220
			} else {
				excited[i].EndMs = excited[i].StartMs + 300
			}
		}
		all := slices.Concat(before, excited, after)
		tr := &scriptedTranscriber{
			results: []ChunkResult{{Words: all, FinishReason: "STOP"}},
			errs:    []error{nil},
		}
		res, err := transcribeComplete(context.Background(), tr, c, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		if len(tr.spans) != 1 || len(res.Unchecked) != 0 || res.Repetitions != 0 || len(res.Words) != len(all) {
			t.Errorf("got spans=%v, unchecked=%v, Repetitions=%d, words=%d; want 1 span, nil, 0, %d",
				tr.spans, res.Unchecked, res.Repetitions, len(res.Words), len(all))
		}
	})
}

func TestTranscribeCompleteOverlappingDuplicates(t *testing.T) {
	t.Run("MAX_TOKENS chunk and re-request dedup without double-counting on assemble", func(t *testing.T) {
		c := Interval{1_800_000, 1_900_000}
		mainWords := []Word{
			{Text: "worse,", StartMs: 1_880_218, EndMs: 1_880_518},
			{Text: "worse,", StartMs: 1_880_218, EndMs: 1_880_518},
			{Text: "worse,", StartMs: 1_880_118, EndMs: 1_880_518},
			{Text: "worse,", StartMs: 1_880_218, EndMs: 1_880_518},
			{Text: "worse,", StartMs: 1_880_218, EndMs: 1_880_518},
		}
		// Add words across the head so only the MAX_TOKENS tail is re-requested.
		head := words(dense(1_805_000, 1_865_000)...)
		tail := []Word{
			{Text: "done", StartMs: 1_885_000, EndMs: 1_885_300},
			{Text: "done", StartMs: 1_885_000, EndMs: 1_885_300},
			{Text: "done", StartMs: 1_885_050, EndMs: 1_885_300},
		}
		tr := &scriptedTranscriber{
			results: []ChunkResult{
				{Words: slices.Concat(head, mainWords), FinishReason: "MAX_TOKENS"},
				{Words: tail, FinishReason: "STOP"},
			},
			errs: []error{nil, nil},
		}
		res, err := transcribeComplete(context.Background(), tr, c, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		if res.Duplicates != 6 || len(res.Words) != len(head)+2 {
			t.Errorf("got Duplicates=%d, words=%d; want 6, %d", res.Duplicates, len(res.Words), len(head)+2)
		}
		a := assembleTranscript([]chunkOutcome{{
			Interval:    Interval{0, 1_900_000},
			Words:       res.Words,
			Duplicates:  res.Duplicates,
			Repetitions: res.Repetitions,
		}}, 1_900_000)
		if a.Report.Duplicates != 6 || len(a.Words) != len(head)+2 {
			t.Errorf("assembleTranscript() Duplicates=%d, words=%d; want 6, %d", a.Report.Duplicates, len(a.Words), len(head)+2)
		}
	})

	t.Run("re-request overlapping surviving boundary word is collapsed", func(t *testing.T) {
		c := Interval{0, 60_000}
		before := append(words(dense(1_000, 20_000)...), Word{Text: "hey", StartMs: 21_950, EndMs: 22_300})
		loop := repeatPhrase([]string{"ah"}, 15, 22_000, 500) // dropped: [22_000, 29_100)
		after := words(dense(35_000, 55_000)...)
		tr := &scriptedTranscriber{
			results: []ChunkResult{
				{Words: slices.Concat(before, loop, after), FinishReason: "STOP"},
				{Words: []Word{{Text: "Hey,", StartMs: 22_000, EndMs: 22_300}, {Text: "there", StartMs: 22_400, EndMs: 22_700}}, FinishReason: "STOP"},
			},
			errs: []error{nil, nil},
		}
		res, err := transcribeComplete(context.Background(), tr, c, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		if res.Duplicates != 1 || res.Repetitions != 15 || len(res.Words) != len(before)+1+len(after) {
			t.Errorf("got Duplicates=%d, Repetitions=%d, words=%d; want 1, 15, %d",
				res.Duplicates, res.Repetitions, len(res.Words), len(before)+1+len(after))
		}
		a := assembleTranscript([]chunkOutcome{{
			Interval:    c,
			Words:       res.Words,
			Duplicates:  res.Duplicates,
			Repetitions: res.Repetitions,
		}}, 60_000)
		if a.Report.Duplicates != 1 || a.Report.Repetitions != 15 {
			t.Errorf("assembleTranscript() report=%+v; want Duplicates=1, Repetitions=15", a.Report)
		}
	})

	t.Run("stored chunk duplicates and seam duplicate both count once", func(t *testing.T) {
		chunks := []chunkOutcome{
			{
				Interval: Interval{0, 100_000},
				Words: []Word{
					{Text: "echo", StartMs: 10_000, EndMs: 10_200},
					{Text: "echo", StartMs: 10_000, EndMs: 10_200}, // caught in applyGuards
					{Text: "seam", StartMs: 92_400, EndMs: 92_550},
				},
			},
			{
				Interval: Interval{85_000, 200_000},
				Words: []Word{
					{Text: "seam", StartMs: 92_500, EndMs: 92_650}, // caught in stitchChunks (100 ms < 200 ms)
					{Text: "tail", StartMs: 110_000, EndMs: 110_200},
				},
			},
		}
		a := assembleTranscript(chunks, 200_000)
		if a.Report.Duplicates != 2 || len(a.Words) != 3 {
			t.Errorf("assembleTranscript() Duplicates=%d, words=%+v; want 2, 3 words", a.Report.Duplicates, a.Words)
		}
	})

	t.Run("16 overlapping identical copies in 300 ms collapse to 1 without loop drop", func(t *testing.T) {
		c := Interval{0, 60_000}
		head := words(dense(1_000, 20_000)...)
		tail := words(dense(25_000, 55_000)...)
		burst := make([]Word, 16)
		for i := range burst {
			burst[i] = Word{Text: "ready", StartMs: 22_000 + int64(i*5), EndMs: 22_300}
		}
		tr := &scriptedTranscriber{
			results: []ChunkResult{{Words: slices.Concat(head, burst, tail), FinishReason: "STOP"}},
			errs:    []error{nil},
		}
		res, err := transcribeComplete(context.Background(), tr, c, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		if res.Duplicates != 15 || res.Repetitions != 0 || res.Rerequests != 0 || len(res.Words) != len(head)+1+len(tail) {
			t.Errorf("got Duplicates=%d, Repetitions=%d, Rerequests=%d, words=%d; want 15, 0, 0, %d",
				res.Duplicates, res.Repetitions, res.Rerequests, len(res.Words), len(head)+1+len(tail))
		}
	})

	t.Run("re-request with 16 overlapping identical copies is kept as 1 word", func(t *testing.T) {
		c := Interval{0, 60_000}
		before := words(dense(1_000, 20_000)...)
		loop := repeatPhrase([]string{"ah"}, 15, 22_000, 500)
		after := words(dense(35_000, 55_000)...)
		burst := make([]Word, 16)
		for i := range burst {
			burst[i] = Word{Text: "clear", StartMs: 24_000 + int64(i*5), EndMs: 24_300}
		}
		tr := &scriptedTranscriber{
			results: []ChunkResult{
				{Words: slices.Concat(before, loop, after), FinishReason: "STOP"},
				{Words: burst, FinishReason: "STOP"},
			},
			errs: []error{nil, nil},
		}
		res, err := transcribeComplete(context.Background(), tr, c, nil)
		if err != nil {
			t.Fatalf("transcribeComplete() error = %v, want nil", err)
		}
		if len(res.Unchecked) != 0 || res.Duplicates != 15 || res.Repetitions != 15 || len(res.Words) != len(before)+1+len(after) {
			t.Errorf("got Unchecked=%v, Duplicates=%d, Repetitions=%d, words=%d; want nil, 15, 15, %d",
				res.Unchecked, res.Duplicates, res.Repetitions, len(res.Words), len(before)+1+len(after))
		}
	})
}

// TestTranscribeRetryWorstCase keeps the worst case for one transcription
// request (every call times out and every wait is the longest allowed) inside
// the analysis job's 3-hour task timeout, so the last task attempt can still
// save a failing chunk as missing.
func TestTranscribeRetryWorstCase(t *testing.T) {
	const taskTimeout = 3 * time.Hour // build/terraform/modules/workflow: timeout = "10800s"
	for _, p := range []struct {
		name   string
		policy cloud.RetryPolicy
	}{{"main", transcribeRetryPolicy}, {"quick", quickRetryPolicy}} {
		budget := p.policy.Budget
		if budget == 0 {
			budget = 5 * time.Minute
		}
		worst := time.Duration(p.policy.MaxAttempts)*transcribeCallTimeout + budget
		if worst > taskTimeout/2 {
			t.Errorf("%s policy worst case = %v (%d × %v + %v), want at most %v", p.name, worst, p.policy.MaxAttempts, transcribeCallTimeout, budget, taskTimeout/2)
		}
	}
}

func TestApplyRechecks(t *testing.T) {
	c := chunkOutcome{
		Interval:  Interval{0, 840_000},
		Words:     words(1_000, 500_000),
		Unchecked: []Interval{{100_000, 200_000}, {300_000, 400_000}, {600_000, 700_000}, {700_000, 800_000}},
	}
	results := map[Interval]recheckOutcome{
		{100_000, 200_000}: {Status: recheckOK, Words: words(150_000, 250_000), Duplicates: 3}, // 250 s is outside the span
		{300_000, 400_000}: {Status: recheckNonSpeech},
		{600_000, 700_000}: {Status: recheckUnchecked, Repetitions: 15},
		// {700_000, 800_000} has no result
	}
	got := applyRechecks(c, results)
	var starts []int64
	for _, w := range got.Words {
		starts = append(starts, w.StartMs)
	}
	if want := []int64{1_000, 150_000, 500_000}; !slices.Equal(starts, want) {
		t.Errorf("applyRechecks() word starts = %v, want %v", starts, want)
	}
	if want := []Interval{{300_000, 400_000}}; !slices.Equal(got.NonSpeech, want) {
		t.Errorf("applyRechecks() non-speech = %v, want %v", got.NonSpeech, want)
	}
	if want := []Interval{{600_000, 700_000}, {700_000, 800_000}}; !slices.Equal(got.Unchecked, want) {
		t.Errorf("applyRechecks() unchecked = %v, want %v", got.Unchecked, want)
	}
	if got.Duplicates != 3 || got.Repetitions != 15 {
		t.Errorf("applyRechecks() Duplicates=%d, Repetitions=%d; want 3, 15", got.Duplicates, got.Repetitions)
	}
}

func TestPendingRechecks(t *testing.T) {
	outputs := []chunkStepOutput{
		{Status: chunkOK, Unchecked: []Interval{{10, 20}}},
		{Status: chunkMissing, Unchecked: []Interval{{30, 40}}}, // a missing chunk has no words to complete
		{Status: chunkOK},
		{Status: chunkOK, Unchecked: []Interval{{50, 60}, {70, 80}}},
	}
	if got, want := pendingRechecks(outputs), []Interval{{10, 20}, {50, 60}, {70, 80}}; !slices.Equal(got, want) {
		t.Errorf("pendingRechecks() = %v, want %v", got, want)
	}
}

// fixedTranscriber returns one result for every call and counts the calls.
type fixedTranscriber struct {
	res   ChunkResult
	err   error
	quick []bool
}

func (f *fixedTranscriber) Transcribe(_ context.Context, _ Interval, quick bool) (ChunkResult, error) {
	f.quick = append(f.quick, quick)
	return f.res, f.err
}

// TestRunRecheck covers the second-pass outcomes that don't write to GCS
// (a span with words is written to the bucket and covered by the sandbox run).
func TestRunRecheck(t *testing.T) {
	cfg := &common.BasicRunConfig{Ctx: context.Background()}
	span := Interval{100_000, 200_000}
	err429 := genai.APIError{Code: http.StatusTooManyRequests, Message: "resource exhausted"}
	tests := []struct {
		name       string
		tr         *fixedTranscriber
		last       bool
		started    time.Duration // how long ago the task attempt started
		wantErr    bool
		wantStatus string
		wantCalls  int
	}{
		{name: "429 before the last attempt: error, task retries", tr: &fixedTranscriber{err: err429}, wantErr: true, wantCalls: 1},
		{name: "429 on the last attempt: stays unchecked", tr: &fixedTranscriber{err: err429}, last: true, wantStatus: recheckUnchecked, wantCalls: 1},
		{name: "permanent error: unchecked at once", tr: &fixedTranscriber{err: genai.APIError{Code: http.StatusBadRequest}}, wantStatus: recheckUnchecked, wantCalls: 1},
		{name: "no words: non-speech", tr: &fixedTranscriber{res: ChunkResult{FinishReason: "STOP"}}, wantStatus: recheckNonSpeech, wantCalls: 1},
		{name: "words only outside the span: non-speech", tr: &fixedTranscriber{res: ChunkResult{Words: words(50_000, 250_000)}}, wantStatus: recheckNonSpeech, wantCalls: 1},
		{name: "repetition loop: left unchecked", tr: &fixedTranscriber{res: ChunkResult{Words: repeatPhrase([]string{"ah"}, 15, 110_000, 500)}}, wantStatus: recheckUnchecked, wantCalls: 1},
		{name: "late in the last attempt: skipped without a request", tr: &fixedTranscriber{err: err429}, last: true, started: 3 * time.Hour, wantStatus: recheckUnchecked},
	}
	saved := jobStart
	t.Cleanup(func() { jobStart = saved })
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			jobStart = time.Now().Add(-tc.started)
			out, err := runRecheck(cfg, tc.tr, span, tc.last)
			var got recheckStepOutput
			if err == nil {
				if jerr := json.Unmarshal([]byte(out), &got); jerr != nil {
					t.Fatalf("runRecheck() output %q is not JSON: %v", out, jerr)
				}
			}
			if (err != nil) != tc.wantErr || got.Status != tc.wantStatus || len(tc.tr.quick) != tc.wantCalls || slices.Contains(tc.tr.quick, true) {
				t.Errorf("runRecheck() = (status %q, err %v) after %d calls (quick %v); want (status %q, error=%v) after %d full-retry calls",
					got.Status, err, len(tc.tr.quick), tc.tr.quick, tc.wantStatus, tc.wantErr, tc.wantCalls)
			}
		})
	}

	t.Run("overlapping duplicates deduped before repetition check and word count", func(t *testing.T) {
		savedWrite := writeRecheckDerived
		t.Cleanup(func() { writeRecheckDerived = savedWrite })
		var written ChunkResult
		writeRecheckDerived = func(_ *common.BasicRunConfig, obj string, v any) (string, error) {
			res, ok := v.(ChunkResult)
			if !ok {
				t.Fatalf("writeRecheckDerived payload type = %T, want ChunkResult", v)
			}
			written = res
			return "gs://test-bucket/" + obj, nil
		}
		burst := make([]Word, 0, 17)
		for i := range 16 {
			burst = append(burst, Word{Text: "hello", StartMs: 120_000 + int64(i*5), EndMs: 120_300})
		}
		burst = append(burst, Word{Text: "world", StartMs: 120_400, EndMs: 120_700})
		tr := &fixedTranscriber{res: ChunkResult{Words: burst, FinishReason: "STOP"}}
		jobStart = time.Now()
		out, err := runRecheck(cfg, tr, span, false)
		if err != nil {
			t.Fatalf("runRecheck() error = %v, want nil", err)
		}
		var got recheckStepOutput
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("runRecheck() output %q is not JSON: %v", out, err)
		}
		if got.Status != recheckOK || got.Words != 2 || got.Duplicates != 15 || got.Repetitions != 0 {
			t.Errorf("runRecheck() = %+v; want status=%q words=2 duplicates=15 repetitions=0", got, recheckOK)
		}
		if len(written.Words) != 2 || written.Duplicates != 15 {
			t.Errorf("written recheck ChunkResult has %d words, Duplicates=%d; want 2, 15", len(written.Words), written.Duplicates)
		}
	})
}

func TestParseRecheckStep(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		present bool
		want    string
		wantErr bool
	}{
		{name: "ok", raw: `{"status":"ok","words":12}`, present: true, want: recheckOK},
		{name: "non-speech", raw: `{"status":"non_speech"}`, present: true, want: recheckNonSpeech},
		{name: "unchecked", raw: `{"status":"unchecked"}`, present: true, want: recheckUnchecked},
		{name: "absent key (metadata read failed)", wantErr: true},
		{name: "unknown status", raw: `{"status":"pending"}`, present: true, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRecheckStep(tc.raw, tc.present)
			if (err != nil) != tc.wantErr || (err == nil && got.Status != tc.want) {
				t.Errorf("parseRecheckStep(%q, %v) = (%q, %v), want (%q, error=%v)", tc.raw, tc.present, got.Status, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestParseChunkStep(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		present    bool
		wantStatus string
		wantErr    bool
	}{
		{name: "ok", raw: `{"status":"ok","words":3}`, present: true, wantStatus: chunkOK},
		{name: "missing", raw: `{"status":"missing","error":"429"}`, present: true, wantStatus: chunkMissing},
		{name: "absent key (metadata read failed)", present: false, wantErr: true},
		{name: "unparsable", raw: `{"status":`, present: true, wantErr: true},
		{name: "unknown status", raw: `{"status":"pending"}`, present: true, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseChunkStep(tc.raw, tc.present)
			if (err != nil) != tc.wantErr || (err == nil && got.Status != tc.wantStatus) {
				t.Errorf("parseChunkStep(%q, %v) = (%q, %v), want (%q, error=%v)", tc.raw, tc.present, got.Status, err, tc.wantStatus, tc.wantErr)
			}
		})
	}
}

func TestAssembleTranscript(t *testing.T) {
	ints := []Interval{{0, 840_000}, {825_000, 1_665_000}, {1_650_000, 2_000_000}} // midpoints 832.5 s and 1657.5 s
	ok := func(i int, starts ...int64) chunkOutcome {
		return chunkOutcome{Interval: ints[i], Words: words(starts...)}
	}
	miss := func(i int) chunkOutcome { return chunkOutcome{Interval: ints[i], Missing: true} }
	tests := []struct {
		name         string
		chunks       []chunkOutcome
		wantStatus   string
		wantCoverage float64
		wantGaps     []Interval
		wantWords    int
	}{
		{"all chunks", []chunkOutcome{ok(0, 1_000, 2_000), ok(1, 900_000), ok(2, 1_700_000)}, TranscriptOK, 1, nil, 4},
		{"middle chunk missing", []chunkOutcome{ok(0, 1_000, 2_000), miss(1), ok(2, 1_700_000)}, TranscriptPartial, 1 - 825_000.0/2_000_000, []Interval{{832_500, 1_657_500}}, 3},
		{"last two missing merge into one gap", []chunkOutcome{ok(0, 1_000), miss(1), miss(2)}, TranscriptPartial, 832_500.0 / 2_000_000, []Interval{{832_500, 2_000_000}}, 1},
		{"all missing", []chunkOutcome{miss(0), miss(1), miss(2)}, TranscriptFailed, 0, []Interval{{0, 2_000_000}}, 0},
		{"no chunks", nil, TranscriptFailed, 0, nil, 0},
		{"unchecked span in a transcribed chunk: partial, counted against coverage",
			[]chunkOutcome{ok(0, 1_000), {Interval: ints[1], Words: words(900_000), Unchecked: []Interval{{1_000_000, 1_200_000}}}, ok(2, 1_700_000)},
			TranscriptPartial, 1 - 200_000.0/2_000_000, nil, 3},
		{"unchecked span reaching into the next chunk's overlap is clipped",
			[]chunkOutcome{{Interval: ints[0], Words: words(1_000), Unchecked: []Interval{{800_000, 840_000}}}, ok(1, 900_000), ok(2, 1_700_000)},
			TranscriptPartial, 1 - 32_500.0/2_000_000, nil, 3},
		{"loop straddling a chunk seam is dropped and marks span unchecked",
			[]chunkOutcome{
				{Interval: ints[0], Words: slices.Concat(words(1_000), repeatPhrase([]string{"ah"}, 10, 827_500, 500))}, // [827_500..832_100]
				{Interval: ints[1], Words: slices.Concat(repeatPhrase([]string{"ah"}, 10, 832_500, 500), words(900_000))}, // [832_500..837_100]
				ok(2, 1_700_000),
			},
			TranscriptPartial, 1 - 9_600.0/2_000_000, nil, 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := assembleTranscript(tc.chunks, 2_000_000)
			if a.Status != tc.wantStatus || math.Abs(a.Coverage-tc.wantCoverage) > 1e-9 || !slices.Equal(a.Gaps, tc.wantGaps) || len(a.Words) != tc.wantWords {
				t.Errorf("assembleTranscript(%s) = status %q, coverage %.6f, gaps %v, %d words; want %q, %.6f, %v, %d",
					tc.name, a.Status, a.Coverage, a.Gaps, len(a.Words), tc.wantStatus, tc.wantCoverage, tc.wantGaps, tc.wantWords)
			}
		})
	}

	t.Run("overlapping unchecked spans across chunks are merged", func(t *testing.T) {
		a := assembleTranscript([]chunkOutcome{
			{Interval: ints[0], Words: words(1_000), Unchecked: []Interval{{820_000, 840_000}}},
			{Interval: ints[1], Words: words(900_000), Unchecked: []Interval{{825_000, 850_000}}},
			ok(2, 1_700_000),
		}, 2_000_000)
		want := []Interval{{820_000, 850_000}}
		if !slices.Equal(a.Unchecked, want) {
			t.Errorf("assembleTranscript() Unchecked = %v, want %v", a.Unchecked, want)
		}
		if wantCov := 1 - 30_000.0/2_000_000; math.Abs(a.Coverage-wantCov) > 1e-9 {
			t.Errorf("assembleTranscript() Coverage = %.6f, want %.6f", a.Coverage, wantCov)
		}
	})
}

func TestLastTaskAttempt(t *testing.T) {
	env := func(kv map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
	}
	tests := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"outside Cloud Run", nil, true},
		{"first attempt of 4", map[string]string{"CLOUD_RUN_TASK_ATTEMPT": "0", "TASK_MAX_RETRIES": "3"}, false},
		{"third attempt of 4", map[string]string{"CLOUD_RUN_TASK_ATTEMPT": "2", "TASK_MAX_RETRIES": "3"}, false},
		{"last attempt of 4", map[string]string{"CLOUD_RUN_TASK_ATTEMPT": "3", "TASK_MAX_RETRIES": "3"}, true},
		{"default max retries is 3", map[string]string{"CLOUD_RUN_TASK_ATTEMPT": "3"}, true},
		{"no retries configured", map[string]string{"CLOUD_RUN_TASK_ATTEMPT": "0", "TASK_MAX_RETRIES": "0"}, true},
		{"unparsable attempt counts as last", map[string]string{"CLOUD_RUN_TASK_ATTEMPT": "x"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := lastTaskAttempt(env(tc.env)); got != tc.want {
				t.Errorf("lastTaskAttempt(%v) = %v, want %v", tc.env, got, tc.want)
			}
		})
	}
}

// TestRunChunkFailure covers the two failure outcomes of a chunk step: before the
// last task attempt the error is returned (so the task exits and retries); on the
// last attempt the chunk is saved as missing so the transcript can be assembled.
// The success path writes the chunk object to GCS and is covered by the sandbox run.
func TestRunChunkFailure(t *testing.T) {
	cfg := &common.BasicRunConfig{Ctx: context.Background()}
	chunk := Interval{StartMs: 0, EndMs: 60_000}
	errUnavailable := errors.New("503 unavailable")
	t.Run("not the last attempt", func(t *testing.T) {
		tr := &scriptedTranscriber{results: []ChunkResult{{}}, errs: []error{errUnavailable}}
		out, err := runChunk(cfg, tr, chunk, nil, false)
		if err == nil || out != "" {
			t.Errorf("runChunk(last=false) = (%q, %v), want (\"\", error)", out, err)
		}
	})
	t.Run("permanent model error before the last attempt", func(t *testing.T) {
		tr := &scriptedTranscriber{results: []ChunkResult{{}}, errs: []error{genai.APIError{Code: http.StatusBadRequest, Message: "invalid audio"}}}
		out, err := runChunk(cfg, tr, chunk, nil, false)
		var got chunkStepOutput
		if err != nil || json.Unmarshal([]byte(out), &got) != nil || got.Status != chunkMissing {
			t.Errorf("runChunk(400, last=false) = (%q, %v), want status %q and no error", out, err, chunkMissing)
		}
	})
	t.Run("last attempt", func(t *testing.T) {
		tr := &scriptedTranscriber{results: []ChunkResult{{}}, errs: []error{errUnavailable}}
		out, err := runChunk(cfg, tr, chunk, nil, true)
		if err != nil {
			t.Fatalf("runChunk(last=true) error = %v, want nil", err)
		}
		var got chunkStepOutput
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("runChunk(last=true) output %q is not JSON: %v", out, err)
		}
		if got.Status != chunkMissing || !strings.Contains(got.Error, errUnavailable.Error()) {
			t.Errorf("runChunk(last=true) = %+v, want status %q with error containing %q", got, chunkMissing, errUnavailable.Error())
		}
	})
}
