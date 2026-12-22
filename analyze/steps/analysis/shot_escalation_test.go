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
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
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

func TestBuildSingleShotVideoParts(t *testing.T) {
	const uri = "gs://low-res/sample.mp4"

	t.Run("escalation sets FPS when duration >= 1000ms and omits near-black cue when bright", func(t *testing.T) {
		prior := ShotDescription{Index: 4, Description: "Blurry sign."}
		parts := buildSingleShotVideoParts(singleShotVideoPrompt{
			seq:        2,
			sh:         Shot{Index: 4, StartMs: 10000, EndMs: 11000},
			videoURI:   uri,
			startOff:   580 * time.Millisecond,
			endOff:     1420 * time.Millisecond,
			fps:        4.0,
			priorDraft: &prior,
		})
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

	t.Run("escalation keeps FPS set for sub-second shot and includes near-black audio cue", func(t *testing.T) {
		prior := ShotDescription{Index: 5, NearBlack: true}
		parts := buildSingleShotVideoParts(singleShotVideoPrompt{
			seq:        2,
			sh:         Shot{Index: 5, StartMs: 11000, EndMs: 11500},
			videoURI:   uri,
			startOff:   11062 * time.Millisecond,
			endOff:     11438 * time.Millisecond,
			fps:        6.0,
			priorDraft: &prior,
		})
		if !strings.Contains(parts[0].Text, "near-black") || !strings.Contains(parts[0].Text, "audio/SFX") {
			t.Errorf("missing near-black audio cue: %s", parts[0].Text)
		}
		vm := parts[1].VideoMetadata
		if vm == nil || vm.FPS == nil || *vm.FPS != 6.0 {
			t.Errorf("expected FPS=6.0 for sub-second shot, got %+v", vm)
		}
	})

	t.Run("video_per_shot truncates segment script and toggles prev shot continuity", func(t *testing.T) {
		longScript := strings.Repeat("x", maxPerShotScriptRunes+200)
		withPrev := buildSingleShotVideoParts(singleShotVideoPrompt{
			seq:             1,
			sh:              Shot{Index: 2, StartMs: 2000, EndMs: 4000},
			videoURI:        uri,
			startOff:        2080 * time.Millisecond,
			endOff:          3920 * time.Millisecond,
			fps:             4.0,
			segmentScript:   longScript,
			prevShotSummary: "Shot 1: A door opens.",
			spokenExcerpt:   "Hello there.",
			hasPrevShot:     true,
		})[0].Text
		if !strings.Contains(withPrev, "Segment script (background context only; do not invent visuals not in this clip):") {
			t.Errorf("missing segment script label:\n%s", withPrev)
		}
		if strings.Contains(withPrev, longScript) {
			t.Errorf("segment script was not truncated")
		}
		if !strings.Contains(withPrev, "Shot 1: A door opens.") {
			t.Errorf("missing prevShotSummary:\n%s", withPrev)
		}
		if !strings.Contains(withPrev, `"Hello there."`) {
			t.Errorf("missing spokenExcerpt:\n%s", withPrev)
		}
		if !strings.Contains(withPrev, "true only if this shot continues the previous shot") {
			t.Errorf("expected continuity same_shot_as_previous instruction:\n%s", withPrev)
		}

		noPrev := buildSingleShotVideoParts(singleShotVideoPrompt{
			seq:             1,
			sh:              Shot{Index: 2, StartMs: 2000, EndMs: 4000},
			videoURI:        uri,
			startOff:        2080 * time.Millisecond,
			endOff:          3920 * time.Millisecond,
			fps:             4.0,
			prevShotSummary: "Shot 1: Should be omitted.",
			hasPrevShot:     false,
		})[0].Text
		if strings.Contains(noPrev, "Should be omitted") {
			t.Errorf("prevShotSummary included when hasPrevShot=false:\n%s", noPrev)
		}
		if !strings.Contains(noPrev, "must be false for this shot") {
			t.Errorf("expected forced-false same_shot_as_previous instruction:\n%s", noPrev)
		}
	})
}

func TestParseSingleShotDescription(t *testing.T) {
	d, rejected, err := parseSingleShotDescription(`  {"index":42,"description":"Ok","shot_size":"Bad","camera_angle":"Low Angle"}  `, 3)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Index != 3 || d.ShotSize != "" || d.CameraAngle != "Low Angle" || rejected != 1 {
		t.Errorf("got d=%+v rejected=%d", d, rejected)
	}
	for _, raw := range []string{"null", "[]", `"str"`, "{bad", ""} {
		if _, _, err := parseSingleShotDescription(raw, 1); err == nil {
			t.Errorf("expected error for %q", raw)
		}
	}
}

func TestShouldEscalateFlaggedShots(t *testing.T) {
	desc := &SegmentShotDescriptions{Sequence: 1}
	flagged := cloud.Shots{DescribeEscalation: "flagged"}
	off := cloud.Shots{DescribeEscalation: "off"}
	if !shouldEscalateFlaggedShots(describeModeFrames, flagged, desc) {
		t.Error("expected frames + flagged + desc to escalate")
	}
	for _, tc := range []struct {
		mode string
		cfg  cloud.Shots
		desc *SegmentShotDescriptions
	}{
		{describeModeFrames, off, desc},
		{describeModeFrames, flagged, nil},
		{describeModeVideo, flagged, desc},
		{describeModeVideoPerShot, flagged, desc},
	} {
		if shouldEscalateFlaggedShots(tc.mode, tc.cfg, tc.desc) {
			t.Errorf("expected no escalation for mode=%q cfg=%+v descNil=%v", tc.mode, tc.cfg, tc.desc == nil)
		}
	}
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
		escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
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
		escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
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
		escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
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
		escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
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

	t.Run("preserves Pass 2 same_shot_as_previous when no prior shot summary is passed", func(t *testing.T) {
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots: []ShotDescription{
				{Index: 1, Description: "Prior 1", NeedsCloserLook: true, SameShotAsPrevious: true},
				{Index: 2, Description: "Prior 2", NeedsCloserLook: true, SameShotAsPrevious: false},
			},
		}
		var sawPromptNote bool
		escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
			seq:      1,
			mode:     "flagged",
			videoURI: uri,
			generate: func(parts []*genai.Part) (string, error) {
				prompt := parts[0].Text
				if strings.Contains(prompt, "preserves Pass 2's value") {
					sawPromptNote = true
				}
				if strings.Contains(prompt, "single shot 1") {
					return `{"index":1,"description":"Updated 1","same_shot_as_previous":false}`, nil
				}
				return `{"index":2,"description":"Updated 2","same_shot_as_previous":true}`, nil
			},
		})
		if !sawPromptNote {
			t.Errorf("expected escalation prompt to note Pass 2 same_shot_as_previous is preserved")
		}
		if !desc.Shots[0].SameShotAsPrevious || desc.Shots[0].Description != "Updated 1" {
			t.Errorf("shot 1 = %+v, want Description=Updated 1 and SameShotAsPrevious=true preserved", desc.Shots[0])
		}
		if desc.Shots[1].SameShotAsPrevious || desc.Shots[1].Description != "Updated 2" {
			t.Errorf("shot 2 = %+v, want Description=Updated 2 and SameShotAsPrevious=false preserved", desc.Shots[1])
		}
	})

	t.Run("stops between escalated shots when context is cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots: []ShotDescription{
				{Index: 1, Description: "Prior 1", NearBlack: true, NeedsCloserLook: true},
				{Index: 2, Description: "Prior 2", NeedsCloserLook: true},
			},
		}
		calls := 0
		escalateFlaggedShots(ctx, desc, segShots, shotEscalationOptions{
			seq:      1,
			mode:     "flagged",
			videoURI: uri,
			generate: func([]*genai.Part) (string, error) {
				calls++
				cancel()
				return `{"index":1,"description":"Updated 1"}`, nil
			},
		})
		if calls != 1 || desc.Shots[0].Description != "Updated 1" || desc.Shots[1].Description != "Prior 2" {
			t.Errorf("calls=%d s1=%+v s2=%+v; want 1 call, s1 updated, s2 untouched", calls, desc.Shots[0], desc.Shots[1])
		}
	})
}

func TestDescribeSegmentShotsVideoPerShot(t *testing.T) {
	const clipURI = "gs://low-res/_derived/clips/sample.mp4/2.mp4"

	t.Run("sequential threads prior shot summary and handles same_shot_as_previous", func(t *testing.T) {
		shots := []Shot{
			{Index: 1, StartMs: 10000, EndMs: 11000},
			{Index: 2, StartMs: 11000, EndMs: 12000},
			{Index: 3, StartMs: 12000, EndMs: 13000},
		}
		utts := []Utterance{{StartMs: 11100, EndMs: 11900, Text: "Move now."}}
		longFirst := strings.Repeat("a", maxPriorShotRunes+50)
		var prompts []string
		desc := describeSegmentShotsVideoPerShot(context.Background(), shots, videoPerShotOptions{
			seq:                 2,
			originMs:            10000,
			videoURI:            clipURI,
			videoOriginMs:       9500,
			videoMaxEndOffsetMs: 4000,
			segmentScript:       "A quiet hallway.",
			utts:                utts,
			fps:                 5.0,
			concurrency:         1,
			generate: func(parts []*genai.Part) (string, error) {
				idx := len(prompts) + 1
				prompts = append(prompts, parts[0].Text)
				switch idx {
				case 1:
					// Model tries same_shot_as_previous=true on shot 1; Go must force false.
					return fmt.Sprintf(`{"index":9,"description":%q,"same_shot_as_previous":true}`, longFirst), nil
				case 2:
					vm := parts[1].VideoMetadata
					if vm == nil || vm.StartOffset != 1580*time.Millisecond || vm.EndOffset != 2420*time.Millisecond || vm.FPS == nil || *vm.FPS != 5.0 {
						t.Errorf("shot 2 VideoMetadata = %+v, want 1580ms-2420ms at 5.0 fps", vm)
					}
					return `{"index":2,"description":"Same angle continues.","same_shot_as_previous":true}`, nil
				default:
					return `{"index":3,"description":"Cut to exterior.","same_shot_as_previous":false}`, nil
				}
			},
		})
		if desc == nil || desc.Sequence != 2 || desc.VocabVersion != model.ShotGrammarVocabVersion || desc.TimeOriginMs != 10000 {
			t.Fatalf("desc header = %+v", desc)
		}
		if len(desc.Shots) != 3 {
			t.Fatalf("len(desc.Shots) = %d, want 3", len(desc.Shots))
		}
		if desc.Shots[0].Index != 1 || desc.Shots[0].SameShotAsPrevious {
			t.Errorf("shot 1 = %+v, want index=1 same_shot_as_previous=false", desc.Shots[0])
		}
		if !desc.Shots[1].SameShotAsPrevious {
			t.Errorf("shot 2 = %+v, want same_shot_as_previous=true", desc.Shots[1])
		}
		if !strings.Contains(prompts[0], "must be false for this shot") || strings.Contains(prompts[0], "Previous shot") {
			t.Errorf("shot 1 prompt unexpected:\n%s", prompts[0])
		}
		wantTrunc := "Shot 1: " + strings.Repeat("a", maxPriorShotRunes) + "..."
		if !strings.Contains(prompts[1], wantTrunc) || !strings.Contains(prompts[1], `"Move now."`) {
			t.Errorf("shot 2 prompt missing truncated prior or spoken excerpt:\n%s", prompts[1])
		}
		if !strings.Contains(prompts[2], "Shot 2: Same angle continues.") {
			t.Errorf("shot 3 prompt missing shot 2 summary:\n%s", prompts[2])
		}
	})

	t.Run("concurrent pool bounds workers and forces same_shot_as_previous false", func(t *testing.T) {
		shots := make([]Shot, 9)
		for i := range shots {
			shots[i] = Shot{Index: i + 1, StartMs: int64(i) * 1000, EndMs: int64(i+1) * 1000}
		}
		var inFlight atomic.Int32
		var maxInFlight atomic.Int32
		var mu sync.Mutex
		var sawPrevPrompt bool
		desc := describeSegmentShotsVideoPerShot(context.Background(), shots, videoPerShotOptions{
			seq:           1,
			videoURI:      clipURI,
			segmentScript: "Fast montage.",
			concurrency:   3,
			generate: func(parts []*genai.Part) (string, error) {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer inFlight.Add(-1)
				time.Sleep(5 * time.Millisecond)
				text := parts[0].Text
				if strings.Contains(text, "Previous shot") {
					mu.Lock()
					sawPrevPrompt = true
					mu.Unlock()
				}
				return `{"index":1,"description":"Frame.","same_shot_as_previous":true}`, nil
			},
		})
		if desc == nil || len(desc.Shots) != 9 {
			t.Fatalf("desc = %+v, want 9 shots", desc)
		}
		if sawPrevPrompt {
			t.Error("concurrent mode must not include previous shot summary")
		}
		if maxInFlight.Load() > 3 || maxInFlight.Load() < 1 {
			t.Errorf("maxInFlight = %d, want in [1, 3]", maxInFlight.Load())
		}
		for i, sh := range desc.Shots {
			if sh.Index != i+1 || sh.SameShotAsPrevious {
				t.Errorf("shot[%d] = %+v, want index=%d same_shot_as_previous=false", i, sh, i+1)
			}
		}
	})

	t.Run("partial failure fails open, resets prior summary, and increments shotErr", func(t *testing.T) {
		shots := []Shot{
			{Index: 1, StartMs: 1000, EndMs: 2000},
			{Index: 2, StartMs: 2000, EndMs: 3000}, // generate error
			{Index: 3, StartMs: 3000, EndMs: 4000}, // invalid JSON
			{Index: 4, StartMs: 9000, EndMs: 9500}, // out of range (maxEnd=5000)
			{Index: 5, StartMs: 4000, EndMs: 5000}, // succeeds, no prior summary
		}
		var stats shotDescStats
		var shot5Prompt string
		desc := describeSegmentShotsVideoPerShot(context.Background(), shots, videoPerShotOptions{
			seq:                 1,
			videoURI:            clipURI,
			videoMaxEndOffsetMs: 5000,
			concurrency:         1,
			stats:               &stats,
			generate: func(parts []*genai.Part) (string, error) {
				p := parts[0].Text
				switch {
				case strings.Contains(p, "single shot 1"):
					return `{"index":1,"description":"First."}`, nil
				case strings.Contains(p, "single shot 2"):
					return "", errors.New("boom")
				case strings.Contains(p, "single shot 3"):
					return "null", nil
				case strings.Contains(p, "single shot 5"):
					shot5Prompt = p
					return `{"index":5,"description":"Fifth.","same_shot_as_previous":true}`, nil
				default:
					t.Errorf("unexpected prompt: %s", p)
					return "", nil
				}
			},
		})
		if desc == nil || len(desc.Shots) != 2 || desc.Shots[0].Index != 1 || desc.Shots[1].Index != 5 {
			t.Fatalf("desc = %+v, want shots 1 and 5", desc)
		}
		if strings.Contains(shot5Prompt, "Previous shot") || desc.Shots[1].SameShotAsPrevious {
			t.Errorf("shot 5 leaked prior summary or kept same_shot_as_previous: shot=%+v prompt=%s", desc.Shots[1], shot5Prompt)
		}
		if stats.shotErr.Load() != 3 || !strings.Contains(stats.String(), "3 shot errors") {
			t.Errorf("stats = %s, want 3 shot errors", &stats)
		}
	})

	t.Run("all shots failing returns nil", func(t *testing.T) {
		shots := []Shot{{Index: 1, StartMs: 0, EndMs: 1000}}
		var stats shotDescStats
		desc := describeSegmentShotsVideoPerShot(context.Background(), shots, videoPerShotOptions{
			seq:      1,
			videoURI: clipURI,
			stats:    &stats,
			generate: func([]*genai.Part) (string, error) { return "", errors.New("down") },
		})
		if desc != nil || stats.shotErr.Load() != 1 {
			t.Errorf("desc=%+v stats=%s, want nil and 1 shot error", desc, &stats)
		}
	})
}
