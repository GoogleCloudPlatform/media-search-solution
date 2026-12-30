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
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/genai"
)

const (
	SEGMENT_SUMMARY_STEP_MODEL = "creative-flash"
)

func get_segment_summary(genaiRunConfig *common.GenaiRunConfig, mediaSummary *model.MediaSummary, contentType string, segmentSequenceNumber int, utts []Utterance, clipUse *clipStats, segShots *SegmentShots, shotStats *shotDescStats, videoSem chan struct{}) (string, error) {
	stepConfig, err := common.NewGenaiStepConfig(getSegmentSummaryStepKey(segmentSequenceNumber), genaiRunConfig, nil)
	if err != nil {
		return "", err
	}

	stepConfig.StepLogic = getSegmentSummaryLogicFunc(stepConfig, mediaSummary, contentType, segmentSequenceNumber, utts, clipUse, segShots, shotStats, videoSem)
	return stepConfig.StepLogic()
}

// getSegmentSummaryLogicFunc describes one segment. clipUse counts how the
// segment's request was sent. When segShots is non-empty, the model also
// describes each shot; shot descriptions are written under
// _derived/shot_descriptions/ before returning the compact segment JSON.
func getSegmentSummaryLogicFunc(config *common.GenaiStepConfig, mediaSummary *model.MediaSummary, contentType string, segmentSequenceNumber int, utts []Utterance, clipUse *clipStats, segShots *SegmentShots, shotStats *shotDescStats, videoSem chan struct{}) func() (string, error) {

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
		// Send the segment as its own clip from frame 0, named after its sequence
		// number, when the clip starts at most maxSegmentLeadInMs before it; the
		// model then counts time from the clip's keyframe (see clips.go). Do not
		// trim sub-second lead-ins with VideoMetadata.StartOffset: go-genai v1.79.1
		// rounds offsets with %.0fs (googleapis/go-genai#1160), so a 0.5-1.0 s
		// lead-in would round to 1s and hide up to 0.5 s of the segment's start.
		clipName := strconv.Itoa(segmentSequenceNumber + 1)
		outcome := useClip(config.GenaiRunConfig, generateContentConfig, clipName, startMs, endMs, maxSegmentLeadInMs)
		defer cleanupClip(&config.GenaiRunConfig.BasicRunConfig, clipName, outcome)
		clipUse.add(outcome)
		clipVideoURI, clipOriginMs, clipEndOffsetMs := shotVideoSource(generateContentConfig, config.GenaiRunConfig.GetInputFileGCSURI())
		if utts != nil {
			generateContentConfig.Prompt += transcriptPromptBlock(utts, generateContentConfig.TimeOriginMs, startMs, endMs, true)
		}

		if segShots != nil && len(segShots.Shots) > 0 {
			seq := segmentSequenceNumber + 1
			shotsCfg := config.GenaiRunConfig.CloudConfig.Shots
			resolved, err := validateShotDescribeConfig(shotsCfg)
			if err != nil {
				return "", err
			}
			makeShotClip := newGCSPerShotClipMaker(config.BasicRunConfig)
			generateSingleShot := func(parts []*genai.Part) (string, error) {
				escCfg := &common.GenerateContentConfig{
					ModelName:         SEGMENT_SUMMARY_STEP_MODEL,
					SystemInstruction: generateContentConfig.SystemInstruction,
					Schema:            model.NewSingleShotDescriptionSchema(),
					ThinkingLevel:     resolved.thinkingLevel,
				}
				return config.GenerateContentWithParts(escCfg, parts)
			}
			compact, desc, err := runSegmentShotDescription(config.BasicRunConfig.Ctx, segmentShotModeConfig{
				seq:                 seq,
				startLabel:          segmentTimeSpan.Start,
				endLabel:            segmentTimeSpan.End,
				originMs:            generateContentConfig.TimeOriginMs,
				videoURI:            clipVideoURI,
				videoOriginMs:       clipOriginMs,
				videoMaxEndOffsetMs: clipEndOffsetMs,
				basePrompt:          generateContentConfig.Prompt,
				segShots:            segShots,
				utts:                utts,
				shotsCfg:            shotsCfg,
				stats:               shotStats,
				makeShotClip:        makeShotClip,
				videoSem:            videoSem,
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
				extractFrame: extractFrameJPEG,
				generateChunk: func(parts []*genai.Part) (string, error) {
					chunkCfg := &common.GenerateContentConfig{
						ModelName:         SEGMENT_SUMMARY_STEP_MODEL,
						SystemInstruction: generateContentConfig.SystemInstruction,
						Schema:            model.NewShotDescriptionsChunkSchema(),
						MediaResolution:   resolved.mediaResolution,
						ThinkingLevel:     resolved.thinkingLevel,
					}
					return config.GenerateContentWithParts(chunkCfg, parts)
				},
				generateSingleShot: generateSingleShot,
			})
			if err != nil {
				return "", err
			}
			if shouldEscalateFlaggedShots(resolved.mode, resolved.escalation, desc) {
				if err := escalateFlaggedShots(config.BasicRunConfig.Ctx, desc, segShots, shotEscalationOptions{
					seq:                 seq,
					mode:                resolved.escalation,
					videoURI:            clipVideoURI,
					videoOriginMs:       clipOriginMs,
					videoMaxEndOffsetMs: clipEndOffsetMs,
					utts:                utts,
					maxPerSegment:       shotsCfg.DescribeEscalationMaxPerSegment,
					fps:                 shotsCfg.DescribeVideoFPS,
					makeShotClip:        makeShotClip,
					videoSem:            videoSem,
					stats:               shotStats,
					generate:            generateSingleShot,
				}); err != nil {
					return "", err
				}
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
