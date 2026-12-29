// Copyright 2024 Google, LLC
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
// Author: rrmcguinness (Ryan McGuinness)
//         jaycherian (Jay Cherian)
//         kingman (Charlie Wang)

package cloud

import (
	"context"
	"time"

	"golang.org/x/time/rate"
	"google.golang.org/genai"
)

// QuotaAwareGenerativeAIModel wraps a genai.GenerativeModel with rate limiting.
type QuotaAwareGenerativeAIModel struct {
	GenerativeContentConfig *genai.GenerateContentConfig // The configuration for LLM content genration.
	ModelName               string
	ModelHandle             *genai.Models
	RateLimit               rate.Limiter // The rate limiter for the LLM.
}

// NewQuotaAwareModel creates a new QuotaAwareGenerativeAIModel with the given rate limit.
func NewQuotaAwareModel(wrapped *genai.GenerateContentConfig, modelName string, modelHandle *genai.Models, requestsPerSecond int) *QuotaAwareGenerativeAIModel {
	return &QuotaAwareGenerativeAIModel{
		GenerativeContentConfig: wrapped,
		ModelName:               modelName,
		ModelHandle:             modelHandle,
		RateLimit:               *rate.NewLimiter(rate.Every(time.Second/1), requestsPerSecond),
	}
}

// GenerateContentOptions overrides per-request generation settings on a
// shallow copy of the model's base GenerateContentConfig. Zero fields leave
// the base configuration untouched.
type GenerateContentOptions struct {
	MediaResolution genai.MediaResolution
	ThinkingLevel   genai.ThinkingLevel
}

var _ OptionsContentGenerator = (*QuotaAwareGenerativeAIModel)(nil)

func applyGenerateContentOptions(base *genai.GenerateContentConfig, opts *GenerateContentOptions) genai.GenerateContentConfig {
	var config genai.GenerateContentConfig
	if base != nil {
		config = *base
	}
	if opts == nil {
		return config
	}
	if opts.MediaResolution != "" {
		config.MediaResolution = opts.MediaResolution
	}
	if opts.ThinkingLevel != "" {
		var tc genai.ThinkingConfig
		if config.ThinkingConfig != nil {
			tc = *config.ThinkingConfig
		}
		tc.ThinkingLevel = opts.ThinkingLevel
		// Vertex AI rejects requests that set both ThinkingLevel and ThinkingBudget.
		tc.ThinkingBudget = nil
		config.ThinkingConfig = &tc
	}
	return config
}

// GenerateContent generates content using the wrapped LLM with rate limiting.
func (q *QuotaAwareGenerativeAIModel) GenerateContent(ctx context.Context, systemInstruction string, cacheName string, contents []*genai.Content, outputSchema *genai.Schema) (resp *genai.GenerateContentResponse, err error) {
	return q.GenerateContentWithOptions(ctx, systemInstruction, cacheName, contents, outputSchema, nil)
}

// GenerateContentWithOptions generates content using the wrapped LLM with rate
// limiting and optional per-request generation overrides applied to a shallow
// copy of the model's base GenerateContentConfig.
func (q *QuotaAwareGenerativeAIModel) GenerateContentWithOptions(ctx context.Context, systemInstruction string, cacheName string, contents []*genai.Content, outputSchema *genai.Schema, opts *GenerateContentOptions) (resp *genai.GenerateContentResponse, err error) {
	// Create a copy of the generative content config to avoid modifying the original.
	config := applyGenerateContentOptions(q.GenerativeContentConfig, opts)

	// When a cache name is provided, use the cache.
	if cacheName != "" {
		config.CachedContent = cacheName
		// when using a cache, system instruction should not be set
		config.SystemInstruction = nil
	}

	// set the desired output schema, take it from
	if outputSchema != nil {
		config.ResponseSchema = outputSchema
	}

	if systemInstruction != "" {
		config.SystemInstruction = genai.NewContentFromText(systemInstruction, genai.RoleUser)
	}
	// Check if the rate limit allows a request.
	if q.RateLimit.Allow() {
		// If allowed, make the request to the LLM.
		// Retries (with backoff) happen in GenerateMultiModalResponse.
		return q.ModelHandle.GenerateContent(ctx, q.ModelName, contents, &config)
	} else {
		// If rate limit is exceeded, wait for 5 seconds and try again.
		time.Sleep(time.Second * 5)
		return q.GenerateContentWithOptions(ctx, systemInstruction, cacheName, contents, outputSchema, opts)
	}
}
