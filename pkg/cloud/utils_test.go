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

package cloud

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/genai"
)

// scriptedGenerator returns the queued responses/errors in order.
type scriptedGenerator struct {
	resps []*genai.GenerateContentResponse
	errs  []error
	calls int
}

func (g *scriptedGenerator) GenerateContent(context.Context, string, string, []*genai.Content, *genai.Schema) (*genai.GenerateContentResponse, error) {
	i := g.calls
	g.calls++
	return g.resps[i], g.errs[i]
}

func repeat(err error, n int) []error {
	out := make([]error, n)
	for i := range out {
		out[i] = err
	}
	return out
}

func textResponse(s string) *genai.GenerateContentResponse {
	return &genai.GenerateContentResponse{
		Candidates:    []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: s}}}}},
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 10, CandidatesTokenCount: 2},
	}
}

func TestGenerateMultiModalResponse(t *testing.T) {
	meter := noop.NewMeterProvider().Meter("test")
	in, _ := meter.Int64Counter("in")
	out, _ := meter.Int64Counter("out")
	retry, _ := meter.Int64Counter("retry")
	apiErr := genai.APIError{Code: 429, Message: "resource exhausted"}
	// Fake clock: no real sleeping; a 1-minute budget allows 4 retries (waits ~5, 10, 20, 20 s).
	clock := &fakeClock{t: time.Unix(0, 0)}
	defer func(p RetryPolicy) { modelRetryPolicy = p }(modelRetryPolicy)
	modelRetryPolicy = testPolicy(clock, time.Minute)

	tests := []struct {
		name      string
		gen       *scriptedGenerator
		want      string
		wantErr   bool
		wantCalls int
	}{
		{"success", &scriptedGenerator{resps: []*genai.GenerateContentResponse{textResponse("ok")}, errs: []error{nil}}, "ok", false, 1},
		{
			// A nil response with an error used to panic on resp.UsageMetadata.
			"API error then success is retried",
			&scriptedGenerator{resps: []*genai.GenerateContentResponse{nil, textResponse("ok")}, errs: []error{apiErr, nil}},
			"ok", false, 2,
		},
		{
			"response with no candidates is retried",
			&scriptedGenerator{resps: []*genai.GenerateContentResponse{{UsageMetadata: &genai.GenerateContentResponseUsageMetadata{}}, textResponse("ok")}, errs: []error{nil, nil}},
			"ok", false, 2,
		},
		{"nil response without error is retried", &scriptedGenerator{resps: []*genai.GenerateContentResponse{nil, textResponse("ok")}, errs: []error{nil, nil}}, "ok", false, 2},
		{"response without usage metadata", &scriptedGenerator{resps: []*genai.GenerateContentResponse{{Candidates: textResponse("ok").Candidates}}, errs: []error{nil}}, "ok", false, 1},
		{
			"persistent 429 gives up when the retry budget is spent",
			&scriptedGenerator{resps: make([]*genai.GenerateContentResponse, 10), errs: repeat(apiErr, 10)},
			"", true, 5,
		},
		{
			"non-retryable error is not retried",
			&scriptedGenerator{resps: make([]*genai.GenerateContentResponse, 2), errs: []error{genai.APIError{Code: 400}, nil}},
			"", true, 1,
		},
		{
			"blocked prompt (empty) is retried, then succeeds",
			&scriptedGenerator{resps: []*genai.GenerateContentResponse{{PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: "OTHER"}}, textResponse("ok")}, errs: []error{nil, nil}},
			"ok", false, 2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock.t = time.Unix(0, 0)
			got, err := GenerateMultiModalResponse(context.Background(), in, out, retry, 0, tc.gen, "", "", nil, nil)
			if got != tc.want || (err != nil) != tc.wantErr || tc.gen.calls != tc.wantCalls {
				t.Errorf("GenerateMultiModalResponse(%s) = (%q, %v) after %d calls, want (%q, error=%v) after %d calls",
					tc.name, got, err, tc.gen.calls, tc.want, tc.wantErr, tc.wantCalls)
			}
		})
	}
}
