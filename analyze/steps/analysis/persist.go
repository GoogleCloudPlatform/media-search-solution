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
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

const (
	DefaultMovieTimeFormat = "15:04:05"
)

type InputObjects struct {
	ContentLength  int
	ContentSummary *model.MediaSummary
	Segments       []*model.Segment
	ObjectName     string // bucket/object of the analyzed media; source of the stable media ID
	FrameRate      string
	TranscriptURI  string
	// TranscriptStatus is ok, partial, failed or no_audio ("" when transcription is off).
	TranscriptStatus   string
	TranscriptCoverage float64
	ShotGrammarVocab   string
}

func persist_analysis_result(genaiRunConfig *common.GenaiRunConfig) {
	stepConfig, err := common.NewGenaiStepConfig(common.PERSIST_STEP, genaiRunConfig, nil)
	if err != nil {
		log.Fatal(err)
	}

	stepConfig.StepLogic = persistResultLogicFunc(stepConfig)
	stepConfig.RunStep()
}

func persistResultLogicFunc(config *common.GenaiStepConfig) func() (string, error) {
	return func() (string, error) {
		inputObjects, err := getInputObjects(config.GenaiRunConfig)
		if err != nil {
			return "", err
		}

		for _, segment := range inputObjects.Segments {
			if segment.EndMs > 0 {
				continue // exact times from the windowed segmentation
			}
			segment.Start = correctTimestamp(segment.Start, inputObjects.ContentLength)
			segment.End = correctTimestamp(segment.End, inputObjects.ContentLength)
		}

		sort.SliceStable(inputObjects.Segments, func(i, j int) bool {
			a, b := inputObjects.Segments[i], inputObjects.Segments[j]
			if a.EndMs > 0 && b.EndMs > 0 {
				return a.StartMs < b.StartMs // exact times; HH:MM:SS would tie within a second
			}
			t, _ := time.Parse(DefaultMovieTimeFormat, a.Start)
			tt, _ := time.Parse(DefaultMovieTimeFormat, b.Start)
			return t.Before(tt)
		})

		return writeToBigQuery(config.GenaiRunConfig, createPersistObj(inputObjects))
	}
}

func writeToBigQuery(config *common.GenaiRunConfig, persistObj *model.Media) (string, error) {
	bqInserter := config.BigQueryClient.
		Dataset(config.CloudConfig.BigQueryDataSource.DatasetName).
		Table(config.CloudConfig.BigQueryDataSource.MediaTable).Inserter()
	if err := bqInserter.Put(config.Ctx, persistObj); err != nil {
		return "", err
	}
	return persistObj.Id, nil

}
func createPersistObj(inputObjects *InputObjects) *model.Media {
	// The ID comes from the analyzed object, not the model-generated title:
	// two different files that get the same title must not share an ID.
	media := model.NewMedia(inputObjects.ObjectName)
	media.Title = inputObjects.ContentSummary.Title
	media.Category = inputObjects.ContentSummary.Category
	media.Summary = inputObjects.ContentSummary.Summary
	media.MediaUrl = inputObjects.ContentSummary.MediaUrl
	media.LengthInSeconds = inputObjects.ContentLength
	media.Director = inputObjects.ContentSummary.Director
	media.ReleaseYear = inputObjects.ContentSummary.ReleaseYear
	media.Genre = inputObjects.ContentSummary.Genre
	media.Rating = inputObjects.ContentSummary.Rating
	media.Cast = append(media.Cast, inputObjects.ContentSummary.Cast...)
	media.Segments = append(media.Segments, inputObjects.Segments...)
	media.FrameRate = inputObjects.FrameRate
	media.TranscriptURI = inputObjects.TranscriptURI
	media.TranscriptStatus = inputObjects.TranscriptStatus
	media.TranscriptCoverage = inputObjects.TranscriptCoverage
	media.ShotGrammarVocab = inputObjects.ShotGrammarVocab
	return media
}

func getInputObjects(config *common.GenaiRunConfig) (*InputObjects, error) {
	inputParameter := []string{
		common.CONTENT_LENGTH_STEP,
		common.CONTENT_SUMMARY_STEP,
	}
	inputValues := config.BasicRunConfig.GetStepsOutput(inputParameter)
	inpubObjects := &InputObjects{}
	inpubObjects.ContentLength, _ = strconv.Atoi(inputValues[common.CONTENT_LENGTH_STEP])
	contentSummary := &model.MediaSummary{}
	json.Unmarshal([]byte(inputValues[common.CONTENT_SUMMARY_STEP]), contentSummary)
	inpubObjects.ContentSummary = contentSummary
	inpubObjects.ObjectName = config.BasicRunConfig.InputBucket + "/" + config.BasicRunConfig.InputFile
	if probe, err := loadProbe(&config.BasicRunConfig); err == nil { // if NO error: optional field
		inpubObjects.FrameRate = probe.FrameRate
	}
	transcriptDoc, transcript := loadTranscriptDoc(&config.BasicRunConfig)
	utts, words := usableTranscript(transcriptDoc)
	inpubObjects.TranscriptURI = transcript.URI
	inpubObjects.TranscriptStatus = transcript.Status
	inpubObjects.TranscriptCoverage = transcript.Coverage

	segmentStepKeys := make([]string, len(contentSummary.SegmentTimeStamps))
	segments := make([]*model.Segment, 0)
	for i := range contentSummary.SegmentTimeStamps {
		segmentStepKeys[i] = getSegmentSummaryStepKey(i)
	}

	segmentStepValues := config.BasicRunConfig.GetStepsOutput(segmentStepKeys)

	for i, stepKey := range segmentStepKeys {
		segmentValue, ok := segmentStepValues[stepKey]
		if !ok {
			continue // Or handle missing segment summary
		}
		segment := &model.Segment{}
		json.Unmarshal([]byte(segmentValue), segment)
		if segment.SequenceNumber == 0 {
			log.Printf("Warning: Segment for step %s has sequence number 0. Overwriting with %d.", stepKey, i+1)
			segment.SequenceNumber = i + 1
		}
		// The summary step's time span is authoritative for the segment's times.
		if span := contentSummary.SegmentTimeStamps[i]; span != nil && span.EndMs > 0 {
			segment.Start, segment.End = span.Start, span.End
			segment.StartMs, segment.EndMs = span.StartMs, span.EndMs
			segment.BoundarySource = span.Source
			if utts != nil {
				segment.Transcript = transcriptText(utts, span.StartMs, span.EndMs)
			}
		}
		if segment.Script == "" {
			log.Printf("Warning: Segment for step %s has empty script. Skipping.", stepKey)
			continue
		}
		segments = append(segments, segment)
	}
	if shotDescribeEnabled(config.CloudConfig) {
		shotsBySeq := loadSegmentShots(&config.BasicRunConfig)
		inpubObjects.ShotGrammarVocab = applySegmentShots(segments, shotsBySeq, func(seq int) (*SegmentShotDescriptions, error) {
			var desc SegmentShotDescriptions
			err := readDerived(&config.BasicRunConfig, shotDescriptionsObject(&config.BasicRunConfig, seq), &desc)
			if err != nil {
				if !errors.Is(err, storage.ErrObjectNotExist) {
					log.Printf("Warning: could not read shot descriptions for segment %d: %v", seq, err)
				}
				return nil, err
			}
			return &desc, nil
		})
		applyShotTranscripts(segments, words, utts)
	}
	inpubObjects.Segments = segments

	return inpubObjects, nil
}

// usableTranscript returns the transcript's utterances and words only when the
// document passed the speech-presence guard (HasSpeech is true), so stray words
// from non-speech media (e.g. music or ambience) never leak into shot
// transcripts or shot embeddings.
func usableTranscript(doc *Transcript) ([]Utterance, []Word) {
	if doc == nil || !doc.HasSpeech {
		return nil, nil
	}
	return doc.Utterances, doc.Words
}

// applyShotTranscripts populates Transcript, TranscriptContinuesPrev, and
// TranscriptContinuesNext on every persisted shot using word-midpoint slicing.
// When words is empty it leaves all shots untouched. The chronologically last
// shot uses an inclusive end bound so a trailing word whose midpoint lands on
// end_ms is not dropped; all earlier shots use [start_ms, end_ms) so contiguous
// shots across segments never duplicate a boundary word.
func applyShotTranscripts(segments []*model.Segment, words []Word, utts []Utterance) {
	if len(words) == 0 {
		return
	}
	idx := newShotTranscriptIndex(words, utts)
	if len(idx.byMid) == 0 {
		return
	}
	var lastShot *model.Shot
	for _, seg := range segments {
		if seg == nil {
			continue
		}
		for _, sh := range seg.Shots {
			if sh == nil || sh.EndMs <= sh.StartMs {
				continue
			}
			if lastShot == nil || sh.EndMs > lastShot.EndMs || (sh.EndMs == lastShot.EndMs && sh.StartMs > lastShot.StartMs) {
				lastShot = sh
			}
		}
	}
	for _, seg := range segments {
		if seg == nil {
			continue
		}
		for _, sh := range seg.Shots {
			if sh == nil {
				continue
			}
			sh.Transcript, sh.TranscriptContinuesPrev, sh.TranscriptContinuesNext = idx.slice(
				sh.StartMs, sh.EndMs, sh == lastShot,
			)
		}
	}
}

func formatSeconds(totalSeconds int) string {
	hours := totalSeconds / 3600
	minutes := (totalSeconds % 3600) / 60
	seconds := totalSeconds % 60
	return fmt.Sprintf("%02d:%02d:%02d", hours, minutes, seconds)
}

// correctTimestamp attempts to fix malformed HH:MM:SS timestamps that are out of
// the video's duration range. It checks for a common LLM error where minutes
// are written as hours and seconds as minutes.
func correctTimestamp(timestampStr string, videoLength int) string {
	parts := strings.Split(timestampStr, ":")
	if len(parts) != 3 {
		return timestampStr
	}

	h, errH := strconv.Atoi(parts[0])
	m, errM := strconv.Atoi(parts[1])
	s, errS := strconv.Atoi(parts[2])

	if errH != nil || errM != nil || errS != nil {
		return timestampStr
	}

	originalSeconds := h*3600 + m*60 + s

	// If the timestamp is already valid, return it.
	if originalSeconds <= videoLength {
		return timestampStr
	}

	// The timestamp is out of bounds. Let's check for a common mix-up:
	// HH:MM:SS from the LLM should have been 00:HH:MM.
	correctedSeconds := h*60 + m
	if correctedSeconds <= videoLength {
		correctedTimestamp := fmt.Sprintf("00:%02d:%02d", h, m)
		return correctedTimestamp
	}

	// If correction is still out of bounds, clamp to video length as a last resort.
	clampedTimestamp := formatSeconds(videoLength)
	return clampedTimestamp
}
