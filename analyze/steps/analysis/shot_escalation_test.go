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
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/genai"
)

func TestDescribeSingleShotDefaults(t *testing.T) {
	if describeEscalationMaxPerSegment(0) != 5 || describeEscalationMaxPerSegment(-2) != 5 || describeEscalationMaxPerSegment(3) != 3 {
		t.Errorf("describeEscalationMaxPerSegment defaults mismatch")
	}
	if describeVideoFPS(0) != 4.0 || describeVideoFPS(-1) != 4.0 || describeVideoFPS(6.0) != 6.0 || describeVideoFPS(30.0) != 24.0 {
		t.Errorf("describeVideoFPS defaults/clamp mismatch")
	}
	if describeConcurrency(-1) != 1 || describeConcurrency(0) != 1 || describeConcurrency(1) != 1 ||
		describeConcurrency(3) != 3 || describeConcurrency(4) != 4 || describeConcurrency(12) != 4 {
		t.Errorf("describeConcurrency defaults/cap mismatch")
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

func TestIntervalCollapsesOnWholeSeconds(t *testing.T) {
	ms := func(v int64) time.Duration { return time.Duration(v) * time.Millisecond }
	tests := []struct {
		name           string
		start, end     time.Duration
		wantCollapsing bool
	}{
		{"10.6-11.2 rounds to 11-11", ms(10600), ms(11200), true},
		{"0.58-1.42 rounds to 1-1", ms(580), ms(1420), true},
		{"1.5-2.5 banker-rounds to 2-2", ms(1500), ms(2500), true},
		{"0.4-0.5 banker-rounds to 0-0", ms(400), ms(500), true},
		{"0.5-1.4 banker-rounds to 0-1", ms(500), ms(1400), false},
		{"0.08-1.92 rounds to 0-2", ms(80), ms(1920), false},
		{"2.58-3.92 rounds to 3-4", ms(2580), ms(3920), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := intervalCollapsesOnWholeSeconds(tc.start, tc.end); got != tc.wantCollapsing {
				t.Errorf("intervalCollapsesOnWholeSeconds(%v, %v) = %v, want %v", tc.start, tc.end, got, tc.wantCollapsing)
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

	t.Run("per-shot clip omits start/end offsets, includes spoken excerpt, and uses supplied-context inferred_names wording", func(t *testing.T) {
		prior := ShotDescription{Index: 4, Description: "Blurry sign."}
		parts := buildSingleShotVideoParts(singleShotVideoPrompt{
			seq:            2,
			sh:             Shot{Index: 4, StartMs: 10000, EndMs: 11000},
			videoURI:       uri,
			useFullClip:    true,
			clipDurationMs: 840,
			fps:            4.0,
			priorDraft:     &prior,
			spokenExcerpt:  "Look at the sign, Alice.",
		})
		if len(parts) != 2 {
			t.Fatalf("len(parts) = %d, want 2", len(parts))
		}
		text := parts[0].Text
		if strings.Contains(text, "near-black") {
			t.Errorf("unexpected near-black cue: %s", text)
		}
		for _, want := range []string{
			"Blurry sign.",
			`"Look at the sign, Alice."`,
			"person, character, creature, or franchise",
			"supplied context",
			"outside background knowledge",
			"from the start of the attached shot clip (0.00 to 0.84 s)",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("prompt missing %q:\n%s", want, text)
			}
		}
		vp := parts[1]
		if vp.FileData == nil || vp.FileData.FileURI != uri || vp.FileData.MIMEType != common.GENAI_INPUT_FILE_TYPE {
			t.Errorf("FileData = %+v, want %s (%s)", vp.FileData, uri, common.GENAI_INPUT_FILE_TYPE)
		}
		vm := vp.VideoMetadata
		if vm == nil || vm.StartOffset != 0 || vm.EndOffset != 0 {
			t.Fatalf("VideoMetadata = %+v, want zero start/end offsets for per-shot clip", vm)
		}
		if vm.FPS == nil || *vm.FPS != 4.0 {
			t.Errorf("FPS = %v, want 4.0", vm.FPS)
		}
	})

	t.Run("fallback offset mode sets offsets and FPS and includes near-black audio cue", func(t *testing.T) {
		prior := ShotDescription{Index: 5, NearBlack: true}
		parts := buildSingleShotVideoParts(singleShotVideoPrompt{
			seq:        2,
			sh:         Shot{Index: 5, StartMs: 11000, EndMs: 13000},
			videoURI:   uri,
			startOff:   11080 * time.Millisecond,
			endOff:     12920 * time.Millisecond,
			fps:        6.0,
			priorDraft: &prior,
		})
		if !strings.Contains(parts[0].Text, "near-black") || !strings.Contains(parts[0].Text, "audio/SFX") {
			t.Errorf("missing near-black audio cue: %s", parts[0].Text)
		}
		if !strings.Contains(parts[0].Text, "(media time matching the interval above)") {
			t.Errorf("fallback prompt missing media-time offset instruction: %s", parts[0].Text)
		}
		vm := parts[1].VideoMetadata
		if vm == nil || vm.StartOffset != 11080*time.Millisecond || vm.EndOffset != 12920*time.Millisecond || vm.FPS == nil || *vm.FPS != 6.0 {
			t.Errorf("VideoMetadata = %+v, want 11080ms-12920ms at 6.0 fps", vm)
		}
	})

	t.Run("video_per_shot truncates segment script and toggles prev shot continuity", func(t *testing.T) {
		longScript := strings.Repeat("x", maxPerShotScriptRunes+200)
		withPrev := buildSingleShotVideoParts(singleShotVideoPrompt{
			seq:             1,
			sh:              Shot{Index: 2, StartMs: 2000, EndMs: 4000},
			videoURI:        uri,
			useFullClip:     true,
			clipDurationMs:  1840,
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
			useFullClip:     true,
			clipDurationMs:  1840,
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
	d, rejected, err := parseSingleShotDescription(
		`  {"index":42,"description":"Ok","shot_size":"Bad","camera_angle":"Low Angle","missed_transitions":[{"offset_s":1.25,"type":"CUT"}]}  `,
		3, 10080)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Index != 3 || d.ShotSize != "" || d.CameraAngle != "Low Angle" || rejected != 1 {
		t.Errorf("got d=%+v rejected=%d", d, rejected)
	}
	if len(d.MissedTransitions) != 1 || d.MissedTransitions[0].MediaMs != 11330 || d.MissedTransitions[0].OffsetS != 11.33 {
		t.Errorf("missed_transitions = %+v, want MediaMs=11330 OffsetS=11.33", d.MissedTransitions)
	}
	// clipOriginMs=0 keeps absolute offsets unchanged.
	d0, _, err := parseSingleShotDescription(`{"index":1,"description":"Ok","missed_transitions":[{"offset_s":5.5,"type":"FADE"}]}`, 1, 0)
	if err != nil || len(d0.MissedTransitions) != 1 || d0.MissedTransitions[0].MediaMs != 5500 || d0.MissedTransitions[0].OffsetS != 5.5 {
		t.Errorf("origin 0: d=%+v err=%v", d0, err)
	}
	for _, raw := range []string{"null", "[]", `"str"`, "{bad", ""} {
		if _, _, err := parseSingleShotDescription(raw, 1, 0); err == nil {
			t.Errorf("expected error for %q", raw)
		}
	}
}

func TestShouldEscalateFlaggedShots(t *testing.T) {
	desc := &SegmentShotDescriptions{Sequence: 1}
	if !shouldEscalateFlaggedShots(describeModeFrames, describeEscalationFlagged, desc) {
		t.Error("expected frames + flagged + desc to escalate")
	}
	for _, tc := range []struct {
		mode string
		esc  string
		desc *SegmentShotDescriptions
	}{
		{describeModeFrames, describeEscalationOff, desc},
		{describeModeFrames, describeEscalationFlagged, nil},
		{describeModeVideo, describeEscalationFlagged, desc},
		{describeModeVideoPerShot, describeEscalationFlagged, desc},
	} {
		if shouldEscalateFlaggedShots(tc.mode, tc.esc, tc.desc) {
			t.Errorf("expected no escalation for mode=%q esc=%q descNil=%v", tc.mode, tc.esc, tc.desc == nil)
		}
	}
}

func fakeShotClipMaker(cleaned *atomic.Int64) shotClipMaker {
	return func(_ context.Context, name string, startMs, _ int64) (shotClip, error) {
		return shotClip{
			URI:      "gs://low-res/_derived/clips/sample.mp4/" + name + ".mp4",
			OriginMs: startMs,
			cleanup: func() {
				if cleaned != nil {
					cleaned.Add(1)
				}
			},
		}, nil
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
		err := escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
			seq:          1,
			mode:         "off",
			makeShotClip: fakeShotClipMaker(nil),
			generate: func([]*genai.Part) (string, error) {
				called = true
				return "", nil
			},
		})
		if err != nil || called || desc.Shots[0].Description != "Original" || !desc.Shots[0].NeedsCloserLook {
			t.Errorf("off mode modified shot or called generate: err=%v called=%v shot=%+v", err, called, desc.Shots[0])
		}
	})

	t.Run("uses per-shot clips with zero offsets, spoken excerpts, shifted missed_transitions, immediate cleanup, and fail-open", func(t *testing.T) {
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots: []ShotDescription{
				{Index: 1, Description: "Prior 1", NeedsCloserLook: true},
				{Index: 2, Description: "Prior 2", NearBlack: true, NeedsCloserLook: true},
				{Index: 3, Description: "Prior 3", NeedsCloserLook: true},
				{Index: 4, Description: "Prior 4"}, // unflagged
			},
		}
		utts := []Utterance{
			{StartMs: 2050, EndMs: 2450, Text: "Who is there?"}, // midpoint 2250 -> shot 2
		}
		var stats shotDescStats
		var cleaned atomic.Int64
		calls := 0
		err := escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
			seq:           1,
			mode:          "flagged",
			utts:          utts,
			maxPerSegment: 3,
			fps:           4.0,
			makeShotClip:  fakeShotClipMaker(&cleaned),
			stats:         &stats,
			generate: func(parts []*genai.Part) (string, error) {
				calls++
				prompt := parts[0].Text
				switch {
				case strings.Contains(prompt, "single shot 2"):
					if !strings.Contains(prompt, `"Who is there?"`) {
						t.Errorf("shot 2 escalation prompt missing midpoint-matched spoken excerpt:\n%s", prompt)
					}
					if strings.Contains(prompt, "Segment script") {
						t.Errorf("escalation prompt must not include full segment script:\n%s", prompt)
					}
					vm := parts[1].VideoMetadata
					if vm == nil || vm.StartOffset != 0 || vm.EndOffset != 0 || vm.FPS == nil || *vm.FPS != 4.0 {
						t.Errorf("shot 2 VideoMetadata = %+v, want zero offsets at 4.0 fps", vm)
					}
					if parts[1].FileData.FileURI != "gs://low-res/_derived/clips/sample.mp4/shot_1_2.mp4" {
						t.Errorf("shot 2 FileURI = %q", parts[1].FileData.FileURI)
					}
					// Clip for shot 2 [2000, 2500] insets 62ms -> OriginMs=2062; offset_s=0.14 -> 2202ms / 2.202s.
					return `{"index":99,"description":"Footsteps echo in a dark corridor.","shot_size":"Wide Shot","camera_angle":"BogusAngle","camera_movement":"Static Shot","on_screen_text":"","people":[],"inferred_names":[],"same_shot_as_previous":false,"needs_closer_look":true,"missed_transitions":[{"offset_s":0.14,"type":"FADE"}]}`, nil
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
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 3 || cleaned.Load() != 3 {
			t.Fatalf("calls=%d cleaned=%d, want 3 and 3", calls, cleaned.Load())
		}
		// Shot 2 succeeded with absolute media times on MissedTransitions.
		s2 := desc.Shots[1]
		if s2.Index != 2 || !s2.NearBlack || s2.NeedsCloserLook ||
			s2.Description != "Footsteps echo in a dark corridor." ||
			s2.CameraAngle != "" || s2.ShotSize != "Wide Shot" ||
			len(s2.MissedTransitions) != 1 || s2.MissedTransitions[0].MediaMs != 2202 || s2.MissedTransitions[0].OffsetS != 2.202 {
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

	t.Run("fallback offset path skips collapsing sub-second intervals and counts collapsedInterval", func(t *testing.T) {
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots: []ShotDescription{
				{Index: 1, Description: "Prior 1", NeedsCloserLook: true},                  // 0-2000 -> 0.08-1.92 -> 0-2s (ok)
				{Index: 2, Description: "Prior 2", NearBlack: true, NeedsCloserLook: true}, // 2000-2500 -> 2.062-2.438 -> 2-2s (collapses!)
			},
		}
		var stats shotDescStats
		var calledShots []string
		err := escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
			seq:           1,
			mode:          "flagged",
			videoURI:      uri,
			maxPerSegment: 5,
			fps:           4.0,
			makeShotClip: func(context.Context, string, int64, int64) (shotClip, error) {
				return shotClip{}, errors.New("ffmpeg unavailable")
			},
			stats: &stats,
			generate: func(parts []*genai.Part) (string, error) {
				calledShots = append(calledShots, parts[0].Text)
				return `{"index":1,"description":"Fallback 1"}`, nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(calledShots) != 1 || !strings.Contains(calledShots[0], "single shot 1") {
			t.Fatalf("calledShots = %d, expected only shot 1", len(calledShots))
		}
		if desc.Shots[0].Description != "Fallback 1" || desc.Shots[1].Description != "Prior 2" {
			t.Errorf("shots = (%+v, %+v)", desc.Shots[0], desc.Shots[1])
		}
		if stats.escalated.Load() != 1 || stats.collapsedInterval.Load() != 1 || stats.escalationErr.Load() != 0 ||
			!strings.Contains(stats.String(), "1 collapsed intervals") {
			t.Errorf("stats = %s, want 1 escalated, 1 collapsed, 0 errors", &stats)
		}
	})

	t.Run("out-of-range fallback interval fails open without calling generate", func(t *testing.T) {
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots:    []ShotDescription{{Index: 1, Description: "Keep out-of-range", NeedsCloserLook: true}},
		}
		var stats shotDescStats
		called := false
		err := escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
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
		if err != nil || called || desc.Shots[0].Description != "Keep out-of-range" || !desc.Shots[0].NeedsCloserLook {
			t.Errorf("out-of-range shot modified or called generate: err=%v called=%v shot=%+v", err, called, desc.Shots[0])
		}
	})

	t.Run("null JSON response fails open", func(t *testing.T) {
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots:    []ShotDescription{{Index: 1, Description: "Keep me", NeedsCloserLook: true}},
		}
		var stats shotDescStats
		err := escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
			seq:          1,
			mode:         "flagged",
			makeShotClip: fakeShotClipMaker(nil),
			stats:        &stats,
			generate:     func([]*genai.Part) (string, error) { return "null", nil },
		})
		if err != nil || desc.Shots[0].Description != "Keep me" || stats.escalationErr.Load() != 1 || stats.escalated.Load() != 0 {
			t.Errorf("null response did not fail open: err=%v shot=%+v stats=%s", err, desc.Shots[0], &stats)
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
		err := escalateFlaggedShots(context.Background(), desc, segShots, shotEscalationOptions{
			seq:          1,
			mode:         "flagged",
			makeShotClip: fakeShotClipMaker(nil),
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
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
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

	t.Run("context cancellation returns ctx.Err and cleans up per-shot clip", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		desc := &SegmentShotDescriptions{
			Sequence: 1,
			Shots: []ShotDescription{
				{Index: 1, Description: "Prior 1", NearBlack: true, NeedsCloserLook: true},
				{Index: 2, Description: "Prior 2", NeedsCloserLook: true},
			},
		}
		var cleaned atomic.Int64
		calls := 0
		err := escalateFlaggedShots(ctx, desc, segShots, shotEscalationOptions{
			seq:          1,
			mode:         "flagged",
			makeShotClip: fakeShotClipMaker(&cleaned),
			generate: func([]*genai.Part) (string, error) {
				calls++
				cancel()
				return "", context.Canceled
			},
		})
		if !errors.Is(err, context.Canceled) || calls != 1 || cleaned.Load() != 1 || desc.Shots[1].Description != "Prior 2" {
			t.Errorf("err=%v calls=%d cleaned=%d s2=%+v; want Canceled, 1 call, 1 cleanup, s2 untouched", err, calls, cleaned.Load(), desc.Shots[1])
		}
	})
}

func TestDescribeSegmentShotsVideoPerShot(t *testing.T) {
	const clipURI = "gs://low-res/_derived/clips/sample.mp4/2.mp4"

	t.Run("sequential threads prior shot summary, sets TimeOriginMs=0, and shifts missed_transitions", func(t *testing.T) {
		shots := []Shot{
			{Index: 1, StartMs: 10000, EndMs: 11000},
			{Index: 2, StartMs: 11000, EndMs: 12000},
			{Index: 3, StartMs: 12000, EndMs: 13000},
		}
		utts := []Utterance{{StartMs: 11100, EndMs: 11900, Text: "Move now."}}
		longFirst := strings.Repeat("a", maxPriorShotRunes+50)
		var prompts []string
		var cleaned atomic.Int64
		desc, err := describeSegmentShotsVideoPerShot(context.Background(), shots, videoPerShotOptions{
			seq:           2,
			segmentScript: "A quiet hallway.",
			utts:          utts,
			fps:           5.0,
			concurrency:   1,
			makeShotClip:  fakeShotClipMaker(&cleaned),
			generate: func(parts []*genai.Part) (string, error) {
				idx := len(prompts) + 1
				prompts = append(prompts, parts[0].Text)
				vm := parts[1].VideoMetadata
				if vm == nil || vm.StartOffset != 0 || vm.EndOffset != 0 || vm.FPS == nil || *vm.FPS != 5.0 {
					t.Errorf("shot %d VideoMetadata = %+v, want zero offsets at 5.0 fps", idx, vm)
				}
				switch idx {
				case 1:
					// Model tries same_shot_as_previous=true on shot 1; Go must force false.
					return fmt.Sprintf(`{"index":9,"description":%q,"same_shot_as_previous":true}`, longFirst), nil
				case 2:
					// Shot 2 [11000, 12000] insets 80ms -> OriginMs=11080; offset_s=0.5 -> 11580ms / 11.58s.
					return `{"index":2,"description":"Same angle continues.","same_shot_as_previous":true,"missed_transitions":[{"offset_s":0.5,"type":"DISSOLVE"}]}`, nil
				default:
					return `{"index":3,"description":"Cut to exterior.","same_shot_as_previous":false}`, nil
				}
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cleaned.Load() != 3 {
			t.Errorf("cleaned = %d, want 3", cleaned.Load())
		}
		if desc == nil || desc.Sequence != 2 || desc.VocabVersion != model.ShotGrammarVocabVersion || desc.TimeOriginMs != 0 {
			t.Fatalf("desc header = %+v, want seq=2 TimeOriginMs=0", desc)
		}
		if len(desc.Shots) != 3 {
			t.Fatalf("len(desc.Shots) = %d, want 3", len(desc.Shots))
		}
		if desc.Shots[0].Index != 1 || desc.Shots[0].SameShotAsPrevious {
			t.Errorf("shot 1 = %+v, want index=1 same_shot_as_previous=false", desc.Shots[0])
		}
		if !desc.Shots[1].SameShotAsPrevious || len(desc.Shots[1].MissedTransitions) != 1 ||
			desc.Shots[1].MissedTransitions[0].MediaMs != 11580 || desc.Shots[1].MissedTransitions[0].OffsetS != 11.58 {
			t.Errorf("shot 2 = %+v", desc.Shots[1])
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

	t.Run("concurrent pool caps per-segment workers at 4, obeys job-wide videoSem, and forces same_shot_as_previous false", func(t *testing.T) {
		shots := make([]Shot, 10)
		for i := range shots {
			shots[i] = Shot{Index: i + 1, StartMs: int64(i) * 1000, EndMs: int64(i+1) * 1000}
		}
		videoSem := make(chan struct{}, 2) // tighter job-wide cap than per-segment concurrency
		var inFlight atomic.Int32
		var maxInFlight atomic.Int32
		var mu sync.Mutex
		var sawPrevPrompt bool
		desc, err := describeSegmentShotsVideoPerShot(context.Background(), shots, videoPerShotOptions{
			seq:           1,
			segmentScript: "Fast montage.",
			concurrency:   10, // must be clamped to maxDescribeConcurrency (4) and further bounded by videoSem (2)
			makeShotClip:  fakeShotClipMaker(nil),
			videoSem:      videoSem,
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
				if strings.Contains(parts[0].Text, "Previous shot") {
					mu.Lock()
					sawPrevPrompt = true
					mu.Unlock()
				}
				return `{"index":1,"description":"Frame.","same_shot_as_previous":true}`, nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if desc == nil || len(desc.Shots) != 10 || desc.TimeOriginMs != 0 {
			t.Fatalf("desc = %+v, want 10 shots with TimeOriginMs=0", desc)
		}
		if sawPrevPrompt {
			t.Error("concurrent mode must not include previous shot summary")
		}
		if maxInFlight.Load() > 2 || maxInFlight.Load() < 1 {
			t.Errorf("maxInFlight = %d, want in [1, 2] (bounded by videoSem)", maxInFlight.Load())
		}
		for i, sh := range desc.Shots {
			if sh.Index != i+1 || sh.SameShotAsPrevious {
				t.Errorf("shot[%d] = %+v, want index=%d same_shot_as_previous=false", i, sh, i+1)
			}
		}
	})

	t.Run("partial failure fails open, skips collapsed fallback intervals, and increments stats", func(t *testing.T) {
		shots := []Shot{
			{Index: 1, StartMs: 0, EndMs: 2000},     // 0.08-1.92 -> 0-2s (succeeds)
			{Index: 2, StartMs: 2000, EndMs: 4000},  // generate error
			{Index: 3, StartMs: 4000, EndMs: 6000},  // invalid JSON
			{Index: 4, StartMs: 10600, EndMs: 11200}, // collapses to 11-11s
			{Index: 5, StartMs: 20000, EndMs: 21000}, // out of range (maxEnd=15000)
			{Index: 6, StartMs: 6000, EndMs: 8000},   // succeeds, no prior summary
		}
		var stats shotDescStats
		var shot6Prompt string
		desc, err := describeSegmentShotsVideoPerShot(context.Background(), shots, videoPerShotOptions{
			seq:                 1,
			videoURI:            clipURI,
			videoMaxEndOffsetMs: 15000,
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
				case strings.Contains(p, "single shot 6"):
					shot6Prompt = p
					return `{"index":6,"description":"Sixth.","same_shot_as_previous":true}`, nil
				default:
					t.Errorf("unexpected prompt: %s", p)
					return "", nil
				}
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if desc == nil || len(desc.Shots) != 2 || desc.Shots[0].Index != 1 || desc.Shots[1].Index != 6 {
			t.Fatalf("desc = %+v, want shots 1 and 6", desc)
		}
		if strings.Contains(shot6Prompt, "Previous shot") || desc.Shots[1].SameShotAsPrevious {
			t.Errorf("shot 6 leaked prior summary or kept same_shot_as_previous: shot=%+v prompt=%s", desc.Shots[1], shot6Prompt)
		}
		if stats.shotErr.Load() != 3 || stats.collapsedInterval.Load() != 1 ||
			!strings.Contains(stats.String(), "3 shot errors") ||
			!strings.Contains(stats.String(), "1 collapsed intervals") {
			t.Errorf("stats = %s, want 3 shot errors and 1 collapsed interval", &stats)
		}
	})

	t.Run("context cancellation returns ctx.Err with nil desc in sequential and concurrent modes", func(t *testing.T) {
		shots := []Shot{
			{Index: 1, StartMs: 0, EndMs: 2000},
			{Index: 2, StartMs: 2000, EndMs: 4000},
			{Index: 3, StartMs: 4000, EndMs: 6000},
		}
		for _, conc := range []int{1, 3} {
			t.Run(fmt.Sprintf("concurrency=%d", conc), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				desc, err := describeSegmentShotsVideoPerShot(ctx, shots, videoPerShotOptions{
					seq:          1,
					concurrency:  conc,
					makeShotClip: fakeShotClipMaker(nil),
					generate: func([]*genai.Part) (string, error) {
						cancel()
						return `{"index":1,"description":"Partial"}`, nil
					},
				})
				if !errors.Is(err, context.Canceled) || desc != nil {
					t.Errorf("concurrency=%d: got (desc=%+v, err=%v), want (nil, Canceled)", conc, desc, err)
				}
			})
		}
	})

	t.Run("all shots failing returns nil without error", func(t *testing.T) {
		shots := []Shot{{Index: 1, StartMs: 0, EndMs: 2000}}
		var stats shotDescStats
		desc, err := describeSegmentShotsVideoPerShot(context.Background(), shots, videoPerShotOptions{
			seq:          1,
			makeShotClip: fakeShotClipMaker(nil),
			stats:        &stats,
			generate:     func([]*genai.Part) (string, error) { return "", errors.New("down") },
		})
		if err != nil || desc != nil || stats.shotErr.Load() != 1 {
			t.Errorf("desc=%+v err=%v stats=%s, want nil, nil, 1 shot error", desc, err, &stats)
		}
	})
}

func TestCutShotClipFixture(t *testing.T) {
	ffmpeg := fixtureFFmpeg(t)

	t.Run("audio+video sub-second shot cuts cleanly starting at keyframe PTS 0", func(t *testing.T) {
		src := makeFixture(t, ffmpeg, "25", 50, 4)
		dst := filepath.Join(t.TempDir(), "shot.mp4")
		if err := cutShotClip(context.Background(), src, dst, 1060, 1440); err != nil {
			t.Fatalf("cutShotClip: %v", err)
		}
		out, se, err := runFFCtx(context.Background(), ffprobePath(), clipProbeArgs, dst)
		if err != nil {
			t.Fatalf("ffprobe shot clip: %v: %s", err, se)
		}
		p, err := parseClipProbe(out)
		if err != nil {
			t.Fatalf("parseClipProbe: %v", err)
		}
		if err := p.check(); err != nil {
			t.Errorf("clipProbe.check: %v (%+v)", err, p)
		}
		if p.DurationMicros < 300_000 || p.DurationMicros > 500_000 {
			t.Errorf("DurationMicros = %d, want around 380000", p.DurationMicros)
		}
	})

	for _, tc := range []struct {
		name           string
		rate           string
		startMs, endMs int64
	}{
		{"video-only (no-audio) 25 fps shot cuts cleanly", "25", 1060, 1440},
		{"video-only (no-audio) 29.97 fps shot cuts cleanly", "30000/1001", 1034, 1440},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "silent.mp4")
			if out, err := exec.Command(ffmpeg, "-v", "error", "-y",
				"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=160x120:rate=%s:duration=3", tc.rate),
				"-c:v", "libx264", "-pix_fmt", "yuv420p", "-movflags", "+faststart", src).CombinedOutput(); err != nil {
				t.Fatalf("encode silent fixture (%s): %v: %s", tc.rate, err, out)
			}
			dst := filepath.Join(t.TempDir(), "shot_silent.mp4")
			if err := cutShotClip(context.Background(), src, dst, tc.startMs, tc.endMs); err != nil {
				t.Fatalf("cutShotClip(no-audio %s): %v", tc.rate, err)
			}
			out, se, err := runFFCtx(context.Background(), ffprobePath(), clipProbeArgs, dst)
			if err != nil {
				t.Fatalf("ffprobe silent shot clip (%s): %v: %s", tc.rate, err, se)
			}
			p, err := parseClipProbe(out)
			if err != nil {
				t.Fatalf("parseClipProbe(%s): %v", tc.rate, err)
			}
			if err := p.check(); err != nil {
				t.Errorf("clipProbe.check(no-audio %s): %v (%+v)", tc.rate, err, p)
			}
		})
	}
}
