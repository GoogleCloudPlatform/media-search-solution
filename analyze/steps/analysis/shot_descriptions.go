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

// Per-segment shot descriptions. The per-segment Gemini call asks for shot
// descriptions and MovieLabs Creative Vocabulary shot grammar alongside the
// segment script. Descriptions are stored as one JSON object per segment under
// _derived/shot_descriptions/<input_file>/<sequence>.json rather than in GCS
// custom object metadata, so long media with many shots never exceeds GCS
// metadata size limits.

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

// MissedTransition is a transition inside a shot that the detector missed.
// OffsetS is relative to the request's time origin; MediaMs is the absolute
// media timestamp computed from TimeOriginMs.
type MissedTransition struct {
	OffsetS float64 `json:"offset_s"`
	MediaMs int64   `json:"media_ms"`
	Type    string  `json:"type"`
	Note    string  `json:"note,omitempty"`
}

// ShotDescription is the model-generated description and shot grammar for one
// shot inside a segment.
type ShotDescription struct {
	Index              int                `json:"index"`
	Description        string             `json:"description"`
	ShotSize           string             `json:"shot_size,omitempty"`
	CameraAngle        string             `json:"camera_angle,omitempty"`
	CameraMovement     string             `json:"camera_movement,omitempty"`
	OnScreenText       string             `json:"on_screen_text,omitempty"`
	People             []string           `json:"people,omitempty"`
	InferredNames      []string           `json:"inferred_names,omitempty"`
	SameShotAsPrevious bool               `json:"same_shot_as_previous"`
	MissedTransitions  []MissedTransition `json:"missed_transitions,omitempty"`
}

// SegmentShotDescriptions is stored at
// _derived/shot_descriptions/<input_file>/<sequence>.json.
type SegmentShotDescriptions struct {
	Sequence     int               `json:"sequence"`
	VocabVersion string            `json:"vocab_version"`
	TimeOriginMs int64             `json:"time_origin_ms"`
	Shots        []ShotDescription `json:"shots"`
}

type compactSegment struct {
	Sequence int    `json:"sequence"`
	Start    string `json:"start"`
	End      string `json:"end"`
	Script   string `json:"script"`
}

type rawSegmentWithShots struct {
	Sequence int               `json:"sequence"`
	Start    string            `json:"start"`
	End      string            `json:"end"`
	Script   string            `json:"script"`
	Shots    []ShotDescription `json:"shots"`
}

// shotDescribeEnabled reports whether the analysis asks the per-segment model
// call to describe each detected shot: [shots] enabled and describe, with
// windowed segmentation.
func shotDescribeEnabled(c *cloud.Config) bool {
	return shotListEnabled(c) && c.Shots.Describe
}

// shotDescriptionsPrefix is the object prefix for a media file's per-segment
// shot description JSON files. It ends with a slash so it never matches
// another file's prefix.
func shotDescriptionsPrefix(cfg *common.BasicRunConfig) string {
	return common.DerivedPrefix + "shot_descriptions/" + cfg.InputFile + "/"
}

// shotDescriptionsObject is the derived GCS object path for one segment's shot
// descriptions (sequence is 1-based).
func shotDescriptionsObject(cfg *common.BasicRunConfig, sequence int) string {
	return shotDescriptionsPrefix(cfg) + strconv.Itoa(sequence) + ".json"
}

// shotDescStats counts per-segment shot-description outcomes. Safe for concurrent use.
type shotDescStats struct {
	described       atomic.Int64
	retried         atomic.Int64
	mismatch        atomic.Int64
	rejectedGrammar atomic.Int64
	writeErr        atomic.Int64
}

func (s *shotDescStats) incDescribed() {
	if s != nil {
		s.described.Add(1)
	}
}

func (s *shotDescStats) incRetried() {
	if s != nil {
		s.retried.Add(1)
	}
}

func (s *shotDescStats) incMismatch() {
	if s != nil {
		s.mismatch.Add(1)
	}
}

func (s *shotDescStats) addRejectedGrammar(n int) {
	if s != nil && n > 0 {
		s.rejectedGrammar.Add(int64(n))
	}
}

func (s *shotDescStats) incWriteErr() {
	if s != nil {
		s.writeErr.Add(1)
	}
}

func (s *shotDescStats) String() string {
	return fmt.Sprintf("%d described, %d retried, %d mismatched (dropped), %d grammar values rejected, %d write errors",
		s.described.Load(), s.retried.Load(), s.mismatch.Load(), s.rejectedGrammar.Load(), s.writeErr.Load())
}

// loadSegmentShots reads _derived/shots/<input_file>.json and maps each segment
// by its 1-based sequence number. On error or missing object, it logs a warning
// and returns nil so segment processing continues without shots.
func loadSegmentShots(cfg *common.BasicRunConfig) map[int]*SegmentShots {
	var list ShotList
	if err := readDerived(cfg, derivedObject("shots", cfg), &list); err != nil {
		log.Printf("Warning: could not read shot list for %s: %v", cfg.InputFile, err)
		return nil
	}
	bySeq := make(map[int]*SegmentShots, len(list.Segments))
	for i := range list.Segments {
		bySeq[list.Segments[i].Sequence] = &list.Segments[i]
	}
	return bySeq
}

// formatShotListPromptBlock renders the segment's shot list and instructions
// for appending to the segment prompt. Times are in seconds relative to
// originMs (the request's TimeOriginMs: the clip keyframe when clipped, or the
// segment start when using the whole file), clamped at >= 0 for rounding slack.
func formatShotListPromptBlock(shots []Shot, originMs int64) string {
	if len(shots) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nA shot detector split this segment into the %d shots below (times in seconds relative to the start of the provided media):\n", len(shots))
	for _, sh := range shots {
		startMs := max(modelTimeMs(originMs, sh.StartMs), 0)
		endMs := max(modelTimeMs(originMs, sh.EndMs), startMs)
		fmt.Fprintf(&b, "shot %d: %.2f-%.2f s\n", sh.Index, float64(startMs)/1000, float64(endMs)/1000)
	}
	fmt.Fprintf(&b, "\nIn addition to sequence, start, end, and script, populate `shots` with EXACTLY %d entries in order (indices 1 through %d, one per listed shot):\n", len(shots), len(shots))
	b.WriteString("- index: the shot's integer number from the list above.\n")
	b.WriteString("- description: one or two concise sentences on what is on screen and heard in that shot only (who is visible, what they do, where). Be concrete and visual (objects, actions, setting) so the shot can be found by search. Keep each description compact.\n")
	b.WriteString("- people: the people visible in that shot. Strict names rule: use a name ONLY if it is shown on screen or spoken in the audio of this shot; otherwise describe them by role and appearance (for example, \"a woman in a coat\"). Apply the same rule to `description` inside `shots`, even when the media summary or cast list provides names.\n")
	b.WriteString("- shot_size, camera_angle, camera_movement: choose from the schema's allowed MovieLabs Creative Vocabulary values, or null if none fits.\n")
	b.WriteString("- on_screen_text: any text visible in the frame, verbatim, or an empty string.\n")
	b.WriteString("- inferred_names: names known from background knowledge, the summary, or cast context (cast, character, narrator, place) that are NOT shown on screen or spoken in this shot. Never put them in `description` or `people`.\n")
	b.WriteString("- same_shot_as_previous: true if there is no real transition between this shot and the previous one (the detector split one continuous shot); always false for shot 1.\n")
	b.WriteString("- missed_transitions: any cut, dissolve, fade, or wipe INSIDE the shot that the detector missed, with `offset_s` in seconds relative to the start of the provided media (the same time origin as the shot list above), `type` (CUT, DISSOLVE, FADE, WIPE, or OTHER), and optional `note`; empty array if none.\n")
	b.WriteString("Ground each shot in the frames and audio of that shot only. Dialogue can be off-screen: do not assume the person on screen is speaking unless you see it.\n")
	return b.String()
}

func shotMismatchRetryNote(expected int, reason error) string {
	return fmt.Sprintf("\n\nNote: your previous response did not match the requested shot list (%v). Return a `shots` array with exactly %d entries covering indices 1..%d with no gaps or duplicates.\n", reason, expected, expected)
}

// stripShotsToSegmentJSON extracts only {sequence, start, end, script} from a
// segment extractor response so GCS custom metadata stays compact and matches
// the segment-only schema.
func stripShotsToSegmentJSON(raw string) (string, error) {
	var seg compactSegment
	if err := json.Unmarshal([]byte(raw), &seg); err != nil {
		return "", err
	}
	b, err := json.Marshal(seg)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// parseAndValidateSegmentWithShots parses the model's segment-with-shots JSON,
// verifies that `shots` contains exactly expectedCount entries covering
// indices 1..expectedCount with no gaps or duplicates, sorts them by Index,
// clears any non-empty grammar value outside the MovieLabs Creative Vocabulary
// (returning the count rejected), and populates MediaMs on missed transitions.
func parseAndValidateSegmentWithShots(raw string, seq, expectedCount int, originMs int64) (*SegmentShotDescriptions, int, error) {
	var parsed rawSegmentWithShots
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, 0, err
	}
	if expectedCount <= 0 {
		return nil, 0, fmt.Errorf("expected positive shot count, got %d", expectedCount)
	}
	if len(parsed.Shots) != expectedCount {
		return nil, 0, fmt.Errorf("got %d shots, want %d", len(parsed.Shots), expectedCount)
	}
	seen := make([]bool, expectedCount+1)
	for _, sh := range parsed.Shots {
		if sh.Index < 1 || sh.Index > expectedCount {
			return nil, 0, fmt.Errorf("shot index %d out of range 1..%d", sh.Index, expectedCount)
		}
		if seen[sh.Index] {
			return nil, 0, fmt.Errorf("duplicate shot index %d", sh.Index)
		}
		seen[sh.Index] = true
	}
	sort.Slice(parsed.Shots, func(i, j int) bool { return parsed.Shots[i].Index < parsed.Shots[j].Index })

	rejected := 0
	for i := range parsed.Shots {
		sh := &parsed.Shots[i]
		if sh.ShotSize != "" && !model.IsValidShotSize(sh.ShotSize) {
			sh.ShotSize = ""
			rejected++
		}
		if sh.CameraAngle != "" && !model.IsValidCameraAngle(sh.CameraAngle) {
			sh.CameraAngle = ""
			rejected++
		}
		if sh.CameraMovement != "" && !model.IsValidCameraMovement(sh.CameraMovement) {
			sh.CameraMovement = ""
			rejected++
		}
		for j := range sh.MissedTransitions {
			offsetMs := int64(math.Round(sh.MissedTransitions[j].OffsetS * 1000))
			sh.MissedTransitions[j].MediaMs = mediaTimeMs(originMs, offsetMs)
		}
	}

	return &SegmentShotDescriptions{
		Sequence:     seq,
		VocabVersion: model.ShotGrammarVocabVersion,
		TimeOriginMs: originMs,
		Shots:        parsed.Shots,
	}, rejected, nil
}

// generateSegmentWithShots calls generate to produce a segment summary plus
// shot descriptions, retrying once on invalid JSON or a shot-count or index
// mismatch. If the retry after invalid JSON also fails, the error is returned.
// On a second mismatch (or if the retry itself fails after a valid initial
// segment response), it logs a warning, increments stats.mismatch, and returns
// the compact {sequence, start, end, script} JSON with a nil description so the
// segment itself never fails because of shots.
func generateSegmentWithShots(
	seq int,
	basePrompt string,
	segShots *SegmentShots,
	originMs int64,
	stats *shotDescStats,
	generate func(string) (string, error),
) (string, *SegmentShotDescriptions, error) {
	expected := len(segShots.Shots)
	raw, err := generate(basePrompt)
	if err != nil {
		return "", nil, err
	}
	retried := false
	compact, err := stripShotsToSegmentJSON(raw)
	if err != nil {
		log.Printf("Warning: segment %d returned invalid JSON (%v); retrying once", seq, err)
		stats.incRetried()
		retried = true
		raw, err = generate(basePrompt)
		if err != nil {
			return "", nil, err
		}
		compact, err = stripShotsToSegmentJSON(raw)
		if err != nil {
			return "", nil, fmt.Errorf("parse segment %d response: %w", seq, err)
		}
	}
	desc, rejected, valErr := parseAndValidateSegmentWithShots(raw, seq, expected, originMs)
	if valErr == nil {
		stats.addRejectedGrammar(rejected)
		return compact, desc, nil
	}
	if retried {
		log.Printf("Warning: segment %d shot-description mismatch after retry (%v); keeping segment without shots", seq, valErr)
		stats.incMismatch()
		return compact, nil, nil
	}

	stats.incRetried()
	retryPrompt := basePrompt + shotMismatchRetryNote(expected, valErr)
	raw2, err2 := generate(retryPrompt)
	if err2 != nil {
		log.Printf("Warning: segment %d shot-description retry failed (%v); keeping segment without shots", seq, err2)
		stats.incMismatch()
		return compact, nil, nil
	}
	compact2, err2 := stripShotsToSegmentJSON(raw2)
	if err2 != nil {
		log.Printf("Warning: segment %d shot-description retry returned invalid JSON (%v); keeping segment without shots", seq, err2)
		stats.incMismatch()
		return compact, nil, nil
	}
	desc2, rejected2, valErr2 := parseAndValidateSegmentWithShots(raw2, seq, expected, originMs)
	if valErr2 != nil {
		log.Printf("Warning: segment %d shot-description mismatch after retry (%v); keeping segment without shots", seq, valErr2)
		stats.incMismatch()
		return compact2, nil, nil
	}
	stats.addRejectedGrammar(rejected2)
	return compact2, desc2, nil
}

// saveSegmentShotDescriptions invokes write when desc is non-nil and records
// the outcome in stats. Write failures are logged without failing the segment.
func saveSegmentShotDescriptions(seq int, desc *SegmentShotDescriptions, stats *shotDescStats, write func(*SegmentShotDescriptions) error) {
	if desc == nil {
		return
	}
	if err := write(desc); err != nil {
		log.Printf("Warning: could not write shot descriptions for segment %d: %v", seq, err)
		stats.incWriteErr()
		return
	}
	stats.incDescribed()
}

// mergeSegmentShots combines authoritative timing and transitions from
// structShots with narrative and shot-grammar fields from desc, matched by
// 1-based Index. Returns nil unless both cover 1..n exactly with n > 0 and no
// gaps or duplicates.
func mergeSegmentShots(structShots []Shot, desc *SegmentShotDescriptions) []*model.Shot {
	n := len(structShots)
	if n == 0 || desc == nil || len(desc.Shots) != n {
		return nil
	}
	structByIdx := make(map[int]Shot, n)
	for _, s := range structShots {
		if s.Index < 1 || s.Index > n {
			return nil
		}
		if _, dup := structByIdx[s.Index]; dup {
			return nil
		}
		structByIdx[s.Index] = s
	}
	descByIdx := make(map[int]ShotDescription, n)
	for _, d := range desc.Shots {
		if d.Index < 1 || d.Index > n {
			return nil
		}
		if _, dup := descByIdx[d.Index]; dup {
			return nil
		}
		descByIdx[d.Index] = d
	}
	out := make([]*model.Shot, n)
	for i := 1; i <= n; i++ {
		s := structByIdx[i]
		d := descByIdx[i]
		out[i-1] = &model.Shot{
			Index:               s.Index,
			StartMs:             s.StartMs,
			EndMs:               s.EndMs,
			TransitionIn:        s.TransitionIn,
			TransitionOut:       s.TransitionOut,
			TransitionInReason:  s.TransitionInReason,
			TransitionOutReason: s.TransitionOutReason,
			Description:         d.Description,
			ShotSize:            d.ShotSize,
			CameraAngle:         d.CameraAngle,
			CameraMovement:      d.CameraMovement,
			OnScreenText:        d.OnScreenText,
			People:              slices.Clone(d.People),
			InferredNames:       slices.Clone(d.InferredNames),
		}
	}
	return out
}

// applySegmentShots attaches merged shots to each segment that has both a shot
// list entry and a matching description document. It returns the vocabulary
// version to record on model.Media (non-empty only when at least one segment
// receives shots).
func applySegmentShots(
	segments []*model.Segment,
	shotsBySeq map[int]*SegmentShots,
	loadDesc func(seq int) (*SegmentShotDescriptions, error),
) string {
	if len(shotsBySeq) == 0 {
		return ""
	}
	var vocab string
	for _, seg := range segments {
		segShots := shotsBySeq[seg.SequenceNumber]
		if segShots == nil || len(segShots.Shots) == 0 {
			continue
		}
		desc, err := loadDesc(seg.SequenceNumber)
		if err != nil || desc == nil {
			continue
		}
		merged := mergeSegmentShots(segShots.Shots, desc)
		if len(merged) == 0 {
			continue
		}
		seg.Shots = merged
		if vocab == "" {
			if desc.VocabVersion != "" {
				vocab = desc.VocabVersion
			} else {
				vocab = model.ShotGrammarVocabVersion
			}
		}
	}
	return vocab
}
