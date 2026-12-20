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
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

func TestTrimClipLeadIn(t *testing.T) {
	const clipURI = "gs://low-res/_derived/clips/sample.mp4/2.mp4"
	tests := []struct {
		name    string
		req     common.GenerateContentConfig
		startMs int64
		want    common.GenerateContentConfig
	}{
		{
			name:    "trims keyframe lead-in on segment clip",
			req:     common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 0, EndOffsetMs: 5501, TimeOriginMs: 9499},
			startMs: 10000,
			want:    common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 501, EndOffsetMs: 5501, TimeOriginMs: 10000},
		},
		{
			name:    "no-op when clip starts exactly on segment start",
			req:     common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 0, EndOffsetMs: 5000, TimeOriginMs: 10000},
			startMs: 10000,
			want:    common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 0, EndOffsetMs: 5000, TimeOriginMs: 10000},
		},
		{
			name:    "no-op when clip origin is slightly after start due to slack",
			req:     common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 0, EndOffsetMs: 4999, TimeOriginMs: 10001},
			startMs: 10000,
			want:    common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 0, EndOffsetMs: 4999, TimeOriginMs: 10001},
		},
		{
			name:    "no-op when EndOffsetMs equals lead-in",
			req:     common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 0, EndOffsetMs: 501, TimeOriginMs: 9499},
			startMs: 10000,
			want:    common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 0, EndOffsetMs: 501, TimeOriginMs: 9499},
		},
		{
			name:    "no-op when EndOffsetMs is less than lead-in",
			req:     common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 0, EndOffsetMs: 400, TimeOriginMs: 9499},
			startMs: 10000,
			want:    common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 0, EndOffsetMs: 400, TimeOriginMs: 9499},
		},
		{
			name:    "no-op for whole-file request without FileURI",
			req:     common.GenerateContentConfig{StartOffsetMs: 10000, EndOffsetMs: 15000, TimeOriginMs: 9500},
			startMs: 10000,
			want:    common.GenerateContentConfig{StartOffsetMs: 10000, EndOffsetMs: 15000, TimeOriginMs: 9500},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.req
			trimClipLeadIn(&got, tc.startMs)
			if got != tc.want {
				t.Errorf("trimClipLeadIn(%+v, %d) = %+v, want %+v", tc.req, tc.startMs, got, tc.want)
			}
		})
	}
	// Nil receiver must not panic.
	trimClipLeadIn(nil, 10000)

	// After trimming, relative shot-list timestamps start at 0.00 s.
	req := common.GenerateContentConfig{FileURI: clipURI, StartOffsetMs: 0, EndOffsetMs: 5501, TimeOriginMs: 9499}
	trimClipLeadIn(&req, 10000)
	block := formatShotListPromptBlock([]Shot{{Index: 1, StartMs: 10000, EndMs: 12450}}, req.TimeOriginMs)
	if !strings.Contains(block, "shot 1: 0.00-2.45 s") {
		t.Errorf("expected trimmed shot list to start at 0.00 s, got:\n%s", block)
	}
}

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

	// Mismatched inputs yield nil.
	if mergeSegmentShots(nil, desc) != nil {
		t.Error("expected nil for empty structShots")
	}
	if mergeSegmentShots(structShots, nil) != nil {
		t.Error("expected nil for nil desc")
	}
	if mergeSegmentShots(structShots, &SegmentShotDescriptions{Shots: desc.Shots[:1]}) != nil {
		t.Error("expected nil for length mismatch")
	}
	if mergeSegmentShots([]Shot{{Index: 1}, {Index: 1}}, desc) != nil {
		t.Error("expected nil for duplicate struct index")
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
