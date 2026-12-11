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
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
)

func words(starts ...int64) []Word {
	var out []Word
	for _, s := range starts {
		out = append(out, Word{Text: "w", StartMs: s, EndMs: s + 400})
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
		{"stopped early: tail after the last word", cat(dense(1_000, 31_000)), "STOP", nil, []Interval{{31_400, 840_000}}},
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

func (s *scriptedTranscriber) Transcribe(_ context.Context, span Interval) (ChunkResult, error) {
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
	fewWords := []int64{826_000, 826_500, 827_000} // minSpeechWords words, then nothing
	tests := []struct {
		name          string
		tr            *scriptedTranscriber
		wantErr       bool
		wantSpans     []Interval
		wantWords     []int64
		wantNonSpeech []Interval
	}{
		{
			"complete on the first request",
			&scriptedTranscriber{results: []ChunkResult{{Words: words(dense(826_000, 1_556_000)...), FinishReason: "STOP"}}, errs: []error{nil}},
			false, []Interval{c}, dense(826_000, 1_556_000), nil,
		},
		{
			// The Dragnet ep01 case: words stop at 854 s; the tail re-request returns the rest.
			"stopped early: tail re-requested and merged",
			&scriptedTranscriber{
				results: []ChunkResult{{Words: words(dense(826_000, 846_000)...), FinishReason: "STOP"}, {Words: words(dense(870_000, 1_520_000)...), FinishReason: "STOP"}},
				errs:    []error{nil, nil},
			},
			false, []Interval{c, {846_400, 1_559_000}}, slices.Concat(dense(826_000, 846_000), dense(870_000, 1_520_000)), nil,
		},
		{
			"re-request without words: accepted as non-speech",
			&scriptedTranscriber{results: []ChunkResult{{Words: words(fewWords...), FinishReason: "STOP"}, {}}, errs: []error{nil, nil}},
			false, []Interval{c, {827_400, 1_559_000}}, fewWords, []Interval{{827_400, 1_559_000}},
		},
		{
			"words outside the re-requested span are ignored",
			&scriptedTranscriber{results: []ChunkResult{{Words: words(fewWords...), FinishReason: "STOP"}, {Words: words(100, 900_000)}}, errs: []error{nil, nil}},
			false, []Interval{c, {827_400, 1_559_000}}, append(slices.Clone(fewWords), 900_000), nil,
		},
		{
			// Music or ambience: the model finished normally with no words; the
			// chunk isn't paid for twice.
			"no words, finished normally: not re-requested, whole chunk non-speech",
			&scriptedTranscriber{results: []ChunkResult{{FinishReason: "STOP"}}, errs: []error{nil}},
			false, []Interval{c}, nil, []Interval{c},
		},
		{
			"no words, finish reason not reported: not re-requested",
			&scriptedTranscriber{results: []ChunkResult{{}}, errs: []error{nil}},
			false, []Interval{c}, nil, []Interval{c},
		},
		{
			"two stray words, finished normally: not re-requested",
			&scriptedTranscriber{results: []ChunkResult{{Words: words(900_000, 1_200_000), FinishReason: "STOP"}}, errs: []error{nil}},
			false, []Interval{c}, []int64{900_000, 1_200_000}, nil,
		},
		{
			// Stopped early (for example MAX_TOKENS) before any word: the rest is still requested.
			"no words, stopped early: tail re-requested",
			&scriptedTranscriber{results: []ChunkResult{{FinishReason: "MAX_TOKENS"}, {Words: words(dense(830_000, 850_000)...)}}, errs: []error{nil, nil}},
			false, []Interval{c, c}, dense(830_000, 850_000), nil,
		},
		{
			"first request fails",
			&scriptedTranscriber{results: []ChunkResult{{}}, errs: []error{errUnavailable}},
			true, []Interval{c}, nil, nil,
		},
		{
			"re-request fails",
			&scriptedTranscriber{results: []ChunkResult{{Words: words(fewWords...), FinishReason: "STOP"}, {}}, errs: []error{nil, errUnavailable}},
			true, []Interval{c, {827_400, 1_559_000}}, fewWords, nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := transcribeComplete(context.Background(), tc.tr, c, nil)
			var starts []int64
			for _, w := range res.Words {
				starts = append(starts, w.StartMs)
			}
			if (err != nil) != tc.wantErr || !slices.Equal(tc.tr.spans, tc.wantSpans) || !slices.Equal(starts, tc.wantWords) || !slices.Equal(res.NonSpeech, tc.wantNonSpeech) {
				t.Errorf("transcribeComplete(%s) = words %v, non-speech %v, err %v, requested %v; want words %v, non-speech %v, error=%v, requested %v",
					tc.name, starts, res.NonSpeech, err, tc.tr.spans, tc.wantWords, tc.wantNonSpeech, tc.wantErr, tc.wantSpans)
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
		{"no chunks", nil, TranscriptFailed, 1, nil, 0},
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
