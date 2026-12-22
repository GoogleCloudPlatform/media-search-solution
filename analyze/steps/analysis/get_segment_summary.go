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
// Author: rrmcguinness (Ryan McGuinness)
//         kingman (Charlie Wang)

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/genai"
)

const (
	SEGMENT_SUMMARY_STEP_MODEL = "creative-flash"
)

func get_segment_summary(genaiRunConfig *common.GenaiRunConfig, mediaSummary *model.MediaSummary, contentType string, segmentSequenceNumber int, utts []Utterance, clipUse *clipStats, segShots *SegmentShots, shotStats *shotDescStats, frameCache *shotFrameCache) (string, error) {
	stepConfig, err := common.NewGenaiStepConfig(getSegmentSummaryStepKey(segmentSequenceNumber), genaiRunConfig, nil)
	if err != nil {
		return "", err
	}

	stepConfig.StepLogic = getSegmentSummaryLogicFunc(stepConfig, mediaSummary, contentType, segmentSequenceNumber, utts, clipUse, segShots, shotStats, frameCache)
	return stepConfig.StepLogic()
}

// getSegmentSummaryLogicFunc describes one segment. clipUse counts how the
// segment's request was sent. When segShots is non-empty, the model also
// describes each shot; shot descriptions are written under
// _derived/shot_descriptions/ before returning the compact segment JSON.
func getSegmentSummaryLogicFunc(config *common.GenaiStepConfig, mediaSummary *model.MediaSummary, contentType string, segmentSequenceNumber int, utts []Utterance, clipUse *clipStats, segShots *SegmentShots, shotStats *shotDescStats, frameCache *shotFrameCache) func() (string, error) {

	return func() (string, error) {
		prompt, err := generateSegmentSummaryPrompt(config, mediaSummary, contentType, segmentSequenceNumber)
		if err != nil {
			return "", err
		}

		segmentTimeSpan := mediaSummary.SegmentTimeStamps[segmentSequenceNumber]

		startOffset, err := getTimeDurationFrom(segmentTimeSpan.Start)
		if err != nil {
			return "", fmt.Errorf("invalid start timestamp format for segment %d: %w", segmentSequenceNumber, err)
		}
		endOffset, err := getTimeDurationFrom(segmentTimeSpan.End)
		if err != nil {
			return "", fmt.Errorf("invalid end timestamp format for segment %d: %w", segmentSequenceNumber, err)
		}

		generateContentConfig := &common.GenerateContentConfig{
			ModelName:         SEGMENT_SUMMARY_STEP_MODEL,
			SystemInstruction: config.GenaiRunConfig.TemplateService.GetTemplateBy(contentType).SystemInstructions,
			Prompt:            prompt,
			StartOffset:       startOffset,
			EndOffset:         endOffset,
			Schema:            model.NewSegmentExtractorSchema(),
		}
		startMs, endMs := int64(startOffset)*1000, int64(endOffset)*1000
		if segmentTimeSpan.EndMs > 0 {
			// Windowed segmentation: frame-accurate clip and the segment's transcript.
			startMs, endMs = segmentTimeSpan.StartMs, segmentTimeSpan.EndMs
			generateContentConfig.StartOffsetMs = startMs
			generateContentConfig.EndOffsetMs = endMs
		}
		generateContentConfig.TimeOriginMs = startMs
		// Send the segment as its own clip, named after its sequence number, when
		// the clip starts at most maxSegmentLeadInMs before it. When shot
		// descriptions are enabled, trim any preceding keyframe lead-in so the
		// model starts at startMs (matching TimeOriginMs and relative prompt
		// timestamps) rather than the tail of the previous segment; otherwise keep
		// the untrimmed clip behavior unchanged.
		clipName := strconv.Itoa(segmentSequenceNumber + 1)
		outcome := useClip(config.GenaiRunConfig, generateContentConfig, clipName, startMs, endMs, maxSegmentLeadInMs)
		defer cleanupClip(&config.GenaiRunConfig.BasicRunConfig, clipName, outcome)
		clipUse.add(outcome)
		trimClipLeadInIfEnabled(generateContentConfig, startMs, config.GenaiRunConfig.CloudConfig)
		if utts != nil {
			generateContentConfig.Prompt += transcriptPromptBlock(utts, generateContentConfig.TimeOriginMs, startMs, endMs, true)
		}

		if segShots != nil && len(segShots.Shots) > 0 {
			seq := segmentSequenceNumber + 1
			shotsCfg := config.GenaiRunConfig.CloudConfig.Shots
			mediaRes, err := resolveDescribeMediaResolution(shotsCfg.DescribeMediaResolution)
			if err != nil {
				return "", err
			}
			thinkingLevel, err := resolveDescribeThinkingLevel(shotsCfg.DescribeThinkingLevel)
			if err != nil {
				return "", err
			}
			extract := extractFrameJPEG
			if frameCache != nil {
				extract = func(ctx context.Context, mediaPath string, tsMs int64) ([]byte, error) {
					return frameCache.GetOrExtract(ctx, mediaPath, tsMs, extractFrameJPEG)
				}
			}
			compact, desc, err := runSegmentShotDescription(config.BasicRunConfig.Ctx, segmentShotModeConfig{
				seq:        seq,
				startMs:    startMs,
				startLabel: segmentTimeSpan.Start,
				endLabel:   segmentTimeSpan.End,
				originMs:   generateContentConfig.TimeOriginMs,
				basePrompt: generateContentConfig.Prompt,
				segShots:   segShots,
				utts:       utts,
				shotsCfg:   shotsCfg,
				stats:      shotStats,
				generateVideo: func(p string, withShotsSchema bool) (string, error) {
					req := *generateContentConfig
					req.Prompt = p
					if withShotsSchema {
						req.Schema = model.NewSegmentExtractorWithShotsSchema()
					}
					return config.GenerateContentWithClippingInterval(&req)
				},
				resolveMediaPath: func() (string, error) {
					return inputPath(config.BasicRunConfig)
				},
				extractFrame: extract,
				generateChunk: func(parts []*genai.Part) (string, error) {
					chunkCfg := &common.GenerateContentConfig{
						ModelName:         SEGMENT_SUMMARY_STEP_MODEL,
						SystemInstruction: generateContentConfig.SystemInstruction,
						Schema:            model.NewShotDescriptionsChunkSchema(),
						MediaResolution:   mediaRes,
						ThinkingLevel:     thinkingLevel,
					}
					return config.GenerateContentWithParts(chunkCfg, parts)
				},
			})
			if err != nil {
				return "", err
			}
			// Persist the derived shot descriptions before returning compact JSON
			// so StepCompleted is only written once the derived file is durable.
			saveSegmentShotDescriptions(seq, desc, shotStats, func(d *SegmentShotDescriptions) error {
				_, werr := writeDerived(config.BasicRunConfig, shotDescriptionsObject(config.BasicRunConfig, seq), d)
				return werr
			})
			return compact, nil
		}

		return config.GenerateContentWithClippingInterval(generateContentConfig)
	}
}

// trimClipLeadInIfEnabled trims a segment clip's keyframe lead-in only when
// shot descriptions are enabled (so non-shot segment summaries preserve their
// untrimmed clip behavior).
func trimClipLeadInIfEnabled(req *common.GenerateContentConfig, startMs int64, cfg *cloud.Config) {
	if cfg == nil || !shotDescribeEnabled(cfg) {
		return
	}
	trimClipLeadIn(req, startMs)
}

// trimClipLeadIn advances a segment clip request's StartOffsetMs and
// TimeOriginMs past any preceding keyframe lead-in so the model begins at
// startMs rather than the tail of the prior segment. It leaves EndOffsetMs
// relative to the clip start untouched and is a no-op for whole-file requests,
// clips whose keyframe already sits at or after startMs, or clips whose
// EndOffsetMs would not remain strictly greater than the shifted StartOffsetMs.
func trimClipLeadIn(req *common.GenerateContentConfig, startMs int64) {
	if req == nil || req.FileURI == "" || req.TimeOriginMs >= startMs {
		return
	}
	leadInMs := startMs - req.TimeOriginMs
	if req.EndOffsetMs <= req.StartOffsetMs+leadInMs {
		return
	}
	req.StartOffsetMs += leadInMs
	req.TimeOriginMs = startMs
}

func getTimeDurationFrom(timestamp string) (int, error) {
	parts := strings.Split(timestamp, ":")
	var hours, minutes, seconds int
	var err error

	switch len(parts) {
	case 2: // "mm:ss"
		minutes, err = strconv.Atoi(parts[0])
		if err != nil {
			return 0, fmt.Errorf("invalid minutes: %w", err)
		}
		seconds, err = strconv.Atoi(parts[1])
		if err != nil {
			return 0, fmt.Errorf("invalid seconds: %w", err)
		}
	case 3: // "hh:mm:ss"
		hours, err = strconv.Atoi(parts[0])
		if err != nil {
			return 0, fmt.Errorf("invalid hours: %w", err)
		}
		minutes, err = strconv.Atoi(parts[1])
		if err != nil {
			return 0, fmt.Errorf("invalid minutes: %w", err)
		}
		seconds, err = strconv.Atoi(parts[2])
		if err != nil {
			return 0, fmt.Errorf("invalid seconds: %w", err)
		}
	default:
		return 0, fmt.Errorf("invalid time format: %s", timestamp)
	}
	return hours*3600 + minutes*60 + seconds, nil

}

// getSegmentSummaryStepKey generates the step key for a segment summary.
// The segmentSequenceNumber is the 0-based index of the segment in the array,
// but for storage and display purposes, it is converted to a 1-based index.
func getSegmentSummaryStepKey(segmentSequenceNumber int) string {
	return common.SEGMENT_SUMMARY_STEP_PREFIX + strconv.Itoa(segmentSequenceNumber+1)
}

func generateSegmentSummaryPrompt(config *common.GenaiStepConfig, mediaSummary *model.MediaSummary, contentType string, segmentSequanceNumber int) (string, error) {
	template := config.GenaiRunConfig.TemplateService.GetTemplateBy(contentType).SegmentPrompt
	templateParams := make(map[string]string)
	exampleSegment := model.GetExampleSegment()
	exampleJson, _ := json.Marshal(exampleSegment)
	exampleText := string(exampleJson)
	castString := ""
	for _, cast := range mediaSummary.Cast {
		castString += fmt.Sprintf("%s - %s\n", cast.CharacterName, cast.ActorName)
	}
	timeSpan := mediaSummary.SegmentTimeStamps[segmentSequanceNumber]
	summaryText := fmt.Sprintf("Title:%s\nSummary:\n\n%s\nCast:\n\n%v\n", mediaSummary.Title, mediaSummary.Summary, castString)
	templateParams["SEQUENCE"] = fmt.Sprintf("%d", segmentSequanceNumber+1)
	templateParams["SUMMARY_DOCUMENT"] = summaryText
	templateParams["TIME_START"] = timeSpan.Start
	templateParams["TIME_END"] = timeSpan.End
	templateParams["EXAMPLE_JSON"] = exampleText

	var doc bytes.Buffer
	if err := template.Execute(&doc, templateParams); err != nil {
		return "", err
	}
	return doc.String(), nil
}
