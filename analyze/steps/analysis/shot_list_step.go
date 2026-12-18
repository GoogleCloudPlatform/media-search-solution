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
// scores and the final segment boundaries. Written to _derived/shots/<object>.json;
// nothing reads it yet (shot descriptions and storage come in later changes).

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
	CutThreshold     float64 `json:"cut_threshold"`
	StrongThreshold  float64 `json:"strong_threshold"` // always a cut (segmentation.scene_threshold)
	MinShotMs        int     `json:"min_shot_ms"`
	MotionGuard      bool    `json:"motion_guard"`
	MotionNeighbours int     `json:"motion_neighbours"`
	MotionWindowMs   int     `json:"motion_window_ms"`
	MotionScore      float64 `json:"motion_score"`
	// Scored is false when the boundary data predates stored scores, so only
	// the cuts above segmentation.scene_threshold were available.
	Scored bool `json:"scored"`
}

func get_shot_list(genaiRunConfig *common.GenaiRunConfig) {
	cfg := &genaiRunConfig.BasicRunConfig
	seg := segmentationDefaults(genaiRunConfig.CloudConfig.Segmentation)
	shots := shotsDefaults(genaiRunConfig.CloudConfig.Shots, seg)
	step := common.NewBasicStepConfig(cfg, common.SHOT_LIST_STEP, func() (string, error) {
		out, err := buildAndWriteShotList(cfg, seg, shots)
		if err != nil {
			// Nothing depends on the shot list yet, so a failure must not stop the analysis.
			log.Printf("Warning: shot list for %s: %v", cfg.InputFile, err)
			b, _ := json.Marshal(map[string]string{"error": err.Error()})
			return string(b), nil
		}
		return out, nil
	})
	step.RunStep()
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
	var cand CandidateData
	if err := readDerived(cfg, derivedObject("boundaries", cfg), &cand); err != nil {
		return "", fmt.Errorf("read boundary candidates: %w", err)
	}
	strong, _ := strconv.ParseFloat(seg.SceneThreshold, 64)
	frames, scored := cand.Cuts, true
	if len(frames) == 0 && len(cand.CutsMs) > 0 {
		// Boundary data from before scores were stored: only the snapping cuts are known.
		scored = false
		for _, ms := range cand.CutsMs {
			frames = append(frames, CutScore{Ms: ms, Score: 1})
		}
	}
	cuts := shotCuts(frames, shots, strong, probe.fps())
	list := ShotList{
		Settings: ShotSettings{
			CutThreshold: shots.CutThreshold, StrongThreshold: strong, MinShotMs: shots.MinShotMs,
			MotionGuard: shots.MotionGuard, MotionNeighbours: shots.MotionNeighbours,
			MotionWindowMs: shots.MotionWindowMs, MotionScore: shots.MotionScore, Scored: scored,
		},
		Segments: buildShotList(summary.SegmentTimeStamps, cuts, int64(shots.MinShotMs)),
	}
	uri, err := writeDerived(cfg, derivedObject("shots", cfg), list)
	if err != nil {
		return "", err
	}
	n := 0
	for _, s := range list.Segments {
		n += len(s.Shots)
	}
	log.Printf("Shot list: %d shots in %d segments (cut threshold %g, motion guard %v)", n, len(list.Segments), shots.CutThreshold, shots.MotionGuard)
	b, _ := json.Marshal(map[string]any{"uri": uri, "segments": len(list.Segments), "shots": n, "scored": scored})
	return string(b), nil
}
