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
//
// Author: rrmcguinness (Ryan McGuinness)
//         jaycherian (Jay Cherian)
//         kingman (Charlie Wang)

package cloud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"cloud.google.com/go/storage"
	"go.opentelemetry.io/otel/metric"

	"github.com/BurntSushi/toml"
	"google.golang.org/genai"
)

// Cloud Constants
const (
	ConfigFileBaseName  = ".env"
	ConfigFileExtension = ".toml"
	ConfigSeparator     = "."
	EnvConfigFilePrefix = "GCP_CONFIG_PREFIX"
	EnvConfigRuntime    = "GCP_RUNTIME"
)

// Simple utility to see if a file exists
func fileExists(in string) bool {
	_, err := os.Stat(in)
	return !errors.Is(err, os.ErrNotExist)
}

// LoadConfig The configuration loader, a hierarchical loader that allows environment overrides.
func LoadConfig(baseConfig interface{}) {
	configurationFilePrefix := os.Getenv(EnvConfigFilePrefix)
	if len(configurationFilePrefix) > 0 && !strings.HasSuffix(configurationFilePrefix, string(os.PathSeparator)) {
		configurationFilePrefix = configurationFilePrefix + string(os.PathSeparator)
	}

	runtimeEnvironment := os.Getenv(EnvConfigRuntime)
	if runtimeEnvironment == "" {
		runtimeEnvironment = "test"
	}

	// Read Base Config
	baseConfigFileName := configurationFilePrefix + ConfigFileBaseName + ConfigFileExtension
	fmt.Printf("Base Configuration File: %s\n", baseConfigFileName)

	// Override with environment config
	envConfigFileName := configurationFilePrefix + ConfigFileBaseName + ConfigSeparator + runtimeEnvironment + ConfigFileExtension
	fmt.Printf("Environment Configuration File: %s\n", envConfigFileName)

	if fileExists(baseConfigFileName) {
		_, err := toml.DecodeFile(baseConfigFileName, baseConfig)
		if err != nil {
			log.Fatalf("failed to decode base configuration file %s with error: %s", baseConfigFileName, err)
		}
	}

	if fileExists(envConfigFileName) {
		_, err := toml.DecodeFile(envConfigFileName, baseConfig)
		if err != nil {
			log.Fatalf("failed to decode environment configuration file: %s with error: %s", envConfigFileName, err)
		}
	}
}

// ContentGenerator is the model call GenerateMultiModalResponse needs;
// *QuotaAwareGenerativeAIModel implements it.
type ContentGenerator interface {
	GenerateContent(ctx context.Context, systemInstruction string, cacheName string, contents []*genai.Content, outputSchema *genai.Schema) (*genai.GenerateContentResponse, error)
}

// OptionsContentGenerator is optionally implemented by ContentGenerator
// implementations that accept per-request GenerateContentOptions.
type OptionsContentGenerator interface {
	GenerateContentWithOptions(ctx context.Context, systemInstruction string, cacheName string, contents []*genai.Content, outputSchema *genai.Schema, opts *GenerateContentOptions) (*genai.GenerateContentResponse, error)
}

// modelRetryPolicy is the retry policy for GenerateMultiModalResponse: the
// defaults (a package variable so tests can replace it).
var modelRetryPolicy = RetryPolicy{}

// GenerateMultiModalResponse runs a model request with capped exponential backoff and
// full jitter (RetryPolicy). It retries the errors Retryable accepts and empty
// responses; other errors (for example 400) are returned at once.
func GenerateMultiModalResponse(
	ctx context.Context,
	inputTokenCounter metric.Int64Counter,
	outputTokenCounter metric.Int64Counter,
	retryCounter metric.Int64Counter,
	model ContentGenerator,
	systemInstruction string,
	cacheName string,
	contents []*genai.Content,
	outputSchema *genai.Schema) (string, error) {
	return GenerateMultiModalResponseWithOptions(
		ctx,
		inputTokenCounter,
		outputTokenCounter,
		retryCounter,
		model,
		systemInstruction,
		cacheName,
		contents,
		outputSchema,
		nil,
	)
}

// GenerateMultiModalResponseWithOptions behaves like GenerateMultiModalResponse
// and, when opts sets a non-zero override, invokes OptionsContentGenerator. It
// returns a non-retryable error if non-zero options are supplied for a model
// that does not implement OptionsContentGenerator.
func GenerateMultiModalResponseWithOptions(
	ctx context.Context,
	inputTokenCounter metric.Int64Counter,
	outputTokenCounter metric.Int64Counter,
	retryCounter metric.Int64Counter,
	model ContentGenerator,
	systemInstruction string,
	cacheName string,
	contents []*genai.Content,
	outputSchema *genai.Schema,
	opts *GenerateContentOptions) (string, error) {
	attempt := 0
	var value string
	err := modelRetryPolicy.Do(ctx, func(ctx context.Context) error {
		if attempt > 0 {
			retryCounter.Add(ctx, 1)
		}
		attempt++
		var (
			resp *genai.GenerateContentResponse
			err  error
		)
		if opts != nil && (opts.MediaResolution != "" || opts.ThinkingLevel != "") {
			og, ok := model.(OptionsContentGenerator)
			if !ok {
				return fmt.Errorf("model %T does not support per-request GenerateContentOptions", model)
			}
			resp, err = og.GenerateContentWithOptions(ctx, systemInstruction, cacheName, contents, outputSchema, opts)
		} else {
			resp, err = model.GenerateContent(ctx, systemInstruction, cacheName, contents, outputSchema)
		}
		if err != nil {
			log.Printf("Model request failed (attempt %d): %v", attempt, err)
			return err
		}
		if resp == nil {
			return ErrEmptyResponse
		}
		if resp.UsageMetadata != nil {
			inputTokenCounter.Add(ctx, int64(resp.UsageMetadata.PromptTokenCount))
			outputTokenCounter.Add(ctx, int64(resp.UsageMetadata.CandidatesTokenCount))
		}
		value = responseText(resp)
		if value == "" {
			reason := emptyReason(resp)
			if isDeterministicBlock(resp) {
				log.Printf("Response blocked by model (attempt %d): %s", attempt, reason)
				return fmt.Errorf("%w: %s", ErrSafetyBlocked, reason)
			}
			log.Printf("Empty response from model (attempt %d): %s", attempt, reason)
			return ErrEmptyResponse
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return value, nil
}

func responseText(resp *genai.GenerateContentResponse) string {
	var value string
	for _, candidate := range resp.Candidates {
		if candidate != nil && candidate.Content != nil {
			for _, part := range candidate.Content.Parts {
				if part != nil {
					value += part.Text
				}
			}
		}
	}
	return value
}

func isDeterministicBlock(resp *genai.GenerateContentResponse) bool {
	if resp == nil {
		return false
	}
	if resp.PromptFeedback != nil {
		switch resp.PromptFeedback.BlockReason {
		case genai.BlockedReasonProhibitedContent,
			genai.BlockedReasonSafety,
			genai.BlockedReasonBlocklist,
			genai.BlockedReason("SPII"),
			genai.BlockedReason("IMAGE_SAFETY"):
			return true
		}
	}
	if len(resp.Candidates) == 0 {
		return false
	}
	for _, c := range resp.Candidates {
		if c == nil || !isDeterministicBlockFinishReason(c.FinishReason) {
			return false
		}
	}
	return true
}

func isDeterministicBlockFinishReason(reason genai.FinishReason) bool {
	switch reason {
	case genai.FinishReasonSafety,
		genai.FinishReasonRecitation,
		genai.FinishReasonBlocklist,
		genai.FinishReasonProhibitedContent,
		genai.FinishReasonSPII,
		genai.FinishReason("IMAGE_SAFETY"),
		genai.FinishReason("IMAGE_PROHIBITED_CONTENT"),
		genai.FinishReason("IMAGE_RECITATION"):
		return true
	default:
		return false
	}
}

// emptyReason describes why a response has no text: block reason, finish
// reasons, or "no candidates".
func emptyReason(resp *genai.GenerateContentResponse) string {
	var parts []string
	if resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != "" {
		parts = append(parts, fmt.Sprintf("blockReason=%s", resp.PromptFeedback.BlockReason))
	}
	for i, c := range resp.Candidates {
		if c != nil {
			parts = append(parts, fmt.Sprintf("candidate[%d].finishReason=%s", i, c.FinishReason))
		}
	}
	if len(resp.Candidates) == 0 {
		parts = append(parts, "no candidates")
	}
	return strings.Join(parts, " ")
}

// NewTextPart A delegate method for creating text parts
func NewTextPart(in string) []*genai.Content {
	return genai.Text(in)
}

// NewFileData A delegate method for creating File Data parts.
func NewFileData(in string, mimeType string) genai.FileData {
	return genai.FileData{FileURI: in, MIMEType: mimeType}
}

// ReadConfigBytes reads a configuration file (such as an ontology catalog or
// profiles TOML) from a gs:// URI, an absolute filesystem path, a path relative
// to GCP_CONFIG_PREFIX (when set), or a path relative to the current working
// directory.
func ReadConfigBytes(ctx context.Context, storageClient *storage.Client, path string) ([]byte, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("config file path must not be empty")
	}
	if strings.HasPrefix(trimmed, "gs://") {
		return readGCSConfigBytes(ctx, storageClient, trimmed)
	}
	if filepath.IsAbs(trimmed) {
		raw, err := os.ReadFile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("reading config file %s: %w", trimmed, err)
		}
		return raw, nil
	}
	var tried []string
	if prefix := strings.TrimSpace(os.Getenv(EnvConfigFilePrefix)); prefix != "" {
		if strings.HasPrefix(prefix, "gs://") {
			uri := strings.TrimRight(prefix, "/") + "/" + strings.TrimLeft(trimmed, "/")
			raw, err := readGCSConfigBytes(ctx, storageClient, uri)
			if err == nil {
				return raw, nil
			}
			if !errors.Is(err, storage.ErrObjectNotExist) {
				return nil, err
			}
			tried = append(tried, uri)
		} else {
			cand := filepath.Join(prefix, trimmed)
			if fileExists(cand) {
				raw, err := os.ReadFile(cand)
				if err != nil {
					return nil, fmt.Errorf("reading config file %s: %w", cand, err)
				}
				return raw, nil
			}
			tried = append(tried, cand)
		}
	}
	if fileExists(trimmed) {
		raw, err := os.ReadFile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("reading config file %s: %w", trimmed, err)
		}
		return raw, nil
	}
	tried = append(tried, trimmed)
	return nil, fmt.Errorf("config file %q not found (tried %s)", trimmed, strings.Join(tried, ", "))
}

func readGCSConfigBytes(ctx context.Context, storageClient *storage.Client, uri string) ([]byte, error) {
	rest := strings.TrimPrefix(uri, "gs://")
	idx := strings.IndexByte(rest, '/')
	if rest == uri || idx <= 0 || idx+1 >= len(rest) {
		return nil, fmt.Errorf("invalid GCS URI %q: expected gs://bucket/object", uri)
	}
	if storageClient == nil {
		return nil, fmt.Errorf("reading %s: storage client is required", uri)
	}
	bucket, object := rest[:idx], rest[idx+1:]
	rc, err := storageClient.Bucket(bucket).Object(object).NewReader(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", uri, err)
	}
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", uri, err)
	}
	return raw, nil
}
