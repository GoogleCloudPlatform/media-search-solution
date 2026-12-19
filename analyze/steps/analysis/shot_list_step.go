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

// ims_shot_list: the shots inside each segment, from the cut pass's scene
// scores and the final segment boundaries. Written to _derived/shots/<object>.json
// and read by get_segment_summaries and persist when [shots] describe is enabled.

import (
	"encoding/json"
	"fmt"
	"log"
	"strconv"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

// ShotList is stored at _derived/shots/<object>.json.
type ShotList struct {
	Settings ShotSettings   `json:"settings"`
	Segments []SegmentShots `json:"segments"`
}

// ShotSettings records what the list was built with, so lists from different
// settings can be told apart.
type ShotSettings struct {
	// Frames tells which scores the cuts were picked from: FramesDedup,
	// FramesRaw or FramesSnapping.
	Frames           string  `json:"frames"`
	CutThreshold     float64 `json:"cut_threshold"`
	StrongThreshold  float64 `json:"strong_threshold"` // always a cut (segmentation.scene_threshold)
	MinShotMs        int     `json:"min_shot_ms"`
	MotionGuard      bool    `json:"motion_guard"`
	MotionNeighbours int     `json:"motion_neighbours"`
	MotionWindowMs   int     `json:"motion_window_ms"`
	MotionScore      float64 `json:"motion_score"`
	// Scored is false when the boundary data predates stored scores, so only
	// the cuts above segmentation.scene_threshold were available (Frames is
	// FramesSnapping).
	Scored          bool `json:"scored"`
	SnapTransitions bool `json:"snap_transitions,omitempty"`
}

func get_shot_list(genaiRunConfig *common.GenaiRunConfig) {
	cfg := &genaiRunConfig.BasicRunConfig
	step := common.NewBasicStepConfig(cfg, common.SHOT_LIST_STEP, nil)
	if step.StepCompleted() {
		log.Printf("Step %s already completed for %s/%s, skipping step", common.SHOT_LIST_STEP, cfg.InputBucket, cfg.InputFile)
		return
	}
	seg := segmentationDefaults(genaiRunConfig.CloudConfig.Segmentation)
	shots := shotsDefaults(genaiRunConfig.CloudConfig.Shots, seg)
	out, err := buildAndWriteShotList(cfg, seg, shots)
	if err != nil {
		// Shot descriptions are optional, so log and continue without marking
		// the step completed so a task retry can try again.
		log.Printf("Warning: shot list for %s: %v", cfg.InputFile, err)
		return
	}
	step.StepLogic = func() (string, error) { return out, nil }
	step.RunStep()
}

func assembleShotList(cand CandidateData, spans []*model.TimeSpan, fps FrameRate, seg cloud.Segmentation, shots cloud.Shots) ShotList {
	strong, _ := strconv.ParseFloat(seg.SceneThreshold, 64)
	frames, source := shotFrames(cand, dropRepeatedFrames(shots))
	return ShotList{
		Settings: ShotSettings{
			Frames: source, CutThreshold: shots.CutThreshold, StrongThreshold: strong, MinShotMs: shots.MinShotMs,
			MotionGuard: shots.MotionGuard, MotionNeighbours: shots.MotionNeighbours,
			MotionWindowMs: shots.MotionWindowMs, MotionScore: shots.MotionScore, Scored: source != FramesSnapping,
			SnapTransitions: seg.SnapTransitions,
		},
		Segments: buildShotList(spans, shotCuts(frames, shots, strong, fps), int64(shots.MinShotMs), seg.SnapTransitions),
	}
}

func buildAndWriteShotList(cfg *common.BasicRunConfig, seg cloud.Segmentation, shots cloud.Shots) (string, error) {
	probe, err := loadProbe(cfg)
	if err != nil {
		return "", err
	}
	if probe.FrameRate == "" {
		return `{"skipped":"no video stream"}`, nil
	}
	var summary model.MediaSummary
	raw := cfg.GetStepsOutput([]string{common.CONTENT_SUMMARY_STEP})[common.CONTENT_SUMMARY_STEP]
	if err := json.Unmarshal([]byte(raw), &summary); err != nil {
		return "", fmt.Errorf("read %s output: %w", common.CONTENT_SUMMARY_STEP, err)
	}
	if len(summary.SegmentTimeStamps) > 0 && summary.SegmentTimeStamps[0].EndMs <= 0 {
		return `{"skipped":"segments have no millisecond times"}`, nil
	}
	var cand CandidateData
	if err := readDerived(cfg, derivedObject("boundaries", cfg), &cand); err != nil {
		return "", fmt.Errorf("read boundary candidates: %w", err)
	}
	list := assembleShotList(cand, summary.SegmentTimeStamps, probe.fps(), seg, shots)
	uri, err := writeDerived(cfg, derivedObject("shots", cfg), list)
	if err != nil {
		return "", err
	}
	n := 0
	for _, s := range list.Segments {
		n += len(s.Shots)
	}
	log.Printf("Shot list: %d shots in %d segments (%s scores, cut threshold %g, motion guard %v)", n, len(list.Segments), list.Settings.Frames, shots.CutThreshold, shots.MotionGuard)
	b, _ := json.Marshal(map[string]any{"uri": uri, "segments": len(list.Segments), "shots": n, "frames": list.Settings.Frames})
	return string(b), nil
}
