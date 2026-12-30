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
	"errors"
	"net/http"
	"strings"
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
	apiErr := genai.APIError{Code: http.StatusTooManyRequests, Message: "resource exhausted"}
	// No real sleeping; a 1-minute budget allows 4 retries (waits ~5, 10, 20, 20 s).
	saved := modelRetryPolicy
	t.Cleanup(func() { modelRetryPolicy = saved })
	modelRetryPolicy = testPolicy(&fakeSleeper{}, time.Minute)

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
			&scriptedGenerator{resps: make([]*genai.GenerateContentResponse, 2), errs: []error{genai.APIError{Code: http.StatusBadRequest}, nil}},
			"", true, 1,
		},
		{
			"empty response with a block reason is retried, then succeeds",
			&scriptedGenerator{resps: []*genai.GenerateContentResponse{{PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: "OTHER"}}, textResponse("ok")}, errs: []error{nil, nil}},
			"ok", false, 2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := GenerateMultiModalResponse(context.Background(), in, out, retry, tc.gen, "", "", nil, nil)
			if got != tc.want || (err != nil) != tc.wantErr || tc.gen.calls != tc.wantCalls {
				t.Errorf("GenerateMultiModalResponse(%s) = (%q, %v) after %d calls, want (%q, error=%v) after %d calls",
					tc.name, got, err, tc.gen.calls, tc.want, tc.wantErr, tc.wantCalls)
			}
		})
	}
}

type optionsGenerator struct {
	baseCalls int
	optCalls  int
	gotOpts   *GenerateContentOptions
	resp      *genai.GenerateContentResponse
	err       error
}

func (g *optionsGenerator) GenerateContent(context.Context, string, string, []*genai.Content, *genai.Schema) (*genai.GenerateContentResponse, error) {
	g.baseCalls++
	return g.resp, g.err
}

func (g *optionsGenerator) GenerateContentWithOptions(_ context.Context, _ string, _ string, _ []*genai.Content, _ *genai.Schema, opts *GenerateContentOptions) (*genai.GenerateContentResponse, error) {
	g.optCalls++
	if opts != nil {
		cp := *opts
		g.gotOpts = &cp
	}
	return g.resp, g.err
}

func TestGenerateMultiModalResponseWithOptions(t *testing.T) {
	meter := noop.NewMeterProvider().Meter("test")
	in, _ := meter.Int64Counter("in")
	out, _ := meter.Int64Counter("out")
	retry, _ := meter.Int64Counter("retry")
	saved := modelRetryPolicy
	t.Cleanup(func() { modelRetryPolicy = saved })
	sleeper := &fakeSleeper{}
	modelRetryPolicy = testPolicy(sleeper, time.Minute)

	for _, tc := range []struct {
		name string
		opts *GenerateContentOptions
	}{
		{"nil opts delegates to GenerateContent", nil},
		{"empty opts delegates to GenerateContent", &GenerateContentOptions{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gen := &optionsGenerator{resp: textResponse("ok")}
			got, err := GenerateMultiModalResponseWithOptions(context.Background(), in, out, retry, gen, "", "", nil, nil, tc.opts)
			if err != nil || got != "ok" || gen.baseCalls != 1 || gen.optCalls != 0 {
				t.Errorf("got=(%q, %v) baseCalls=%d optCalls=%d", got, err, gen.baseCalls, gen.optCalls)
			}
			plain := &scriptedGenerator{resps: []*genai.GenerateContentResponse{textResponse("ok")}, errs: []error{nil}}
			got, err = GenerateMultiModalResponseWithOptions(context.Background(), in, out, retry, plain, "", "", nil, nil, tc.opts)
			if err != nil || got != "ok" || plain.calls != 1 {
				t.Errorf("plain got=(%q, %v) calls=%d", got, err, plain.calls)
			}
		})
	}

	t.Run("non-empty opts calls GenerateContentWithOptions", func(t *testing.T) {
		gen := &optionsGenerator{resp: textResponse("ok")}
		want := GenerateContentOptions{
			MediaResolution: genai.MediaResolutionLow,
			ThinkingLevel:   genai.ThinkingLevelLow,
		}
		got, err := GenerateMultiModalResponseWithOptions(context.Background(), in, out, retry, gen, "", "", nil, nil, &want)
		if err != nil || got != "ok" || gen.baseCalls != 0 || gen.optCalls != 1 {
			t.Fatalf("got=(%q, %v) baseCalls=%d optCalls=%d", got, err, gen.baseCalls, gen.optCalls)
		}
		if gen.gotOpts == nil || *gen.gotOpts != want {
			t.Errorf("gotOpts = %+v, want %+v", gen.gotOpts, want)
		}
	})

	t.Run("unsupported generator fails fast without retrying", func(t *testing.T) {
		plain := &scriptedGenerator{
			resps: make([]*genai.GenerateContentResponse, 2),
			errs:  make([]error, 2),
		}
		s := &fakeSleeper{}
		modelRetryPolicy = testPolicy(s, time.Minute)
		_, err := GenerateMultiModalResponseWithOptions(context.Background(), in, out, retry, plain, "", "", nil, nil, &GenerateContentOptions{
			ThinkingLevel: genai.ThinkingLevelMedium,
		})
		if err == nil || !strings.Contains(err.Error(), "GenerateContentOptions") {
			t.Fatalf("err = %v, want error mentioning GenerateContentOptions", err)
		}
		if plain.calls != 0 || len(s.sleeps) != 0 {
			t.Errorf("calls=%d sleeps=%v, want 0 calls and no retries", plain.calls, s.sleeps)
		}
	})
}

func TestApplyGenerateContentOptionsDoesNotMutateBase(t *testing.T) {
	budget := int32(256)
	baseTC := &genai.ThinkingConfig{
		ThinkingLevel:   genai.ThinkingLevelHigh,
		ThinkingBudget:  &budget,
		IncludeThoughts: false,
	}
	base := &genai.GenerateContentConfig{
		MediaResolution: genai.MediaResolutionHigh,
		ThinkingConfig:  baseTC,
	}

	got := applyGenerateContentOptions(base, &GenerateContentOptions{
		MediaResolution: genai.MediaResolutionLow,
		ThinkingLevel:   genai.ThinkingLevelLow,
	})
	if got.MediaResolution != genai.MediaResolutionLow {
		t.Errorf("got.MediaResolution = %q, want %q", got.MediaResolution, genai.MediaResolutionLow)
	}
	if got.ThinkingConfig == nil || got.ThinkingConfig == baseTC {
		t.Fatalf("got.ThinkingConfig aliased base ThinkingConfig: %p", got.ThinkingConfig)
	}
	if got.ThinkingConfig.ThinkingLevel != genai.ThinkingLevelLow ||
		got.ThinkingConfig.IncludeThoughts ||
		got.ThinkingConfig.ThinkingBudget != nil {
		t.Errorf("got.ThinkingConfig = %+v, want ThinkingLevelLow with nil ThinkingBudget", got.ThinkingConfig)
	}
	if base.MediaResolution != genai.MediaResolutionHigh || baseTC.ThinkingLevel != genai.ThinkingLevelHigh ||
		baseTC.ThinkingBudget == nil || *baseTC.ThinkingBudget != 256 {
		t.Errorf("base mutated: media=%q thinking=%+v", base.MediaResolution, baseTC)
	}

	// Nil base ThinkingConfig allocates a fresh one without setting IncludeThoughts.
	noTC := &genai.GenerateContentConfig{}
	gotNoTC := applyGenerateContentOptions(noTC, &GenerateContentOptions{ThinkingLevel: genai.ThinkingLevelMedium})
	if noTC.ThinkingConfig != nil {
		t.Errorf("noTC.ThinkingConfig mutated: %+v", noTC.ThinkingConfig)
	}
	if gotNoTC.ThinkingConfig == nil || gotNoTC.ThinkingConfig.ThinkingLevel != genai.ThinkingLevelMedium || gotNoTC.ThinkingConfig.IncludeThoughts {
		t.Errorf("gotNoTC.ThinkingConfig = %+v", gotNoTC.ThinkingConfig)
	}

	// Nil opts leaves base fields and ThinkingConfig pointer untouched.
	unchanged := applyGenerateContentOptions(base, nil)
	if unchanged.MediaResolution != genai.MediaResolutionHigh || unchanged.ThinkingConfig != baseTC {
		t.Errorf("unchanged = %+v, want base values preserved", unchanged)
	}
}

func TestResponseTextSkipsNilParts(t *testing.T) {
	resp := &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{
			nil,
			{},
			{Content: &genai.Content{Parts: []*genai.Part{nil, {Text: "hello "}, nil, {Text: "world"}}}},
		},
	}
	if got := responseText(resp); got != "hello world" {
		t.Errorf("responseText() = %q, want %q", got, "hello world")
	}
}

func TestGenerateMultiModalResponseDeterministicBlocksNotRetried(t *testing.T) {
	meter := noop.NewMeterProvider().Meter("test")
	in, _ := meter.Int64Counter("in")
	out, _ := meter.Int64Counter("out")
	retry, _ := meter.Int64Counter("retry")
	saved := modelRetryPolicy
	t.Cleanup(func() { modelRetryPolicy = saved })

	blockCases := []struct {
		name string
		resp *genai.GenerateContentResponse
	}{
		{"prompt PROHIBITED_CONTENT", &genai.GenerateContentResponse{PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: genai.BlockedReasonProhibitedContent}}},
		{"prompt SAFETY", &genai.GenerateContentResponse{PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: genai.BlockedReasonSafety}}},
		{"prompt BLOCKLIST", &genai.GenerateContentResponse{PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: genai.BlockedReasonBlocklist}}},
		{"prompt SPII", &genai.GenerateContentResponse{PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: genai.BlockedReason("SPII")}}},
		{"prompt IMAGE_SAFETY", &genai.GenerateContentResponse{PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: genai.BlockedReason("IMAGE_SAFETY")}}},
		{"candidate SAFETY", &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonSafety}}}},
		{"candidate RECITATION", &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonRecitation}}}},
		{"candidate BLOCKLIST", &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonBlocklist}}}},
		{"candidate PROHIBITED_CONTENT", &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonProhibitedContent}}}},
		{"candidate SPII", &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonSPII}}}},
		{"candidate IMAGE_SAFETY", &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReason("IMAGE_SAFETY")}}}},
		{"candidate IMAGE_PROHIBITED_CONTENT", &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReason("IMAGE_PROHIBITED_CONTENT")}}}},
		{"candidate IMAGE_RECITATION", &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReason("IMAGE_RECITATION")}}}},
		{"all candidates blocked", &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonSafety}, {FinishReason: genai.FinishReasonRecitation}}}},
	}
	for _, tc := range blockCases {
		t.Run(tc.name, func(t *testing.T) {
			s := &fakeSleeper{}
			modelRetryPolicy = testPolicy(s, time.Minute)
			gen := &scriptedGenerator{
				resps: []*genai.GenerateContentResponse{tc.resp, textResponse("should-not-reach")},
				errs:  []error{nil, nil},
			}
			_, err := GenerateMultiModalResponse(context.Background(), in, out, retry, gen, "", "", nil, nil)
			if !errors.Is(err, ErrSafetyBlocked) {
				t.Fatalf("err = %v, want errors.Is(_, ErrSafetyBlocked)", err)
			}
			if Retryable(err) {
				t.Errorf("Retryable(%v) = true, want false", err)
			}
			if gen.calls != 1 || len(s.sleeps) != 0 {
				t.Errorf("calls=%d sleeps=%v, want 1 call and 0 sleeps", gen.calls, s.sleeps)
			}
		})
	}

	t.Run("mixed candidate finish reasons still retry", func(t *testing.T) {
		s := &fakeSleeper{}
		modelRetryPolicy = testPolicy(s, time.Minute)
		gen := &scriptedGenerator{
			resps: []*genai.GenerateContentResponse{
				{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonSafety}, {FinishReason: genai.FinishReasonOther}}},
				textResponse("ok"),
			},
			errs: []error{nil, nil},
		}
		got, err := GenerateMultiModalResponse(context.Background(), in, out, retry, gen, "", "", nil, nil)
		if err != nil || got != "ok" || gen.calls != 2 {
			t.Errorf("got=(%q, %v) calls=%d, want (ok, nil) after 2 calls", got, err, gen.calls)
		}
	})
}
