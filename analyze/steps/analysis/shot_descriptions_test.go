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

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/genai"
)

func TestShotDescribeEnabled(t *testing.T) {
	cases := []struct {
		enabled  bool
		describe bool
		mode     string
		want     bool
	}{
		{true, true, SegmentationModeWindowed, true},
		{true, false, SegmentationModeWindowed, false},
		{false, true, SegmentationModeWindowed, false},
		{true, true, "chunked", false},
		{true, true, "", false},
	}
	for _, tc := range cases {
		c := &cloud.Config{
			Shots:        cloud.Shots{Enabled: tc.enabled, Describe: tc.describe},
			Segmentation: cloud.Segmentation{Mode: tc.mode},
		}
		if got := shotDescribeEnabled(c); got != tc.want {
			t.Errorf("shotDescribeEnabled(enabled=%v, describe=%v, mode=%q) = %v, want %v",
				tc.enabled, tc.describe, tc.mode, got, tc.want)
		}
	}

	clipCases := []struct {
		name string
		cfg  cloud.Config
		want bool
	}{
		{"frames + off", cloud.Config{Segmentation: cloud.Segmentation{Mode: SegmentationModeWindowed}, Shots: cloud.Shots{Enabled: true, Describe: true}}, false},
		{"frames + flagged", cloud.Config{Segmentation: cloud.Segmentation{Mode: SegmentationModeWindowed}, Shots: cloud.Shots{Enabled: true, Describe: true, DescribeEscalation: "flagged"}}, true},
		{"video + flagged", cloud.Config{Segmentation: cloud.Segmentation{Mode: SegmentationModeWindowed}, Shots: cloud.Shots{Enabled: true, Describe: true, DescribeMode: "video", DescribeEscalation: "flagged"}}, false},
		{"video_per_shot", cloud.Config{Segmentation: cloud.Segmentation{Mode: SegmentationModeWindowed}, Shots: cloud.Shots{Enabled: true, Describe: true, DescribeMode: "video_per_shot"}}, true},
		{"describe disabled", cloud.Config{Segmentation: cloud.Segmentation{Mode: SegmentationModeWindowed}, Shots: cloud.Shots{Enabled: true, Describe: false, DescribeMode: "video_per_shot"}}, false},
	}
	for _, tc := range clipCases {
		if got := singleShotClipsEnabled(&tc.cfg); got != tc.want {
			t.Errorf("singleShotClipsEnabled(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestShotDescriptionsPaths(t *testing.T) {
	cfg := &common.BasicRunConfig{InputFile: "clip_01.mp4"}
	prefix := shotDescriptionsPrefix(cfg)
	if !strings.HasPrefix(prefix, common.DerivedPrefix) || !strings.HasSuffix(prefix, "/") {
		t.Fatalf("shotDescriptionsPrefix = %q, want prefix %q and trailing slash", prefix, common.DerivedPrefix)
	}
	got := shotDescriptionsObject(cfg, 3)
	want := "_derived/shot_descriptions/clip_01.mp4/3.json"
	if got != want {
		t.Errorf("shotDescriptionsObject = %q, want %q", got, want)
	}
}

func TestFormatShotListPromptBlock(t *testing.T) {
	if got := formatShotListPromptBlock(nil, 0); got != "" {
		t.Errorf("empty shots = %q, want empty", got)
	}
	shots := []Shot{
		{Index: 1, StartMs: 10000, EndMs: 12450},
		{Index: 2, StartMs: 12450, EndMs: 15080},
	}
	// Clipped request whose keyframe sits 500 ms before the segment start.
	block := formatShotListPromptBlock(shots, 9500)
	for _, want := range []string{
		"shot 1: 0.50-2.95 s",
		"shot 2: 2.95-5.58 s",
		"EXACTLY 2 entries",
		"1 through 2",
		"inferred_names",
		"supplied context",
		"outside background knowledge",
		"Strict names rule",
		"off-screen",
		"missed_transitions",
		"MovieLabs Creative Vocabulary",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("prompt block missing %q:\n%s", want, block)
		}
	}
	// Keyframe rounding slack: originMs 1 ms after shot start clamps to 0.00 s.
	clamped := formatShotListPromptBlock([]Shot{{Index: 1, StartMs: 10000, EndMs: 10000}}, 10001)
	if !strings.Contains(clamped, "shot 1: 0.00-0.00 s") {
		t.Errorf("expected clamped 0.00-0.00 s, got:\n%s", clamped)
	}
}

func TestParseAndValidateSegmentWithShots(t *testing.T) {
	t.Run("sorts by index, accepts null grammar, computes media_ms, rejects invalid grammar", func(t *testing.T) {
		raw := `{
			"sequence": 2,
			"start": "00:00:10",
			"end": "00:00:20",
			"script": "Two shots in a hallway.",
			"shots": [
				{
					"index": 2,
					"description": "A person opens a wooden door.",
					"shot_size": "Insert",
					"camera_angle": null,
					"camera_movement": "Whip Pan",
					"on_screen_text": "",
					"people": ["a person in a jacket"],
					"inferred_names": [],
					"same_shot_as_previous": false,
					"missed_transitions": [{"offset_s": 6.125, "type": "DISSOLVE", "note": "brief blend"}]
				},
				{
					"index": 1,
					"description": "An empty hallway under warm lights.",
					"shot_size": "Wide Shot",
					"camera_angle": "POV",
					"camera_movement": "Shaky",
					"on_screen_text": "EXIT",
					"people": [],
					"inferred_names": ["Studio A"],
					"same_shot_as_previous": false,
					"missed_transitions": []
				}
			]
		}`
		desc, rejected, err := parseAndValidateSegmentWithShots(raw, 2, 2, 10000)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rejected != 3 {
			t.Errorf("rejected = %d, want 3 (Insert, POV, Shaky)", rejected)
		}
		if desc.Sequence != 2 || desc.VocabVersion != model.ShotGrammarVocabVersion || desc.TimeOriginMs != 10000 {
			t.Errorf("header mismatch: %+v", desc)
		}
		if len(desc.Shots) != 2 || desc.Shots[0].Index != 1 || desc.Shots[1].Index != 2 {
			t.Fatalf("shots not sorted: %+v", desc.Shots)
		}
		s1, s2 := desc.Shots[0], desc.Shots[1]
		if s1.ShotSize != "Wide Shot" || s1.CameraAngle != "" || s1.CameraMovement != "" {
			t.Errorf("shot 1 grammar = (%q, %q, %q), want (Wide Shot, , )", s1.ShotSize, s1.CameraAngle, s1.CameraMovement)
		}
		if s2.ShotSize != "" || s2.CameraAngle != "" || s2.CameraMovement != "Whip Pan" {
			t.Errorf("shot 2 grammar = (%q, %q, %q), want (, , Whip Pan)", s2.ShotSize, s2.CameraAngle, s2.CameraMovement)
		}
		if len(s2.MissedTransitions) != 1 || s2.MissedTransitions[0].MediaMs != 16125 || s2.MissedTransitions[0].OffsetS != 6.125 {
			t.Errorf("missed_transitions = %+v, want media_ms=16125 offset_s=6.125", s2.MissedTransitions)
		}

		// Round-trip derived JSON preserving media_ms and same_shot_as_previous.
		b, err := json.Marshal(desc)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		if !strings.Contains(string(b), `"same_shot_as_previous":false`) {
			t.Errorf("marshaled JSON missing same_shot_as_previous: %s", b)
		}
		var back SegmentShotDescriptions
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		b2, err := json.Marshal(&back)
		if err != nil {
			t.Fatalf("re-marshal: %v", err)
		}
		if string(b2) != string(b) {
			t.Errorf("round-trip JSON mismatch:\ngot:  %s\nwant: %s", b2, b)
		}
	})

	badCases := []struct {
		name     string
		expected int
		raw      string
	}{
		{"invalid json", 1, `{"sequence": 1`},
		{"zero expected", 0, `{"sequence":1,"start":"00:00:00","end":"00:00:01","script":"s","shots":[]}`},
		{"too few", 2, `{"sequence":1,"start":"00:00:00","end":"00:00:01","script":"s","shots":[{"index":1}]}`},
		{"too many", 1, `{"sequence":1,"start":"00:00:00","end":"00:00:01","script":"s","shots":[{"index":1},{"index":2}]}`},
		{"duplicate index", 2, `{"sequence":1,"start":"00:00:00","end":"00:00:01","script":"s","shots":[{"index":1},{"index":1}]}`},
		{"zero index", 2, `{"sequence":1,"start":"00:00:00","end":"00:00:01","script":"s","shots":[{"index":0},{"index":1}]}`},
		{"index gap", 2, `{"sequence":1,"start":"00:00:00","end":"00:00:01","script":"s","shots":[{"index":1},{"index":3}]}`},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := parseAndValidateSegmentWithShots(tc.raw, 1, tc.expected, 0); err == nil {
				t.Errorf("expected error for %s", tc.name)
			}
		})
	}
}

func TestStripShotsToSegmentJSON(t *testing.T) {
	raw := `{"sequence":3,"start":"00:01:00","end":"00:01:15","script":"Hello world.","shots":[{"index":1,"description":"Big payload"}],"extra":"ignored"}`
	got, err := stripShotsToSegmentJSON(raw)
	if err != nil {
		t.Fatalf("stripShotsToSegmentJSON: %v", err)
	}
	if strings.Contains(got, "shots") || strings.Contains(got, "Big payload") || strings.Contains(got, "extra") {
		t.Errorf("compact JSON retained stripped fields: %s", got)
	}
	var seg map[string]any
	if err := json.Unmarshal([]byte(got), &seg); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	want := map[string]any{"sequence": float64(3), "start": "00:01:00", "end": "00:01:15", "script": "Hello world."}
	if !reflect.DeepEqual(seg, want) {
		t.Errorf("got %v, want %v", seg, want)
	}
}

func TestGenerateSegmentWithShots(t *testing.T) {
	segShots := &SegmentShots{
		Sequence: 1,
		Shots:    []Shot{{Index: 1, StartMs: 0, EndMs: 2000}, {Index: 2, StartMs: 2000, EndMs: 4000}},
	}
	validResp := `{"sequence":1,"start":"00:00:00","end":"00:00:04","script":"Good script.","shots":[{"index":1,"description":"A","shot_size":"Wide Shot","camera_angle":"Eye Level","camera_movement":"Static Shot","on_screen_text":"","people":[],"inferred_names":[],"same_shot_as_previous":false,"missed_transitions":[]},{"index":2,"description":"B","shot_size":"BadSize","camera_angle":"Low Angle","camera_movement":"Pan","on_screen_text":"","people":[],"inferred_names":[],"same_shot_as_previous":true,"missed_transitions":[]}]}`
	mismatchResp1 := `{"sequence":1,"start":"00:00:00","end":"00:00:04","script":"First script.","shots":[{"index":1,"description":"Only one"}]}`
	mismatchResp2 := `{"sequence":1,"start":"00:00:00","end":"00:00:04","script":"Second script.","shots":[{"index":1,"description":"Still one"}]}`

	t.Run("succeeds first try", func(t *testing.T) {
		var stats shotDescStats
		calls := 0
		compact, desc, err := generateSegmentWithShots(1, "BASE", segShots, 0, &stats, func(p string) (string, error) {
			calls++
			if p != "BASE" {
				t.Errorf("prompt = %q, want BASE", p)
			}
			return validResp, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 1 || desc == nil || len(desc.Shots) != 2 {
			t.Fatalf("calls=%d desc=%+v", calls, desc)
		}
		if strings.Contains(compact, "shots") || !strings.Contains(compact, "Good script.") {
			t.Errorf("unexpected compact JSON: %s", compact)
		}
		if stats.retried.Load() != 0 || stats.mismatch.Load() != 0 || stats.rejectedGrammar.Load() != 1 {
			t.Errorf("stats = %+v", &stats)
		}
	})

	t.Run("retries once on mismatch and succeeds", func(t *testing.T) {
		var stats shotDescStats
		var prompts []string
		compact, desc, err := generateSegmentWithShots(1, "BASE", segShots, 500, &stats, func(p string) (string, error) {
			prompts = append(prompts, p)
			if len(prompts) == 1 {
				return mismatchResp1, nil
			}
			return validResp, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(prompts) != 2 {
			t.Fatalf("calls = %d, want 2", len(prompts))
		}
		if !strings.Contains(prompts[1], "exactly 2") || !strings.Contains(prompts[1], "1..2") {
			t.Errorf("retry prompt missing count/indices note:\n%s", prompts[1])
		}
		if desc == nil || desc.TimeOriginMs != 500 {
			t.Fatalf("desc = %+v, want non-nil with origin 500", desc)
		}
		if !strings.Contains(compact, "Good script.") || strings.Contains(compact, "shots") {
			t.Errorf("compact = %s", compact)
		}
		if stats.retried.Load() != 1 || stats.mismatch.Load() != 0 || stats.rejectedGrammar.Load() != 1 {
			t.Errorf("stats = %s", &stats)
		}
	})

	t.Run("double mismatch strips shots without failing segment", func(t *testing.T) {
		var stats shotDescStats
		calls := 0
		compact, desc, err := generateSegmentWithShots(1, "BASE", segShots, 0, &stats, func(string) (string, error) {
			calls++
			if calls == 1 {
				return mismatchResp1, nil
			}
			return mismatchResp2, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 2 || desc != nil {
			t.Fatalf("calls=%d desc=%+v, want 2 and nil", calls, desc)
		}
		if strings.Contains(compact, "shots") || !strings.Contains(compact, "Second script.") {
			t.Errorf("compact = %s", compact)
		}
		if stats.retried.Load() != 1 || stats.mismatch.Load() != 1 {
			t.Errorf("stats = %s", &stats)
		}
	})

	t.Run("retry error keeps first compact segment without failing", func(t *testing.T) {
		var stats shotDescStats
		calls := 0
		compact, desc, err := generateSegmentWithShots(1, "BASE", segShots, 0, &stats, func(string) (string, error) {
			calls++
			if calls == 1 {
				return mismatchResp1, nil
			}
			return "", errors.New("backend timeout")
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 2 || desc != nil || !strings.Contains(compact, "First script.") {
			t.Fatalf("calls=%d desc=%v compact=%s", calls, desc, compact)
		}
		if stats.retried.Load() != 1 || stats.mismatch.Load() != 1 {
			t.Errorf("stats = %s", &stats)
		}
	})

	t.Run("retry invalid JSON keeps first compact segment without failing", func(t *testing.T) {
		var stats shotDescStats
		calls := 0
		compact, desc, err := generateSegmentWithShots(1, "BASE", segShots, 0, &stats, func(string) (string, error) {
			calls++
			if calls == 1 {
				return mismatchResp1, nil
			}
			return "{truncated", nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 2 || desc != nil || !strings.Contains(compact, "First script.") {
			t.Fatalf("calls=%d desc=%v compact=%s", calls, desc, compact)
		}
		if stats.retried.Load() != 1 || stats.mismatch.Load() != 1 {
			t.Errorf("stats = %s", &stats)
		}
	})

	t.Run("initial generate error propagates without retry", func(t *testing.T) {
		wantErr := errors.New("boom")
		calls := 0
		_, _, err := generateSegmentWithShots(1, "BASE", segShots, 0, nil, func(string) (string, error) {
			calls++
			return "", wantErr
		})
		if !errors.Is(err, wantErr) || calls != 1 {
			t.Errorf("err=%v calls=%d, want boom and 1", err, calls)
		}
	})

	t.Run("transient invalid JSON retries once and succeeds", func(t *testing.T) {
		var stats shotDescStats
		var prompts []string
		compact, desc, err := generateSegmentWithShots(1, "BASE", segShots, 250, &stats, func(p string) (string, error) {
			prompts = append(prompts, p)
			if len(prompts) == 1 {
				return `{"sequence":1,"shots":[{"same_shot_as_previous":thue}]}`, nil
			}
			return validResp, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(prompts) != 2 || prompts[0] != "BASE" || prompts[1] != "BASE" {
			t.Fatalf("prompts = %q, want 2 calls with BASE", prompts)
		}
		if desc == nil || len(desc.Shots) != 2 || desc.TimeOriginMs != 250 {
			t.Fatalf("desc = %+v, want 2 shots with origin 250", desc)
		}
		if !strings.Contains(compact, "Good script.") || strings.Contains(compact, "shots") {
			t.Errorf("compact = %s", compact)
		}
		if stats.retried.Load() != 1 || stats.mismatch.Load() != 0 || stats.rejectedGrammar.Load() != 1 {
			t.Errorf("stats = %s", &stats)
		}
	})

	t.Run("persistent invalid JSON fails after two attempts", func(t *testing.T) {
		var stats shotDescStats
		calls := 0
		_, _, err := generateSegmentWithShots(1, "BASE", segShots, 0, &stats, func(string) (string, error) {
			calls++
			return "not-json", nil
		})
		if err == nil || !strings.Contains(err.Error(), "parse segment 1 response") || calls != 2 {
			t.Errorf("err=%v calls=%d, want parse error and 2", err, calls)
		}
		if stats.retried.Load() != 1 || stats.mismatch.Load() != 0 {
			t.Errorf("stats = %s", &stats)
		}
	})

	t.Run("invalid JSON then mismatch keeps compact segment without third call", func(t *testing.T) {
		var stats shotDescStats
		calls := 0
		compact, desc, err := generateSegmentWithShots(1, "BASE", segShots, 0, &stats, func(string) (string, error) {
			calls++
			if calls == 1 {
				return "not-json", nil
			}
			return mismatchResp1, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 2 || desc != nil || !strings.Contains(compact, "First script.") {
			t.Fatalf("calls=%d desc=%v compact=%s", calls, desc, compact)
		}
		if stats.retried.Load() != 1 || stats.mismatch.Load() != 1 {
			t.Errorf("stats = %s", &stats)
		}
	})
}

func TestSaveSegmentShotDescriptions(t *testing.T) {
	var stats shotDescStats
	called := false
	saveSegmentShotDescriptions(1, nil, &stats, func(*SegmentShotDescriptions) error {
		called = true
		return nil
	})
	if called || stats.described.Load() != 0 || stats.writeErr.Load() != 0 {
		t.Fatalf("nil desc triggered write or stats change: called=%v stats=%s", called, &stats)
	}

	desc := &SegmentShotDescriptions{Sequence: 1}
	saveSegmentShotDescriptions(1, desc, &stats, func(*SegmentShotDescriptions) error { return nil })
	if stats.described.Load() != 1 || stats.writeErr.Load() != 0 {
		t.Errorf("after ok write: %s", &stats)
	}

	saveSegmentShotDescriptions(2, desc, &stats, func(*SegmentShotDescriptions) error { return errors.New("gcs err") })
	if stats.described.Load() != 1 || stats.writeErr.Load() != 1 {
		t.Errorf("after failed write: %s", &stats)
	}
}

func TestMergeAndApplySegmentShots(t *testing.T) {
	structShots := []Shot{
		{
			Index:               1,
			StartMs:             1000,
			EndMs:               3500,
			TransitionIn:        TransitionSegment,
			TransitionOut:       TransitionCut,
			TransitionInReason:  ReasonNoTransition,
			TransitionOutReason: "",
		},
		{
			Index:         2,
			StartMs:       3500,
			EndMs:         6000,
			TransitionIn:  TransitionCut,
			TransitionOut: TransitionFade,
		},
	}
	desc := &SegmentShotDescriptions{
		Sequence:     1,
		VocabVersion: model.ShotGrammarVocabVersion,
		Shots: []ShotDescription{
			{
				Index:          2,
				Description:    "Close view of a notebook.",
				ShotSize:       "Close-Up Shot",
				CameraAngle:    "High Angle",
				CameraMovement: "Static Shot",
				OnScreenText:   "Notes",
				People:         []string{},
				InferredNames:  []string{"Author"},
			},
			{
				Index:          1,
				Description:    "A desk beside a window.",
				ShotSize:       "Medium Shot",
				CameraAngle:    "Eye Level",
				CameraMovement: "Push In",
				People:         []string{"a writer"},
			},
		},
	}

	merged := mergeSegmentShots(structShots, desc)
	if len(merged) != 2 {
		t.Fatalf("len(merged) = %d, want 2", len(merged))
	}
	if merged[0].Index != 1 || merged[0].StartMs != 1000 || merged[0].EndMs != 3500 ||
		merged[0].TransitionIn != TransitionSegment || merged[0].TransitionInReason != ReasonNoTransition ||
		merged[0].Description != "A desk beside a window." || merged[0].ShotSize != "Medium Shot" {
		t.Errorf("merged[0] = %+v", merged[0])
	}
	if merged[1].Index != 2 || merged[1].TransitionOut != TransitionFade ||
		merged[1].OnScreenText != "Notes" || !reflect.DeepEqual(merged[1].InferredNames, []string{"Author"}) {
		t.Errorf("merged[1] = %+v", merged[1])
	}
	// Mutating desc slices must not mutate merged shots.
	desc.Shots[1].People[0] = "changed"
	if merged[0].People[0] != "a writer" {
		t.Errorf("merged shot aliased desc.People: %v", merged[0].People)
	}

	// Partial descriptions merge by Index, preserving timing/transitions on undescribed shots.
	partial := mergeSegmentShots(structShots, &SegmentShotDescriptions{Shots: desc.Shots[:1]})
	if len(partial) != 2 {
		t.Fatalf("len(partial) = %d, want 2", len(partial))
	}
	if partial[0].Index != 1 || partial[0].StartMs != 1000 || partial[0].Description != "" {
		t.Errorf("partial[0] = %+v, want shot 1 timing with empty description", partial[0])
	}
	if partial[1].Index != 2 || partial[1].Description != "Close view of a notebook." {
		t.Errorf("partial[1] = %+v, want merged shot 2 description", partial[1])
	}

	// Mismatched or invalid inputs yield nil.
	if mergeSegmentShots(nil, desc) != nil {
		t.Error("expected nil for empty structShots")
	}
	if mergeSegmentShots(structShots, nil) != nil {
		t.Error("expected nil for nil desc")
	}
	if mergeSegmentShots(structShots, &SegmentShotDescriptions{}) != nil {
		t.Error("expected nil for empty desc.Shots")
	}
	if mergeSegmentShots([]Shot{{Index: 1}, {Index: 1}}, desc) != nil {
		t.Error("expected nil for duplicate struct index")
	}
	if mergeSegmentShots(structShots, &SegmentShotDescriptions{Shots: []ShotDescription{{Index: 1}, {Index: 1}}}) != nil {
		t.Error("expected nil for duplicate desc index")
	}
	if mergeSegmentShots(structShots, &SegmentShotDescriptions{Shots: []ShotDescription{{Index: 1}, {Index: 3}}}) != nil {
		t.Error("expected nil for out-of-range desc index")
	}

	// applySegmentShots + createPersistObj round-trip.
	segs := []*model.Segment{
		{SequenceNumber: 1, Start: "00:00:01", End: "00:00:06", Script: "Seg 1"},
		{SequenceNumber: 2, Start: "00:00:06", End: "00:00:10", Script: "Seg 2"},
	}
	shotsBySeq := map[int]*SegmentShots{
		1: {Sequence: 1, Shots: structShots},
		2: {Sequence: 2, Shots: []Shot{{Index: 1, StartMs: 6000, EndMs: 10000}}},
	}
	vocab := applySegmentShots(segs, shotsBySeq, func(seq int) (*SegmentShotDescriptions, error) {
		if seq == 1 {
			return &SegmentShotDescriptions{Sequence: 1, VocabVersion: "", Shots: desc.Shots}, nil
		}
		return nil, errors.New("not found")
	})
	if vocab != model.ShotGrammarVocabVersion {
		t.Errorf("vocab = %q, want fallback %q", vocab, model.ShotGrammarVocabVersion)
	}
	if len(segs[0].Shots) != 2 || segs[1].Shots != nil {
		t.Errorf("unexpected attached shots: seg0=%d seg1=%v", len(segs[0].Shots), segs[1].Shots)
	}

	media := createPersistObj(&InputObjects{
		ContentLength:    10,
		ContentSummary:   &model.MediaSummary{Title: "T", Category: "movie", Summary: "S"},
		Segments:         segs,
		ObjectName:       "bucket/video.mp4",
		ShotGrammarVocab: vocab,
	})
	if media.ShotGrammarVocab != model.ShotGrammarVocabVersion || len(media.Segments[0].Shots) != 2 {
		t.Errorf("createPersistObj did not carry shots/vocab: vocab=%q shots=%d", media.ShotGrammarVocab, len(media.Segments[0].Shots))
	}

	// Preserves explicit non-empty vocab version.
	segsExplicit := []*model.Segment{{SequenceNumber: 1, Script: "Seg 1"}}
	gotVocab := applySegmentShots(segsExplicit, shotsBySeq, func(int) (*SegmentShotDescriptions, error) {
		return &SegmentShotDescriptions{Sequence: 1, VocabVersion: "custom-vocab-1.1", Shots: desc.Shots}, nil
	})
	if gotVocab != "custom-vocab-1.1" {
		t.Errorf("gotVocab = %q, want custom-vocab-1.1", gotVocab)
	}

	// Empty when no segment receives shots.
	segsNone := []*model.Segment{{SequenceNumber: 1, Script: "Seg 1"}}
	if got := applySegmentShots(segsNone, shotsBySeq, func(int) (*SegmentShotDescriptions, error) {
		return nil, errors.New("missing")
	}); got != "" {
		t.Errorf("vocab when no shots attached = %q, want empty", got)
	}
	if got := applySegmentShots(segsNone, nil, func(int) (*SegmentShotDescriptions, error) {
		t.Fatal("loadDesc should not be called when shotsBySeq is nil")
		return nil, nil
	}); got != "" {
		t.Errorf("vocab when shotsBySeq nil = %q, want empty", got)
	}
}

func TestNormalizeDescribeMode(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "frames", false},
		{"frames", "frames", false},
		{"video", "video", false},
		{"video_per_shot", "video_per_shot", false},
		{"hybrid", "", true},
	} {
		got, err := normalizeDescribeMode(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("normalizeDescribeMode(%q) = (%q, %v), want (%q, err=%v)", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
	if describeChunkSize(0) != 10 || describeChunkSize(-3) != 10 || describeChunkSize(7) != 7 {
		t.Errorf("describeChunkSize defaults mismatch")
	}
}

func TestShotSpokenExcerpt(t *testing.T) {
	// Long utterance spanning three 2-second shots attaches only to the middle shot (midpoint 3000 ms).
	utts := []Utterance{
		{StartMs: 0, EndMs: 6000, Text: "Long narration across rapid cuts."},
		{StartMs: 2200, EndMs: 2600, Text: "   "}, // whitespace skipped
	}
	if got := shotSpokenExcerpt(utts, 0, 2000); got != "" {
		t.Errorf("shot 1 got %q, want empty", got)
	}
	if got := shotSpokenExcerpt(utts, 2000, 4000); got != "Long narration across rapid cuts." {
		t.Errorf("shot 2 got %q, want full utterance", got)
	}
	if got := shotSpokenExcerpt(utts, 4000, 6000); got != "" {
		t.Errorf("shot 3 got %q, want empty", got)
	}
	// Multi-byte UTF-8 rune truncation stays valid UTF-8 and ends with "...".
	longText := strings.Repeat("é", maxShotSpokenRunes+10)
	got := shotSpokenExcerpt([]Utterance{{StartMs: 100, EndMs: 500, Text: longText}}, 0, 1000)
	if !strings.HasSuffix(got, "...") || len([]rune(got)) != maxShotSpokenRunes+3 {
		t.Errorf("truncated len(runes) = %d, suffix ok = %v", len([]rune(got)), strings.HasSuffix(got, "..."))
	}
}

func TestResolveDescribeMediaResolutionAndThinkingLevel(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    genai.MediaResolution
		wantErr bool
	}{
		{"", genai.MediaResolutionLow, false},
		{"low", genai.MediaResolutionLow, false},
		{"medium", genai.MediaResolutionMedium, false},
		{"high", genai.MediaResolutionHigh, false},
		{"ultra", "", true},
	} {
		got, err := resolveDescribeMediaResolution(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("resolveDescribeMediaResolution(%q) = (%q, %v), want (%q, err=%v)", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
	for _, tc := range []struct {
		in      string
		want    genai.ThinkingLevel
		wantErr bool
	}{
		{"", genai.ThinkingLevelLow, false},
		{"low", genai.ThinkingLevelLow, false},
		{"medium", genai.ThinkingLevelMedium, false},
		{"high", genai.ThinkingLevelHigh, false},
		{"default", "", false},
		{"minimal", "", true},
		{"off", "", true},
	} {
		got, err := resolveDescribeThinkingLevel(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("resolveDescribeThinkingLevel(%q) = (%q, %v), want (%q, err=%v)", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestBuildShotChunkParts(t *testing.T) {
	blackJPEG := encodeSolidJPEG(t, 32, 32, color.RGBA{R: 0, G: 0, B: 0, A: 255})
	brightJPEG := encodeSolidJPEG(t, 32, 32, color.RGBA{R: 220, G: 220, B: 220, A: 255})
	chunk := []Shot{
		{Index: 1, StartMs: 0, EndMs: 200},     // <350ms -> [MID], black
		{Index: 2, StartMs: 200, EndMs: 1200},  // 1000ms -> [IN],[MID],[OUT], bright
		{Index: 3, StartMs: 1200, EndMs: 1500}, // <350ms -> extraction fails
	}
	utts := []Utterance{
		{StartMs: 400, EndMs: 800, Text: "Watch out!"}, // mid 600 -> shot 2
		{StartMs: 2000, EndMs: 2500, Text: "Outside."}, // mid 2250 -> none
	}
	extract := func(_ context.Context, _ string, tsMs int64) ([]byte, error) {
		switch {
		case tsMs < 200:
			return blackJPEG, nil
		case tsMs < 1200:
			return brightJPEG, nil
		default:
			return nil, errors.New("eof")
		}
	}
	parts, nearBlack, expected, err := buildShotChunkParts(context.Background(), chunk, shotDescribeOptions{
		seq:           3,
		startLabel:    "00:00:00",
		endLabel:      "00:00:02",
		segmentScript: "A brief confrontation.",
		utts:          utts,
		mediaPath:     "/mnt/b/sample.mp4",
		framesMode:    "adaptive",
		maxFrames:     6,
		extractFrame:  extract,
	})
	if err != nil {
		t.Fatalf("buildShotChunkParts: %v", err)
	}
	if !slices.Equal(expected, []int{1, 2, 3}) {
		t.Fatalf("expected = %v, want [1 2 3]", expected)
	}
	if !nearBlack[1] || nearBlack[2] || nearBlack[3] {
		t.Errorf("nearBlack = %v, want only shot 1", nearBlack)
	}
	// Expected parts:
	// 0: preamble
	// 1: Shot 1 header [NEAR-BLACK]
	// 2: [MID], 3: blackJPEG
	// 4: Shot 2 header | spoken: "Watch out!"
	// 5: [IN], 6: brightJPEG, 7: [MID], 8: brightJPEG, 9: [OUT], 10: brightJPEG
	// 11: Shot 3 header (no frame extracted...)
	if len(parts) != 12 {
		t.Fatalf("len(parts) = %d, want 12", len(parts))
	}
	if !strings.Contains(parts[0].Text, "segment 3") ||
		!strings.Contains(parts[0].Text, "A brief confrontation.") ||
		!strings.Contains(parts[0].Text, "inferred_names") ||
		!strings.Contains(parts[0].Text, "supplied context") ||
		!strings.Contains(parts[0].Text, "outside background knowledge") ||
		!strings.Contains(parts[0].Text, "needs_closer_look") ||
		!strings.Contains(parts[0].Text, "person, character, creature, or franchise") ||
		!strings.Contains(parts[0].Text, "a giant reptilian monster") {
		t.Errorf("preamble missing expected text:\n%s", parts[0].Text)
	}
	if !strings.Contains(parts[1].Text, "Shot 1 (0.00-0.20 s, 0.20 s)") || !strings.Contains(parts[1].Text, "[NEAR-BLACK]") {
		t.Errorf("shot 1 header = %q", parts[1].Text)
	}
	if strings.Contains(parts[1].Text, "Watch out!") {
		t.Errorf("shot 2 utterance leaked into shot 1 header: %q", parts[1].Text)
	}
	if parts[2].Text != "[MID]" || parts[3].InlineData == nil || !bytes.Equal(parts[3].InlineData.Data, blackJPEG) {
		t.Errorf("shot 1 frame part mismatch")
	}
	if !strings.Contains(parts[4].Text, "Shot 2 (0.20-1.20 s, 1.00 s)") || !strings.Contains(parts[4].Text, `spoken: "Watch out!"`) {
		t.Errorf("shot 2 header = %q", parts[4].Text)
	}
	if parts[5].Text != "[IN]" || parts[7].Text != "[MID]" || parts[9].Text != "[OUT]" {
		t.Errorf("shot 2 labels = (%q, %q, %q)", parts[5].Text, parts[7].Text, parts[9].Text)
	}
	if !strings.Contains(parts[11].Text, "Shot 3 (1.20-1.50 s, 0.30 s)") || !strings.Contains(parts[11].Text, "no frame extracted") {
		t.Errorf("shot 3 header = %q", parts[11].Text)
	}
}

func TestParseAndValidateShotChunk(t *testing.T) {
	t.Run("non-1-based chunk sorted and grammar sanitized", func(t *testing.T) {
		raw := `{"shots":[
			{"index":12,"description":"Twelve","shot_size":"BadSize","camera_angle":"Low Angle","camera_movement":null,"on_screen_text":"","people":[],"inferred_names":[],"same_shot_as_previous":false,"needs_closer_look":true,"missed_transitions":[{"offset_s":43.25,"type":"CUT"}]},
			{"index":11,"description":"Eleven","shot_size":"Wide Shot","camera_angle":"Eye Level","camera_movement":"Static Shot","on_screen_text":"HI","people":[],"inferred_names":[],"same_shot_as_previous":false,"missed_transitions":[]}
		]}`
		got, rejected, err := parseAndValidateShotChunk(raw, []int{11, 12}, 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rejected != 1 {
			t.Errorf("rejected = %d, want 1", rejected)
		}
		if len(got) != 2 || got[0].Index != 11 || got[1].Index != 12 {
			t.Fatalf("got = %+v, want sorted 11, 12", got)
		}
		if !got[1].NeedsCloserLook || got[0].NeedsCloserLook {
			t.Errorf("needs_closer_look mismatch: %+v", got)
		}
		if got[1].ShotSize != "" || got[1].MissedTransitions[0].MediaMs != 43250 {
			t.Errorf("shot 12 = %+v", got[1])
		}
	})

	for _, tc := range []struct {
		name     string
		expected []int
		raw      string
	}{
		{"invalid json", []int{11}, `{bad`},
		{"empty expected", nil, `{"shots":[]}`},
		{"wrong count", []int{11, 12}, `{"shots":[{"index":11}]}`},
		{"gap", []int{11, 12}, `{"shots":[{"index":11},{"index":13}]}`},
		{"duplicate", []int{11, 12}, `{"shots":[{"index":11},{"index":11}]}`},
		{"1-based returned for 11..12", []int{11, 12}, `{"shots":[{"index":1},{"index":2}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := parseAndValidateShotChunk(tc.raw, tc.expected, 0); err == nil {
				t.Errorf("expected error for %s", tc.name)
			}
		})
	}
}

func makeChunkJSON(indices []int, descPrefix string, extra string) string {
	items := make([]string, len(indices))
	for i, idx := range indices {
		items[i] = fmt.Sprintf(`{"index":%d,"description":"%s %d","shot_size":"Medium Shot","camera_angle":"Eye Level","camera_movement":"Static Shot","on_screen_text":"","people":[],"inferred_names":[],"same_shot_as_previous":false,"missed_transitions":[]%s}`,
			idx, descPrefix, idx, extra)
	}
	return `{"shots":[` + strings.Join(items, ",") + `]}`
}

func TestDescribeSegmentShots(t *testing.T) {
	brightJPEG := encodeSolidJPEG(t, 16, 16, color.RGBA{R: 180, G: 180, B: 180, A: 255})
	blackJPEG := encodeSolidJPEG(t, 16, 16, color.RGBA{R: 0, G: 0, B: 0, A: 255})

	t.Run("chunks 25 shots into 10+10+5 and sets NearBlack deterministically", func(t *testing.T) {
		shots := make([]Shot, 25)
		for i := range shots {
			shots[i] = Shot{Index: i + 1, StartMs: int64(i) * 1000, EndMs: int64(i)*1000 + 200}
		}
		var stats shotDescStats
		var chunkSizes []int
		desc, err := describeSegmentShots(context.Background(), shots, shotDescribeOptions{
			seq:       2,
			originMs:  0,
			mediaPath: "/mnt/b/v.mp4",
			chunkSize: 10,
			stats:     &stats,
			extractFrame: func(_ context.Context, _ string, tsMs int64) ([]byte, error) {
				if tsMs < 200 { // shot 1 only
					return blackJPEG, nil
				}
				return brightJPEG, nil
			},
			generate: func(parts []*genai.Part) (string, error) {
				imgCount := 0
				for _, p := range parts {
					if p.InlineData != nil {
						imgCount++
					}
				}
				chunkSizes = append(chunkSizes, imgCount)
				start := (len(chunkSizes)-1)*10 + 1
				var idxs []int
				for i := range imgCount {
					idxs = append(idxs, start+i)
				}
				// Attempt to spoof near_black=true on all shots; Go must overwrite deterministically.
				return makeChunkJSON(idxs, "Shot", `,"near_black":true`), nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !slices.Equal(chunkSizes, []int{10, 10, 5}) {
			t.Fatalf("chunkSizes = %v, want [10 10 5]", chunkSizes)
		}
		if desc == nil || len(desc.Shots) != 25 || desc.TimeOriginMs != 0 {
			t.Fatalf("desc = %+v, want 25 shots with origin 0", desc)
		}
		if !desc.Shots[0].NearBlack || desc.Shots[1].NearBlack {
			t.Errorf("NearBlack not set deterministically: shot1=%v shot2=%v", desc.Shots[0].NearBlack, desc.Shots[1].NearBlack)
		}
		if stats.retried.Load() != 0 || stats.mismatch.Load() != 0 {
			t.Errorf("stats = %s", &stats)
		}
	})

	t.Run("malformed JSON retries once and succeeds", func(t *testing.T) {
		shots := []Shot{{Index: 1, StartMs: 0, EndMs: 200}}
		var stats shotDescStats
		calls := 0
		desc, err := describeSegmentShots(context.Background(), shots, shotDescribeOptions{
			seq:       1,
			mediaPath: "/mnt/b/v.mp4",
			stats:     &stats,
			extractFrame: func(context.Context, string, int64) ([]byte, error) {
				return brightJPEG, nil
			},
			generate: func([]*genai.Part) (string, error) {
				calls++
				if calls == 1 {
					return "{not json", nil
				}
				return makeChunkJSON([]int{1}, "Recovered", ""), nil
			},
		})
		if err != nil || calls != 2 || desc == nil || len(desc.Shots) != 1 || desc.Shots[0].Description != "Recovered 1" {
			t.Fatalf("err=%v calls=%d desc=%+v", err, calls, desc)
		}
		if stats.retried.Load() != 1 || stats.mismatch.Load() != 0 {
			t.Errorf("stats = %s", &stats)
		}
	})

	t.Run("index mismatch retries once with note and succeeds", func(t *testing.T) {
		shots := []Shot{{Index: 11, StartMs: 0, EndMs: 200}, {Index: 12, StartMs: 200, EndMs: 400}}
		var stats shotDescStats
		calls := 0
		desc, err := describeSegmentShots(context.Background(), shots, shotDescribeOptions{
			seq:       1,
			mediaPath: "/mnt/b/v.mp4",
			stats:     &stats,
			extractFrame: func(context.Context, string, int64) ([]byte, error) {
				return brightJPEG, nil
			},
			generate: func(parts []*genai.Part) (string, error) {
				calls++
				if calls == 1 {
					return makeChunkJSON([]int{11}, "Missing", ""), nil
				}
				last := parts[len(parts)-1].Text
				if !strings.Contains(last, "11..12") {
					t.Errorf("retry note missing exact indices 11..12: %q", last)
				}
				return makeChunkJSON([]int{11, 12}, "Fixed", ""), nil
			},
		})
		if err != nil || calls != 2 || desc == nil || len(desc.Shots) != 2 {
			t.Fatalf("err=%v calls=%d desc=%+v", err, calls, desc)
		}
		if stats.retried.Load() != 1 || stats.mismatch.Load() != 0 {
			t.Errorf("stats = %s", &stats)
		}
	})

	t.Run("partial chunk failure keeps remaining valid chunks", func(t *testing.T) {
		shots := []Shot{
			{Index: 1, StartMs: 0, EndMs: 200},
			{Index: 2, StartMs: 200, EndMs: 400},
			{Index: 3, StartMs: 400, EndMs: 600},
		}
		var stats shotDescStats
		desc, err := describeSegmentShots(context.Background(), shots, shotDescribeOptions{
			seq:       1,
			mediaPath: "/mnt/b/v.mp4",
			chunkSize: 1,
			stats:     &stats,
			extractFrame: func(context.Context, string, int64) ([]byte, error) {
				return brightJPEG, nil
			},
			generate: func(parts []*genai.Part) (string, error) {
				hdr := parts[1].Text
				switch {
				case strings.HasPrefix(hdr, "Shot 1 "):
					return makeChunkJSON([]int{1}, "OK", ""), nil
				case strings.HasPrefix(hdr, "Shot 2 "):
					return "still-bad", nil
				default:
					return makeChunkJSON([]int{3}, "OK", ""), nil
				}
			},
		})
		if err != nil || desc == nil || len(desc.Shots) != 2 || desc.Shots[0].Index != 1 || desc.Shots[1].Index != 3 {
			t.Fatalf("err=%v desc = %+v, want shots 1 and 3", err, desc)
		}
		if stats.mismatch.Load() != 1 || stats.retried.Load() != 1 {
			t.Errorf("stats = %s, want 1 mismatch and 1 retry", &stats)
		}
	})

	t.Run("cancelled context stops before extracting frames or calling model", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		extractCalls := 0
		genCalls := 0
		shots := []Shot{{Index: 1, StartMs: 0, EndMs: 500}, {Index: 2, StartMs: 500, EndMs: 1000}}
		desc, err := describeSegmentShots(ctx, shots, shotDescribeOptions{
			seq:       1,
			mediaPath: "/mnt/b/v.mp4",
			chunkSize: 1,
			extractFrame: func(context.Context, string, int64) ([]byte, error) {
				extractCalls++
				return brightJPEG, nil
			},
			generate: func([]*genai.Part) (string, error) {
				genCalls++
				return "", nil
			},
		})
		if !errors.Is(err, context.Canceled) || desc != nil || extractCalls != 0 || genCalls != 0 {
			t.Errorf("got desc=%v err=%v extractCalls=%d genCalls=%d; want nil, Canceled, 0, 0", desc, err, extractCalls, genCalls)
		}
	})

	t.Run("context cancelled mid-chunk stops remaining frame extractions and returns error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		extractCalls := 0
		genCalls := 0
		shots := []Shot{{Index: 1, StartMs: 0, EndMs: 500}, {Index: 2, StartMs: 500, EndMs: 1000}, {Index: 3, StartMs: 1000, EndMs: 1500}}
		desc, err := describeSegmentShots(ctx, shots, shotDescribeOptions{
			seq:        1,
			mediaPath:  "/mnt/b/v.mp4",
			framesMode: describeFramesMiddle,
			chunkSize:  2,
			extractFrame: func(context.Context, string, int64) ([]byte, error) {
				extractCalls++
				cancel()
				return brightJPEG, nil
			},
			generate: func([]*genai.Part) (string, error) {
				genCalls++
				return makeChunkJSON([]int{1, 2}, "OK", ""), nil
			},
		})
		if !errors.Is(err, context.Canceled) || desc != nil || extractCalls != 1 || genCalls != 0 {
			t.Errorf("got desc=%v err=%v extractCalls=%d genCalls=%d; want nil, Canceled, 1, 0", desc, err, extractCalls, genCalls)
		}
	})

	t.Run("context cancelled after first chunk succeeds returns error without partial result", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		genCalls := 0
		shots := []Shot{{Index: 1, StartMs: 0, EndMs: 200}, {Index: 2, StartMs: 200, EndMs: 400}}
		desc, err := describeSegmentShots(ctx, shots, shotDescribeOptions{
			seq:        1,
			mediaPath:  "/mnt/b/v.mp4",
			framesMode: describeFramesMiddle,
			chunkSize:  1,
			extractFrame: func(context.Context, string, int64) ([]byte, error) {
				return brightJPEG, nil
			},
			generate: func([]*genai.Part) (string, error) {
				genCalls++
				cancel()
				return makeChunkJSON([]int{1}, "OK", ""), nil
			},
		})
		if !errors.Is(err, context.Canceled) || desc != nil || genCalls != 1 {
			t.Errorf("got desc=%v err=%v genCalls=%d; want nil, Canceled, 1", desc, err, genCalls)
		}
	})
}

func TestRunSegmentShotDescriptionModes(t *testing.T) {
	segShots := &SegmentShots{
		Sequence: 1,
		Shots:    []Shot{{Index: 1, StartMs: 1000, EndMs: 1200}},
	}
	brightJPEG := encodeSolidJPEG(t, 16, 16, color.RGBA{R: 150, G: 150, B: 150, A: 255})

	t.Run("rollback video mode keeps single-call path unchanged", func(t *testing.T) {
		var sawWithShots bool
		var sawShotList bool
		chunkCalled := false
		compact, desc, err := runSegmentShotDescription(context.Background(), segmentShotModeConfig{
			seq:        1,
			originMs:   1000,
			basePrompt: "BASE",
			segShots:   segShots,
			shotsCfg:   cloud.Shots{DescribeMode: "video"},
			generateVideo: func(p string, withShotsSchema bool) (string, error) {
				sawWithShots = withShotsSchema
				sawShotList = strings.Contains(p, "shot 1:")
				return `{"sequence":1,"start":"00:00:01","end":"00:00:02","script":"Video script","shots":[{"index":1,"description":"From video","shot_size":"Wide Shot","camera_angle":"Eye Level","camera_movement":"Static Shot","on_screen_text":"","people":[],"inferred_names":[],"same_shot_as_previous":false,"missed_transitions":[]}]}`, nil
			},
			generateChunk: func([]*genai.Part) (string, error) {
				chunkCalled = true
				return "", nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !sawWithShots || !sawShotList || chunkCalled {
			t.Errorf("sawWithShots=%v sawShotList=%v chunkCalled=%v", sawWithShots, sawShotList, chunkCalled)
		}
		if strings.Contains(compact, "shots") || desc == nil || desc.Shots[0].Description != "From video" {
			t.Errorf("compact=%s desc=%+v", compact, desc)
		}
	})

	t.Run("default frames mode decouples Pass 1 and Pass 2 with TimeOriginMs=0", func(t *testing.T) {
		var pass1WithShots bool
		var pass1Prompt string
		var pass2Preamble string
		compact, desc, err := runSegmentShotDescription(context.Background(), segmentShotModeConfig{
			seq:        1,
			startLabel: "00:00:01",
			endLabel:   "00:00:02",
			originMs:   1000,
			basePrompt: "BASE",
			segShots:   segShots,
			shotsCfg:   cloud.Shots{}, // defaults to frames
			generateVideo: func(p string, withShotsSchema bool) (string, error) {
				pass1WithShots = withShotsSchema
				pass1Prompt = p
				return `{"sequence":1,"start":"00:00:01","end":"00:00:02","script":"Pass 1 script"}`, nil
			},
			resolveMediaPath: func() (string, error) { return "/mnt/b/v.mp4", nil },
			extractFrame:     func(context.Context, string, int64) ([]byte, error) { return brightJPEG, nil },
			generateChunk: func(parts []*genai.Part) (string, error) {
				pass2Preamble = parts[0].Text
				return makeChunkJSON([]int{1}, "From frame", ""), nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pass1WithShots || pass1Prompt != "BASE" {
			t.Errorf("Pass 1 should not include shots schema or shot list: withShots=%v prompt=%q", pass1WithShots, pass1Prompt)
		}
		if !strings.Contains(pass2Preamble, "Pass 1 script") {
			t.Errorf("Pass 2 preamble missing Pass 1 script:\n%s", pass2Preamble)
		}
		if !strings.Contains(compact, "Pass 1 script") || desc == nil || desc.TimeOriginMs != 0 || desc.Shots[0].Description != "From frame 1" {
			t.Errorf("compact=%s desc=%+v", compact, desc)
		}
	})

	t.Run("frames mode returns error when Pass 2 context is cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		compact, desc, err := runSegmentShotDescription(ctx, segmentShotModeConfig{
			seq:        1,
			basePrompt: "BASE",
			segShots:   segShots,
			shotsCfg:   cloud.Shots{DescribeMode: "frames"},
			generateVideo: func(string, bool) (string, error) {
				cancel()
				return `{"sequence":1,"start":"00:00:01","end":"00:00:02","script":"OK"}`, nil
			},
			resolveMediaPath: func() (string, error) { return "/mnt/b/v.mp4", nil },
			extractFrame:     func(context.Context, string, int64) ([]byte, error) { return brightJPEG, nil },
			generateChunk:    func([]*genai.Part) (string, error) { return makeChunkJSON([]int{1}, "From frame", ""), nil },
		})
		if !errors.Is(err, context.Canceled) || compact != "" || desc != nil {
			t.Errorf("got (%q, %v, %v), want (\"\", nil, Canceled)", compact, desc, err)
		}
	})

	t.Run("frames mode retries malformed Pass 1 JSON once", func(t *testing.T) {
		calls := 0
		var stats shotDescStats
		var pass2Preamble string
		compact, desc, err := runSegmentShotDescription(context.Background(), segmentShotModeConfig{
			seq:        1,
			basePrompt: "BASE",
			segShots:   segShots,
			shotsCfg:   cloud.Shots{DescribeMode: "frames"},
			stats:      &stats,
			generateVideo: func(string, bool) (string, error) {
				calls++
				if calls == 1 {
					return "{not-json", nil
				}
				return `{"sequence":1,"start":"00:00:01","end":"00:00:02","script":"Recovered script"}`, nil
			},
			resolveMediaPath: func() (string, error) { return "/mnt/b/v.mp4", nil },
			extractFrame:     func(context.Context, string, int64) ([]byte, error) { return brightJPEG, nil },
			generateChunk: func(parts []*genai.Part) (string, error) {
				pass2Preamble = parts[0].Text
				return makeChunkJSON([]int{1}, "From frame", ""), nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 2 || stats.retried.Load() != 1 || !strings.Contains(compact, "Recovered script") || !strings.Contains(pass2Preamble, "Recovered script") || desc == nil {
			t.Errorf("calls=%d retried=%d compact=%q desc=%v", calls, stats.retried.Load(), compact, desc)
		}
	})

	t.Run("frames mode returns error if Pass 1 JSON remains malformed after retry", func(t *testing.T) {
		calls := 0
		chunkCalled := false
		var stats shotDescStats
		_, _, err := runSegmentShotDescription(context.Background(), segmentShotModeConfig{
			seq:        1,
			basePrompt: "BASE",
			segShots:   segShots,
			shotsCfg:   cloud.Shots{DescribeMode: "frames"},
			stats:      &stats,
			generateVideo: func(string, bool) (string, error) {
				calls++
				return "{broken", nil
			},
			resolveMediaPath: func() (string, error) { return "/mnt/b/v.mp4", nil },
			generateChunk: func([]*genai.Part) (string, error) {
				chunkCalled = true
				return "", nil
			},
		})
		if err == nil || calls != 2 || stats.retried.Load() != 1 || chunkCalled {
			t.Errorf("err=%v calls=%d retried=%d chunkCalled=%v; want err, 2, 1, false", err, calls, stats.retried.Load(), chunkCalled)
		}
	})

	t.Run("video_per_shot mode uses per-shot clips with TimeOriginMs=0 and cleans up", func(t *testing.T) {
		const fallbackURI = "gs://low-res/_derived/clips/v.mp4/1.mp4"
		resolveCalled := false
		chunkCalled := false
		cleanedUp := false
		var pass1WithShots bool
		var gotURI string
		var gotPrompt string
		var gotVM *genai.VideoMetadata
		compact, desc, err := runSegmentShotDescription(context.Background(), segmentShotModeConfig{
			seq:                 1,
			originMs:            1000,
			videoURI:            fallbackURI,
			videoOriginMs:       500,
			videoMaxEndOffsetMs: 2000,
			basePrompt:          "BASE",
			segShots: &SegmentShots{
				Sequence: 1,
				Shots:    []Shot{{Index: 1, StartMs: 1000, EndMs: 2000}},
			},
			shotsCfg: cloud.Shots{
				DescribeMode:        "video_per_shot",
				DescribeVideoFPS:    4.0,
				DescribeConcurrency: 1,
			},
			makeShotClip: func(_ context.Context, name string, startMs, endMs int64) (shotClip, error) {
				if name != "shot_1_1" || startMs != 1080 || endMs != 1920 {
					t.Errorf("makeShotClip(%q, %d, %d), want (shot_1_1, 1080, 1920)", name, startMs, endMs)
				}
				return shotClip{
					URI:      "gs://low-res/_derived/clips/v.mp4/" + name + ".mp4",
					OriginMs: startMs,
					cleanup:  func() { cleanedUp = true },
				}, nil
			},
			generateVideo: func(_ string, withShotsSchema bool) (string, error) {
				pass1WithShots = withShotsSchema
				return `{"sequence":1,"start":"00:00:01","end":"00:00:02","script":"Per-shot script"}`, nil
			},
			resolveMediaPath: func() (string, error) {
				resolveCalled = true
				return "", errors.New("should not be called")
			},
			generateChunk: func([]*genai.Part) (string, error) {
				chunkCalled = true
				return "", nil
			},
			generateSingleShot: func(parts []*genai.Part) (string, error) {
				gotPrompt = parts[0].Text
				gotURI = parts[1].FileData.FileURI
				gotVM = parts[1].VideoMetadata
				return `{"index":1,"description":"Per-shot desc","missed_transitions":[{"offset_s":0.42,"type":"CUT"}]}`, nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pass1WithShots || resolveCalled || chunkCalled || !cleanedUp {
			t.Errorf("pass1WithShots=%v resolveCalled=%v chunkCalled=%v cleanedUp=%v", pass1WithShots, resolveCalled, chunkCalled, cleanedUp)
		}
		if gotURI != "gs://low-res/_derived/clips/v.mp4/shot_1_1.mp4" || !strings.Contains(gotPrompt, "Per-shot script") {
			t.Errorf("gotURI=%q gotPrompt=%q", gotURI, gotPrompt)
		}
		if gotVM == nil || gotVM.StartOffset != 0 || gotVM.EndOffset != 0 || gotVM.FPS == nil || *gotVM.FPS != 4.0 {
			t.Errorf("VideoMetadata = %+v, want zero offsets and FPS=4.0", gotVM)
		}
		if !strings.Contains(compact, "Per-shot script") || desc == nil || desc.TimeOriginMs != 0 || len(desc.Shots) != 1 || desc.Shots[0].Description != "Per-shot desc" {
			t.Errorf("compact=%s desc=%+v", compact, desc)
		}
		mt := desc.Shots[0].MissedTransitions
		if len(mt) != 1 || mt[0].MediaMs != 1500 || mt[0].OffsetS != 1.5 {
			t.Errorf("missed_transitions = %+v, want MediaMs=1500 OffsetS=1.5", mt)
		}
	})

	t.Run("video_per_shot mode returns error when context is cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		compact, desc, err := runSegmentShotDescription(ctx, segmentShotModeConfig{
			seq:        1,
			basePrompt: "BASE",
			segShots: &SegmentShots{
				Sequence: 1,
				Shots:    []Shot{{Index: 1, StartMs: 1000, EndMs: 3000}},
			},
			shotsCfg: cloud.Shots{DescribeMode: "video_per_shot"},
			makeShotClip: func(_ context.Context, name string, startMs, _ int64) (shotClip, error) {
				return shotClip{URI: "gs://b/" + name + ".mp4", OriginMs: startMs}, nil
			},
			generateVideo: func(string, bool) (string, error) {
				cancel()
				return `{"sequence":1,"start":"00:00:01","end":"00:00:03","script":"OK"}`, nil
			},
			generateSingleShot: func([]*genai.Part) (string, error) {
				t.Fatal("should not call generateSingleShot after cancel")
				return "", nil
			},
		})
		if !errors.Is(err, context.Canceled) || compact != "" || desc != nil {
			t.Errorf("got (%q, %v, %v), want (\"\", nil, Canceled)", compact, desc, err)
		}
	})

	t.Run("frames mode returns nil desc without failing segment when local path unavailable", func(t *testing.T) {
		compact, desc, err := runSegmentShotDescription(context.Background(), segmentShotModeConfig{
			seq:        1,
			basePrompt: "BASE",
			segShots:   segShots,
			shotsCfg:   cloud.Shots{DescribeMode: "frames"},
			generateVideo: func(string, bool) (string, error) {
				return `{"sequence":1,"start":"00:00:01","end":"00:00:02","script":"OK"}`, nil
			},
			resolveMediaPath: func() (string, error) { return "", errors.New("not mounted") },
		})
		if err != nil || desc != nil || !strings.Contains(compact, "OK") {
			t.Errorf("got (%s, %v, %v), want (OK, nil, nil)", compact, desc, err)
		}
	})

	t.Run("invalid config values return error", func(t *testing.T) {
		for _, cfg := range []cloud.Shots{
			{DescribeMode: "bogus"},
			{DescribeFrames: "bogus"},
			{DescribeMediaResolution: "bogus"},
			{DescribeThinkingLevel: "minimal"},
		} {
			videoCalled := false
			if _, _, err := runSegmentShotDescription(context.Background(), segmentShotModeConfig{
				segShots: segShots,
				shotsCfg: cfg,
				generateVideo: func(string, bool) (string, error) {
					videoCalled = true
					return "", nil
				},
			}); err == nil {
				t.Errorf("expected error for %+v", cfg)
			}
			if videoCalled {
				t.Errorf("expected fail-fast before Pass 1 for %+v", cfg)
			}
		}
	})
}
