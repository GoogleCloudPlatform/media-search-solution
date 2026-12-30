// Copyright 2025 Google, LLC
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
// Author: kingman (Charlie Wang)

package common

import (
	"encoding/json"
	"fmt"
	"hash/crc32"
	"log"
	"strconv"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/genai"
)

type GenAICounter struct {
	InputCounter  metric.Int64Counter
	OutputCounter metric.Int64Counter
	RetryCounter  metric.Int64Counter
}

type GenaiStepConfig struct {
	BasicStepConfig
	GenaiRunConfig *GenaiRunConfig
	Counters       *GenAICounter
}

type GenerateContentConfig struct {
	ModelName         string
	SystemInstruction string
	Prompt            string
	StartOffset       int
	EndOffset         int
	// StartOffsetMs/EndOffsetMs override StartOffset/EndOffset (seconds) when
	// EndOffsetMs > 0, for frame-accurate clipping intervals.
	StartOffsetMs int64
	EndOffsetMs   int64
	// FileURI is the video the clipping interval refers to. Empty means the
	// analyzed media file; a clip cut from it sets its own URI, and the offsets
	// are then relative to the start of the clip.
	FileURI string
	// TimeOriginMs is the media time that the model's timestamps count from in
	// this request: the start of the clipping interval inside the analyzed
	// media, or the clip's first frame for a clip sent from its start. It isn't
	// sent; callers use it to convert times between the prompt, the response
	// and the media.
	TimeOriginMs    int64
	Schema          *genai.Schema
	MediaResolution genai.MediaResolution
	ThinkingLevel   genai.ThinkingLevel
}

func (c *GenerateContentConfig) contentOptions() *cloud.GenerateContentOptions {
	if c == nil || (c.MediaResolution == "" && c.ThinkingLevel == "") {
		return nil
	}
	return &cloud.GenerateContentOptions{
		MediaResolution: c.MediaResolution,
		ThinkingLevel:   c.ThinkingLevel,
	}
}

// clipInterval returns the clipping interval of the request.
func (c *GenerateContentConfig) clipInterval() (time.Duration, time.Duration) {
	if c.EndOffsetMs > 0 {
		return time.Duration(c.StartOffsetMs) * time.Millisecond, time.Duration(c.EndOffsetMs) * time.Millisecond
	}
	return time.Duration(c.StartOffset) * time.Second, time.Duration(c.EndOffset) * time.Second
}

func NewGenaiStepConfig(stepKey string, genaiRunConfig *GenaiRunConfig, stepLogic func() (string, error)) (*GenaiStepConfig, error) {
	basicStepConfig := NewBasicStepConfig(&genaiRunConfig.BasicRunConfig, stepKey, stepLogic)
	inputCounter, _ := genaiRunConfig.Meter.Int64Counter(stepKey + ".gemini.token.input")
	outputCounter, _ := genaiRunConfig.Meter.Int64Counter(stepKey + ".gemini.token.output")
	retryCounter, _ := genaiRunConfig.Meter.Int64Counter(stepKey + ".gemini.token.retry")
	counters := &GenAICounter{
		InputCounter:  inputCounter,
		OutputCounter: outputCounter,
		RetryCounter:  retryCounter,
	}
	return &GenaiStepConfig{
		BasicStepConfig: *basicStepConfig,
		GenaiRunConfig:  genaiRunConfig,
		Counters:        counters,
	}, nil
}

func getContentCacheMetaDataKey(modelName string, systemInstructionCacheId string) string {
	return fmt.Sprintf("%s_%s_%s", "ims_genai_cache", modelName, systemInstructionCacheId)
}

func getSystemInstructionCacheId(systemInstruction *genai.Content) string {
	if systemInstruction == nil || len(systemInstruction.Parts) == 0 {
		return "no_system_instruction"
	}
	var instructionText string
	for _, part := range systemInstruction.Parts {
		instructionText += part.Text
	}
	checksum := crc32.ChecksumIEEE([]byte(instructionText))
	return strconv.FormatUint(uint64(checksum), 16)
}

func (config *GenaiStepConfig) loadGenaiContentCacheFromMetadata(cacheMetaDataKey string) *genai.CachedContent {
	cacheStatus := config.BasicRunConfig.GetStepStatusByKey(cacheMetaDataKey)
	if cacheStatus != nil && cacheStatus.Status == StepCompleted {
		var cachedContent genai.CachedContent
		if err := json.Unmarshal([]byte(cacheStatus.Output), &cachedContent); err == nil {
			if cachedContent.ExpireTime.After(time.Now()) {
				log.Printf("Reuse cache: %s", cachedContent.Name)
				return &cachedContent
			}
		}
	}
	return nil
}

func (config *GenaiStepConfig) createGenaiContentCache(modelName string, contents []*genai.Content, systemInstruction *genai.Content) (*genai.CachedContent, error) {
	model := config.GenaiRunConfig.AgentModels[modelName]
	return config.GenaiRunConfig.GenAIClient.Caches.Create(config.BasicRunConfig.Ctx, model.ModelName, &genai.CreateCachedContentConfig{
		Contents:          contents,
		SystemInstruction: systemInstruction,
	})
}

func (config *GenaiStepConfig) persistGenaiContentCache(cachedContent *genai.CachedContent, cacheMetaDataKey string) {
	contentCacheStr, err := json.Marshal(cachedContent)
	if err != nil {
		return
	}
	status := StepStatus{
		Output: string(contentCacheStr),
		Status: StepCompleted,
	}
	statusBytes, err := json.Marshal(status)
	if err != nil {
		return
	}
	if _, err := config.UpdateGCSObjectMetadata(
		map[string]string{
			cacheMetaDataKey: string(statusBytes),
		}); err != nil {
		return
	}
}

func (config *GenaiStepConfig) getGenaiContentCache(modelName string, systemInstruction *genai.Content) (*genai.CachedContent, error) {
	systemInstructionCacheId := getSystemInstructionCacheId(systemInstruction)
	cacheMetaDataKey := getContentCacheMetaDataKey(modelName, systemInstructionCacheId)
	cachedContent := config.loadGenaiContentCacheFromMetadata(cacheMetaDataKey)
	if cachedContent != nil {
		return cachedContent, nil
	}

	gcsFileLink := config.GenaiRunConfig.GetInputFileGCSURI()
	contents := []*genai.Content{
		{Parts: []*genai.Part{
			genai.NewPartFromURI(gcsFileLink, GENAI_INPUT_FILE_TYPE),
		},
			Role: "user"},
	}

	genaiContentCache, err := config.createGenaiContentCache(modelName, contents, systemInstruction)
	if err != nil {
		return nil, err
	}

	config.persistGenaiContentCache(genaiContentCache, cacheMetaDataKey)

	return genaiContentCache, nil
}
func (config *GenaiStepConfig) GenerateContent(generateContentConfig *GenerateContentConfig) (string, error) {
	contents := []*genai.Content{
		{Parts: []*genai.Part{
			genai.NewPartFromText(generateContentConfig.Prompt),
		},
			Role: genai.RoleUser},
	}

	genaiContentCache, _ := config.getGenaiContentCache(
		generateContentConfig.ModelName,
		genai.NewContentFromText(generateContentConfig.SystemInstruction, genai.RoleUser))

	var contentCacheName string
	var systemInstruction string
	if genaiContentCache != nil {
		contentCacheName = genaiContentCache.Name
		systemInstruction = ""
	} else {
		contents[0].Parts = append(contents[0].Parts, &genai.Part{
			FileData: &genai.FileData{
				FileURI:  config.GenaiRunConfig.GetInputFileGCSURI(),
				MIMEType: GENAI_INPUT_FILE_TYPE,
			},
		})
		contentCacheName = ""
		systemInstruction = generateContentConfig.SystemInstruction
	}

	return cloud.GenerateMultiModalResponse(
		config.BasicRunConfig.Ctx,
		config.Counters.InputCounter,
		config.Counters.OutputCounter,
		config.Counters.RetryCounter,
		config.GenaiRunConfig.AgentModels[generateContentConfig.ModelName],
		systemInstruction,
		contentCacheName,
		contents,
		generateContentConfig.Schema)

}

// GenerateContentWithClippingInterval calls the model on part of a video: the
// clipping interval inside generateContentConfig.FileURI (a clip cut from the
// analyzed media) or, when FileURI is empty, inside the analyzed media file.
// It doesn't create a context cache: each interval is requested once, so a
// cache would only add a request and storage charges.
func (config *GenaiStepConfig) GenerateContentWithClippingInterval(generateContentConfig *GenerateContentConfig) (string, error) {
	fileURI := generateContentConfig.FileURI
	if fileURI == "" {
		fileURI = config.GenaiRunConfig.GetInputFileGCSURI()
	}
	startOffset, endOffset := generateContentConfig.clipInterval()

	return cloud.GenerateMultiModalResponse(
		config.BasicRunConfig.Ctx,
		config.Counters.InputCounter,
		config.Counters.OutputCounter,
		config.Counters.RetryCounter,
		config.GenaiRunConfig.AgentModels[generateContentConfig.ModelName],
		generateContentConfig.SystemInstruction,
		"", // no context cache
		clippedContents(generateContentConfig.Prompt, fileURI, startOffset, endOffset),
		generateContentConfig.Schema)
}

// GenerateContentWithParts calls the model with caller-supplied user parts
// (such as interleaved text labels, inline image frames, or video references)
// without creating a context cache.
func (config *GenaiStepConfig) GenerateContentWithParts(cfg *GenerateContentConfig, parts []*genai.Part) (string, error) {
	return cloud.GenerateMultiModalResponseWithOptions(
		config.BasicRunConfig.Ctx,
		config.Counters.InputCounter,
		config.Counters.OutputCounter,
		config.Counters.RetryCounter,
		config.GenaiRunConfig.AgentModels[cfg.ModelName],
		cfg.SystemInstruction,
		"", // no context cache
		userPartsContents(parts),
		cfg.Schema,
		cfg.contentOptions())
}

func userPartsContents(parts []*genai.Part) []*genai.Content {
	return []*genai.Content{{
		Role:  genai.RoleUser,
		Parts: parts,
	}}
}

// clippedContents is the request for a prompt about [start, end] of the video at fileURI.
func clippedContents(prompt, fileURI string, start, end time.Duration) []*genai.Content {
	return []*genai.Content{{
		Role: genai.RoleUser,
		Parts: []*genai.Part{
			genai.NewPartFromText(prompt),
			{
				FileData:      &genai.FileData{FileURI: fileURI, MIMEType: GENAI_INPUT_FILE_TYPE},
				VideoMetadata: &genai.VideoMetadata{StartOffset: start, EndOffset: end},
			},
		},
	}}
}
