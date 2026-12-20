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
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"google.golang.org/genai"
)

func TestDescribeEscalationDefaults(t *testing.T) {
	if describeEscalationMaxPerSegment(0) != 5 || describeEscalationMaxPerSegment(-2) != 5 || describeEscalationMaxPerSegment(3) != 3 {
		t.Errorf("describeEscalationMaxPerSegment defaults mismatch")
	}
	if describeEscalationFPS(0) != 4.0 || describeEscalationFPS(-1) != 4.0 || describeEscalationFPS(6.0) != 6.0 || describeEscalationFPS(30.0) != 24.0 {
		t.Errorf("describeEscalationFPS defaults/clamp mismatch")
	}
}

func TestShotVideoSource(t *testing.T) {
	const fallback = "gs://low-res/sample.mp4"
	const clip = "gs://low-res/_derived/clips/sample.mp4/2.mp4"

	uri, origin, maxEnd := shotVideoSource(nil, fallback)
	if uri != fallback || origin != 0 || maxEnd != 0 {
		t.Errorf("nil req = (%q, %d, %d), want (%q, 0, 0)", uri, origin, maxEnd, fallback)
	}
	uri, origin, maxEnd = shotVideoSource(&common.GenerateContentConfig{TimeOriginMs: 5000, EndOffsetMs: 9000}, fallback)
	if uri != fallback || origin != 0 || maxEnd != 0 {
		t.Errorf("empty FileURI = (%q, %d, %d), want (%q, 0, 0)", uri, origin, maxEnd, fallback)
	}
	req := &common.GenerateContentConfig{FileURI: clip, TimeOriginMs: 9499, EndOffsetMs: 5501}
	uri, origin, maxEnd = shotVideoSource(req, fallback)
	if uri != clip || origin != 9499 || maxEnd != 5501 {
		t.Errorf("clip req = (%q, %d, %d), want (%q, 9499, 5501)", uri, origin, maxEnd, clip)
	}
}

func TestShotVideoInterval(t *testing.T) {
	ms := func(v int64) time.Duration { return time.Duration(v) * time.Millisecond }
	tests := []struct {
		name           string
		startMs, endMs int64
		originMs       int64
		maxEndOffsetMs int64
		wantStart      time.Duration
		wantEnd        time.Duration
		wantOK         bool
	}{
		{"830ms uses full 80ms inset", 10000, 10830, 0, 0, ms(10080), ms(10750), true},
		{"500ms uses 62ms inset", 10000, 10500, 0, 0, ms(10062), ms(10438), true},
		{"60ms tiny shot skips inset", 10000, 10060, 0, 0, ms(10000), ms(10060), true},
		{"clip with keyframe lead-in", 10000, 12000, 9500, 5500, ms(580), ms(2420), true},
		{"clamped to maxEndOffsetMs", 14000, 16000, 9500, 5500, ms(4580), ms(5420), true},
		{"start before origin clamped to 0", 9200, 10500, 9500, 5500, ms(80), ms(920), true},
		{"entirely before origin returns false", 8000, 9000, 9500, 5500, 0, 0, false},
		{"entirely after maxEndOffsetMs returns false", 16000, 17000, 9500, 5500, 0, 0, false},
		{"zero duration returns false", 10000, 10000, 0, 0, 0, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotStart, gotEnd, ok := shotVideoInterval(tc.startMs, tc.endMs, tc.originMs, tc.maxEndOffsetMs)
			if ok != tc.wantOK || gotStart != tc.wantStart || gotEnd != tc.wantEnd {
				t.Errorf("shotVideoInterval(%d,%d,%d,%d) = (%v,%v,%v), want (%v,%v,%v)",
					tc.startMs, tc.endMs, tc.originMs, tc.maxEndOffsetMs,
					gotStart, gotEnd, ok, tc.wantStart, tc.wantEnd, tc.wantOK)
			}
		})
	}
}

func TestSelectShotsForEscalation(t *testing.T) {
	desc := &SegmentShotDescriptions{
		Shots: []ShotDescription{
			{Index: 1, NeedsCloserLook: true},                  // dur 3000
			{Index: 2, NearBlack: true},                        // dur 2000
			{Index: 3, NearBlack: true, NeedsCloserLook: true}, // dur 5000 (beats index 2 because both flags)
			{Index: 4, NearBlack: true},                        // dur 500 (beats index 2 because shorter)
			{Index: 5, NeedsCloserLook: true},                  // dur 1000 (beats index 1 because shorter)
			{Index: 6},                                         // unflagged
			{Index: 7, NearBlack: true},                        // zero-length span -> skipped
		},
	}
	structByIdx := map[int]Shot{
		1: {Index: 1, StartMs: 0, EndMs: 3000},
		2: {Index: 2, StartMs: 3000, EndMs: 5000},
		3: {Index: 3, StartMs: 5000, EndMs: 10000},
		4: {Index: 4, StartMs: 10000, EndMs: 10500},
		5: {Index: 5, StartMs: 10500, EndMs: 11500},
		6: {Index: 6, StartMs: 11500, EndMs: 12000},
		7: {Index: 7, StartMs: 12000, EndMs: 12000},
	}
	// Expected priority order (by Index): 3, 4, 2, 5, 1
	gotAll := selectShotsForEscalation(desc, structByIdx, 10)
	var gotIdx []int
	for _, pos := range gotAll {
		gotIdx = append(gotIdx, desc.Shots[pos].Index)
	}
	if !slices.Equal(gotIdx, []int{3, 4, 2, 5, 1}) {
		t.Fatalf("all selected indices = %v, want [3 4 2 5 1]", gotIdx)
	}

	gotCapped := selectShotsForEscalation(desc, structByIdx, 3)
	var cappedIdx []int
	for _, pos := range gotCapped {
		cappedIdx = append(cappedIdx, desc.Shots[pos].Index)
	}
	if !slices.Equal(cappedIdx, []int{3, 4, 2}) {
		t.Fatalf("capped selected indices = %v, want [3 4 2]", cappedIdx)
	}
}

func TestBuildSingleShotEscalationParts(t *testing.T) {
	const uri = "gs://low-res/sample.mp4"

	t.Run("sets FPS when duration >= 1000ms and omits near-black cue when bright", func(t *testing.T) {
		parts := buildSingleShotEscalationParts(2, Shot{Index: 4, StartMs: 10000, EndMs: 11000}, ShotDescription{Index: 4, Description: "Blurry sign."}, uri, 580*time.Millisecond, 1420*time.Millisecond, 4.0)
		if len(parts) != 2 {
			t.Fatalf("len(parts) = %d, want 2", len(parts))
		}
		if strings.Contains(parts[0].Text, "near-black") {
			t.Errorf("unexpected near-black cue: %s", parts[0].Text)
		}
		if !strings.Contains(parts[0].Text, "Blurry sign.") {
			t.Errorf("missing prior description: %s", parts[0].Text)
		}
		if !strings.Contains(parts[0].Text, "person, character, creature, or franchise") {
			t.Errorf("missing tightened strict-names rule: %s", parts[0].Text)
		}
		vp := parts[1]
		if vp.FileData == nil || vp.FileData.FileURI != uri || vp.FileData.MIMEType != common.GENAI_INPUT_FILE_TYPE {
			t.Errorf("FileData = %+v, want %s (%s)", vp.FileData, uri, common.GENAI_INPUT_FILE_TYPE)
		}
		vm := vp.VideoMetadata
		if vm == nil || vm.StartOffset != 580*time.Millisecond || vm.EndOffset != 1420*time.Millisecond {
			t.Fatalf("VideoMetadata = %+v, want 580ms-1420ms", vm)
		}
		if vm.FPS == nil || *vm.FPS != 4.0 {
			t.Errorf("FPS = %v, want 4.0", vm.FPS)
		}
	})

	t.Run("keeps FPS set for sub-second shot and includes near-black audio cue", func(t *testing.T) {
		parts := buildSingleShotEscalationParts(2, Shot{Index: 5, StartMs: 11000, EndMs: 11500}, ShotDescription{Index: 5, NearBlack: true}, uri, 11062*time.Millisecond, 11438*time.Millisecond, 6.0)
		if !strings.Contains(parts[0].Text, "near-black") || !strings.Contains(parts[0].Text, "audio/SFX") {
			t.Errorf("missing near-black audio cue: %s", parts[0].Text)
		}
		vm := parts[1].VideoMetadata
		if vm == nil || vm.FPS == nil || *vm.FPS != 6.0 {
			t.Errorf("expected FPS=6.0 for sub-second shot, got %+v", vm)
		}
	})
}

func TestEscalateFlaggedShots(t *testing.T) {
	const uri = "gs://low-res/sample.mp4"
	segShots := &SegmentShots{
		Sequence: 1,
		Shots: []Shot{
			{Index: 1, StartMs: 0, EndMs: 2000},
			{Index: 2, StartMs: 2000, EndMs: 2500},
			{Index: 3, StartMs: 2500, EndMs: 4000},
			{Index: 4, StartMs: 4000, EndMs: 6000},
		},
	}

	t.Run("off mode is a no-op", func(t *testing.T) {
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots:    []ShotDescription{{Index: 1, Description: "Original", NearBlack: true, NeedsCloserLook: true}},
		}
		called := false
		escalateFlaggedShots(desc, segShots, shotEscalationOptions{
			seq:      1,
			mode:     "off",
			videoURI: uri,
			generate: func([]*genai.Part) (string, error) {
				called = true
				return "", nil
			},
		})
		if called || desc.Shots[0].Description != "Original" || !desc.Shots[0].NeedsCloserLook {
			t.Errorf("off mode modified shot or called generate: called=%v shot=%+v", called, desc.Shots[0])
		}
	})

	t.Run("replaces flagged shots, validates grammar, preserves index and NearBlack, clears NeedsCloserLook, and fails open", func(t *testing.T) {
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots: []ShotDescription{
				{Index: 1, Description: "Prior 1", NeedsCloserLook: true},
				{Index: 2, Description: "Prior 2", NearBlack: true, NeedsCloserLook: true},
				{Index: 3, Description: "Prior 3", NeedsCloserLook: true},
				{Index: 4, Description: "Prior 4"}, // unflagged
			},
		}
		var stats shotDescStats
		calls := 0
		escalateFlaggedShots(desc, segShots, shotEscalationOptions{
			seq:           1,
			mode:          "flagged",
			videoURI:      uri,
			maxPerSegment: 3,
			fps:           4.0,
			stats:         &stats,
			generate: func(parts []*genai.Part) (string, error) {
				calls++
				prompt := parts[0].Text
				switch {
				case strings.Contains(prompt, "single shot 2"):
					vm := parts[1].VideoMetadata
					if vm == nil || vm.StartOffset != 2062*time.Millisecond || vm.EndOffset != 2438*time.Millisecond || vm.FPS == nil || *vm.FPS != 4.0 {
						t.Errorf("shot 2 VideoMetadata = %+v, want 2062ms-2438ms at 4.0 fps", vm)
					}
					// Valid response, intentionally wrong index & invalid grammar value & needs_closer_look=true.
					return `{"index":99,"description":"Footsteps echo in a dark corridor.","shot_size":"Wide Shot","camera_angle":"BogusAngle","camera_movement":"Static Shot","on_screen_text":"","people":[],"inferred_names":[],"same_shot_as_previous":false,"needs_closer_look":true,"missed_transitions":[{"offset_s":2.2,"type":"FADE"}]}`, nil
				case strings.Contains(prompt, "single shot 3"):
					return "", errors.New("rpc timeout")
				case strings.Contains(prompt, "single shot 1"):
					return "{malformed", nil
				default:
					t.Errorf("unexpected escalation prompt: %s", prompt)
					return "", nil
				}
			},
		})
		if calls != 3 {
			t.Fatalf("calls = %d, want 3", calls)
		}
		// Shot 2 succeeded.
		s2 := desc.Shots[1]
		if s2.Index != 2 || !s2.NearBlack || s2.NeedsCloserLook ||
			s2.Description != "Footsteps echo in a dark corridor." ||
			s2.CameraAngle != "" || s2.ShotSize != "Wide Shot" ||
			len(s2.MissedTransitions) != 1 || s2.MissedTransitions[0].MediaMs != 2200 {
			t.Errorf("shot 2 = %+v", s2)
		}
		// Shot 3 (error) and shot 1 (bad JSON) kept prior descriptions.
		if desc.Shots[2].Description != "Prior 3" || desc.Shots[0].Description != "Prior 1" {
			t.Errorf("failed escalations did not fail open: s1=%+v s3=%+v", desc.Shots[0], desc.Shots[2])
		}
		// Shot 4 was untouched.
		if desc.Shots[3].Description != "Prior 4" {
			t.Errorf("unflagged shot 4 changed: %+v", desc.Shots[3])
		}
		if stats.escalated.Load() != 1 || stats.escalationErr.Load() != 2 || stats.rejectedGrammar.Load() != 1 {
			t.Errorf("stats = %s, want 1 escalated, 2 errors, 1 rejected grammar", &stats)
		}
	})

	t.Run("out-of-range interval fails open without calling generate", func(t *testing.T) {
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots:    []ShotDescription{{Index: 1, Description: "Keep out-of-range", NeedsCloserLook: true}},
		}
		var stats shotDescStats
		called := false
		escalateFlaggedShots(desc, segShots, shotEscalationOptions{
			seq:                 1,
			mode:                "flagged",
			videoURI:            uri,
			videoOriginMs:       5000,
			videoMaxEndOffsetMs: 3000,
			stats:               &stats,
			generate: func([]*genai.Part) (string, error) {
				called = true
				return "", nil
			},
		})
		if called || desc.Shots[0].Description != "Keep out-of-range" || !desc.Shots[0].NeedsCloserLook {
			t.Errorf("out-of-range shot modified or called generate: called=%v shot=%+v", called, desc.Shots[0])
		}
	})

	t.Run("null JSON response fails open", func(t *testing.T) {
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots:    []ShotDescription{{Index: 1, Description: "Keep me", NeedsCloserLook: true}},
		}
		var stats shotDescStats
		escalateFlaggedShots(desc, segShots, shotEscalationOptions{
			seq:      1,
			mode:     "flagged",
			videoURI: uri,
			stats:    &stats,
			generate: func([]*genai.Part) (string, error) { return "null", nil },
		})
		if desc.Shots[0].Description != "Keep me" || stats.escalationErr.Load() != 1 || stats.escalated.Load() != 0 {
			t.Errorf("null response did not fail open: shot=%+v stats=%s", desc.Shots[0], &stats)
		}
	})
}
