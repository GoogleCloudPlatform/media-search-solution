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
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/genai"
)

const (
	describeModeFrames       = "frames"
	describeModeVideo        = "video"
	describeModeVideoPerShot = "video_per_shot"

	describeEscalationOff     = "off"
	describeEscalationFlagged = "flagged"

	defaultDescribeChunkSize = 10
	maxChunkScriptRunes      = 6000
	maxShotSpokenRunes       = 240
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
	NeedsCloserLook    bool               `json:"needs_closer_look,omitempty"`
	NearBlack          bool               `json:"near_black,omitempty"`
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

type rawShotChunk struct {
	Shots []ShotDescription `json:"shots"`
}

// shotDescribeEnabled reports whether the analysis asks the per-segment model
// call to describe each detected shot: [shots] enabled and describe, with
// windowed segmentation.
func shotDescribeEnabled(c *cloud.Config) bool {
	return shotListEnabled(c) && c.Shots.Describe
}

// singleShotClipsEnabled reports whether the current shot-description settings
// can create temporary per-shot clips under _derived/clips/<file>/ (flagged
// escalation in frames mode, or experimental video_per_shot mode).
func singleShotClipsEnabled(c *cloud.Config) bool {
	if !shotDescribeEnabled(c) {
		return false
	}
	mode, err := normalizeDescribeMode(c.Shots.DescribeMode)
	if err != nil {
		return false
	}
	if mode == describeModeVideoPerShot {
		return true
	}
	esc, err := normalizeDescribeEscalation(c.Shots.DescribeEscalation)
	return err == nil && mode == describeModeFrames && esc == describeEscalationFlagged
}

func normalizeDescribeMode(mode string) (string, error) {
	if mode == "" {
		return describeModeFrames, nil
	}
	switch mode {
	case describeModeFrames, describeModeVideo, describeModeVideoPerShot:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid shots.describe_mode %q: must be %q, %q, or %q",
			mode, describeModeFrames, describeModeVideo, describeModeVideoPerShot)
	}
}

func normalizeDescribeEscalation(mode string) (string, error) {
	if mode == "" {
		return describeEscalationOff, nil
	}
	switch mode {
	case describeEscalationOff, describeEscalationFlagged:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid shots.describe_escalation %q: must be %q or %q",
			mode, describeEscalationOff, describeEscalationFlagged)
	}
}

type resolvedShotDescribeConfig struct {
	mode            string
	framesMode      string
	escalation      string
	mediaResolution genai.MediaResolution
	thinkingLevel   genai.ThinkingLevel
}

func validateShotDescribeConfig(shotsCfg cloud.Shots) (resolvedShotDescribeConfig, error) {
	mode, err := normalizeDescribeMode(shotsCfg.DescribeMode)
	if err != nil {
		return resolvedShotDescribeConfig{}, err
	}
	framesMode, err := normalizeDescribeFrames(shotsCfg.DescribeFrames)
	if err != nil {
		return resolvedShotDescribeConfig{}, err
	}
	escalation, err := normalizeDescribeEscalation(shotsCfg.DescribeEscalation)
	if err != nil {
		return resolvedShotDescribeConfig{}, err
	}
	mediaRes, err := resolveDescribeMediaResolution(shotsCfg.DescribeMediaResolution)
	if err != nil {
		return resolvedShotDescribeConfig{}, err
	}
	thinkingLevel, err := resolveDescribeThinkingLevel(shotsCfg.DescribeThinkingLevel)
	if err != nil {
		return resolvedShotDescribeConfig{}, err
	}
	return resolvedShotDescribeConfig{
		mode:            mode,
		framesMode:      framesMode,
		escalation:      escalation,
		mediaResolution: mediaRes,
		thinkingLevel:   thinkingLevel,
	}, nil
}

func resolveDescribeMediaResolution(v string) (genai.MediaResolution, error) {
	switch v {
	case "", "low":
		return genai.MediaResolutionLow, nil
	case "medium":
		return genai.MediaResolutionMedium, nil
	case "high":
		return genai.MediaResolutionHigh, nil
	default:
		return "", fmt.Errorf("invalid shots.describe_media_resolution %q: must be \"low\", \"medium\", or \"high\"", v)
	}
}

func resolveDescribeThinkingLevel(v string) (genai.ThinkingLevel, error) {
	switch v {
	case "", "low":
		return genai.ThinkingLevelLow, nil
	case "medium":
		return genai.ThinkingLevelMedium, nil
	case "high":
		return genai.ThinkingLevelHigh, nil
	case "default":
		return "", nil
	default:
		return "", fmt.Errorf("invalid shots.describe_thinking_level %q: must be \"low\", \"medium\", \"high\", or \"default\"", v)
	}
}

func describeChunkSize(n int) int {
	if n <= 0 {
		return defaultDescribeChunkSize
	}
	return n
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
	described         atomic.Int64
	retried           atomic.Int64
	mismatch          atomic.Int64
	rejectedGrammar   atomic.Int64
	writeErr          atomic.Int64
	escalated         atomic.Int64
	escalationErr     atomic.Int64
	shotErr           atomic.Int64
	collapsedInterval atomic.Int64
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

func (s *shotDescStats) incEscalated() {
	if s != nil {
		s.escalated.Add(1)
	}
}

func (s *shotDescStats) incEscalationErr() {
	if s != nil {
		s.escalationErr.Add(1)
	}
}

func (s *shotDescStats) incShotErr() {
	if s != nil {
		s.shotErr.Add(1)
	}
}

func (s *shotDescStats) incCollapsedInterval() {
	if s != nil {
		s.collapsedInterval.Add(1)
	}
}

func (s *shotDescStats) String() string {
	out := fmt.Sprintf("%d described, %d retried, %d mismatched (dropped), %d grammar values rejected, %d write errors, %d escalated, %d escalation errors",
		s.described.Load(), s.retried.Load(), s.mismatch.Load(), s.rejectedGrammar.Load(), s.writeErr.Load(), s.escalated.Load(), s.escalationErr.Load())
	if n := s.shotErr.Load(); n > 0 {
		out += fmt.Sprintf(", %d shot errors", n)
	}
	if n := s.collapsedInterval.Load(); n > 0 {
		out += fmt.Sprintf(", %d collapsed intervals", n)
	}
	return out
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
	b.WriteString("- inferred_names: names from the supplied context (media summary, transcript, cast list, or credits) that are NOT shown on screen or spoken in this shot. Do not guess or identify people from appearance or outside background knowledge. Never put them in `description` or `people`.\n")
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

	rejected := sanitizeShotDescriptions(parsed.Shots, originMs)

	return &SegmentShotDescriptions{
		Sequence:     seq,
		VocabVersion: model.ShotGrammarVocabVersion,
		TimeOriginMs: originMs,
		Shots:        parsed.Shots,
	}, rejected, nil
}

// sanitizeShotDescriptions clears out-of-vocabulary MovieLabs grammar values
// across shots and populates MediaMs on missed transitions relative to originMs.
func sanitizeShotDescriptions(shots []ShotDescription, originMs int64) int {
	rejected := 0
	for i := range shots {
		rejected += sanitizeShotDescription(&shots[i], originMs)
	}
	return rejected
}

func sanitizeShotDescription(sh *ShotDescription, originMs int64) int {
	rejected := 0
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
	return rejected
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

type shotDescribeOptions struct {
	seq           int
	startLabel    string
	endLabel      string
	originMs      int64
	segmentScript string
	utts          []Utterance
	mediaPath     string
	framesMode    string
	chunkSize     int
	maxFrames     int
	extractFrame  frameExtractor
	stats         *shotDescStats
	generate      func([]*genai.Part) (string, error)
}

type segmentShotModeConfig struct {
	seq                 int
	startLabel          string
	endLabel            string
	originMs            int64
	videoURI            string
	videoOriginMs       int64
	videoMaxEndOffsetMs int64
	basePrompt          string
	segShots            *SegmentShots
	utts                []Utterance
	shotsCfg            cloud.Shots
	stats               *shotDescStats
	makeShotClip        shotClipMaker
	videoSem            chan struct{}
	generateVideo       func(prompt string, withShotsSchema bool) (string, error)
	resolveMediaPath    func() (string, error)
	extractFrame        frameExtractor
	generateChunk       func(parts []*genai.Part) (string, error)
	generateSingleShot  func(parts []*genai.Part) (string, error)
}

// runSegmentShotDescription dispatches shot description generation according to
// shots.describe_mode ("frames" by default, "video" for the legacy single-call
// prompt, or "video_per_shot" for one short video+audio call per shot).
func runSegmentShotDescription(ctx context.Context, cfg segmentShotModeConfig) (string, *SegmentShotDescriptions, error) {
	resolved, err := validateShotDescribeConfig(cfg.shotsCfg)
	if err != nil {
		return "", nil, err
	}
	if resolved.mode == describeModeVideo {
		promptWithShots := cfg.basePrompt + formatShotListPromptBlock(cfg.segShots.Shots, cfg.originMs)
		return generateSegmentWithShots(cfg.seq, promptWithShots, cfg.segShots, cfg.originMs, cfg.stats, func(p string) (string, error) {
			return cfg.generateVideo(p, true)
		})
	}

	// Pass 1: compact segment summary without the shot list, retrying once on
	// invalid JSON to match video mode and chunked Pass 2.
	compact, err := cfg.generateVideo(cfg.basePrompt, false)
	if err != nil {
		return "", nil, err
	}
	var seg compactSegment
	if jerr := json.Unmarshal([]byte(compact), &seg); jerr != nil {
		log.Printf("Warning: segment %d returned invalid JSON (%v); retrying once", cfg.seq, jerr)
		cfg.stats.incRetried()
		compact, err = cfg.generateVideo(cfg.basePrompt, false)
		if err != nil {
			return "", nil, err
		}
		seg = compactSegment{}
		if jerr2 := json.Unmarshal([]byte(compact), &seg); jerr2 != nil {
			return "", nil, fmt.Errorf("parse segment %d response: %w", cfg.seq, jerr2)
		}
	}
	if resolved.mode == describeModeVideoPerShot {
		desc, err := describeSegmentShotsVideoPerShot(ctx, cfg.segShots.Shots, videoPerShotOptions{
			seq:                 cfg.seq,
			videoURI:            cfg.videoURI,
			videoOriginMs:       cfg.videoOriginMs,
			videoMaxEndOffsetMs: cfg.videoMaxEndOffsetMs,
			segmentScript:       seg.Script,
			utts:                cfg.utts,
			fps:                 cfg.shotsCfg.DescribeVideoFPS,
			concurrency:         cfg.shotsCfg.DescribeConcurrency,
			makeShotClip:        cfg.makeShotClip,
			videoSem:            cfg.videoSem,
			stats:               cfg.stats,
			generate:            cfg.generateSingleShot,
		})
		if err != nil {
			return "", nil, err
		}
		return compact, desc, nil
	}
	localPath, err := cfg.resolveMediaPath()
	if err != nil {
		log.Printf("Warning: segment %d: could not resolve local media path for frame-anchored shot descriptions: %v; keeping segment without shots", cfg.seq, err)
		return compact, nil, nil
	}

	// Pass 2: frame-anchored chunked shot descriptions. Shot headers state
	// absolute media times, so originMs is 0 (matching MissedTransition.MediaMs).
	desc, err := describeSegmentShots(ctx, cfg.segShots.Shots, shotDescribeOptions{
		seq:           cfg.seq,
		startLabel:    cfg.startLabel,
		endLabel:      cfg.endLabel,
		originMs:      0,
		segmentScript: seg.Script,
		utts:          cfg.utts,
		mediaPath:     localPath,
		framesMode:    resolved.framesMode,
		chunkSize:     cfg.shotsCfg.DescribeChunkSize,
		maxFrames:     cfg.shotsCfg.DescribeMaxFrames,
		extractFrame:  cfg.extractFrame,
		stats:         cfg.stats,
		generate:      cfg.generateChunk,
	})
	if err != nil {
		return "", nil, err
	}
	return compact, desc, nil
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i] + "..."
		}
		n++
	}
	return s
}

func formatIndexList(indices []int) string {
	if len(indices) == 0 {
		return ""
	}
	if len(indices) == 1 {
		return strconv.Itoa(indices[0])
	}
	contiguous := true
	for i := 1; i < len(indices); i++ {
		if indices[i] != indices[i-1]+1 {
			contiguous = false
			break
		}
	}
	if contiguous {
		return fmt.Sprintf("%d..%d", indices[0], indices[len(indices)-1])
	}
	parts := make([]string, len(indices))
	for i, idx := range indices {
		parts[i] = strconv.Itoa(idx)
	}
	return strings.Join(parts, ", ")
}

func frameLabels(n int) []string {
	switch n {
	case 0:
		return nil
	case 1:
		return []string{"[MID]"}
	case 2:
		return []string{"[IN]", "[OUT]"}
	case 3:
		return []string{"[IN]", "[MID]", "[OUT]"}
	default:
		labels := make([]string, n)
		for i := range n {
			labels[i] = fmt.Sprintf("[%d/%d]", i+1, n)
		}
		return labels
	}
}

// shotSpokenExcerpt returns transcript utterances whose midpoint falls inside
// [startMs, endMs), capped at maxShotSpokenRunes, as prompt context for
// frame-anchored shot descriptions. Matching on midpoints rather than full
// overlap avoids repeating a long utterance across every rapid cut and
// attributing spoken names to shots where they were not said; exact word-level
// per-shot dialogue is handled separately downstream.
func shotSpokenExcerpt(utts []Utterance, startMs, endMs int64) string {
	if len(utts) == 0 || endMs <= startMs {
		return ""
	}
	var parts []string
	for _, u := range utts {
		text := strings.TrimSpace(u.Text)
		if text == "" {
			continue
		}
		mid := (u.StartMs + u.EndMs) / 2
		if mid >= startMs && mid < endMs {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return truncateRunes(strings.Join(parts, " "), maxShotSpokenRunes)
}

func formatShotChunkPreamble(chunk []Shot, opts shotDescribeOptions) string {
	expected := make([]int, len(chunk))
	for i, sh := range chunk {
		expected[i] = sh.Index
	}
	idxList := formatIndexList(expected)
	var b strings.Builder
	fmt.Fprintf(&b, "Describe the %d shots below from segment %d", len(chunk), opts.seq)
	if opts.startLabel != "" || opts.endLabel != "" {
		fmt.Fprintf(&b, " (%s-%s)", opts.startLabel, opts.endLabel)
	}
	b.WriteString(". Shot timestamps are absolute media times in seconds.\n")
	if script := strings.TrimSpace(opts.segmentScript); script != "" {
		b.WriteString("\nSegment script (context for narrative continuity and off-screen audio/SFX only; do not invent visuals not shown in each shot's frames):\n")
		b.WriteString(truncateRunes(script, maxChunkScriptRunes))
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\nReturn JSON with `shots` containing EXACTLY %d entries in order matching the exact `index` values %s (no gaps, duplicates, or extra entries):\n", len(chunk), idxList)
	b.WriteString("- Each shot is anchored by the labeled still frame(s) immediately following its `Shot <index>` header. Describe only what is shown in that shot's frames (plus any matching spoken excerpt); never shift or borrow visuals from neighboring shots.\n")
	b.WriteString("- index: the exact integer shot index from the header.\n")
	b.WriteString("- description: one or two concise, concrete visual sentences (objects, actions, setting, visible people) plus relevant off-screen audio/SFX from context if applicable.\n")
	b.WriteString("- people: visible people in that shot. Strict names rule: use a proper name (person, character, creature, or franchise) ONLY if shown on screen or spoken in that shot; otherwise describe visually by role, kind, and appearance (e.g. \"a giant reptilian monster\"). Keep inferred names in `inferred_names` only, never in `description` or `people`.\n")
	b.WriteString("- shot_size, camera_angle, camera_movement: choose from the schema's allowed MovieLabs Creative Vocabulary values, or null if none fits (infer camera movement conservatively from frame progression).\n")
	b.WriteString("- on_screen_text: verbatim text visible in the shot's frames, or an empty string.\n")
	b.WriteString("- inferred_names: names from the supplied context (segment script, transcript, cast list, or credits) that are NOT shown on screen or spoken in this shot. Do not guess or identify people from appearance or outside background knowledge. Never put them in `description` or `people`.\n")
	b.WriteString("- same_shot_as_previous: true if this shot continues the previous shot without a real cut (detector over-split); always false for shot 1.\n")
	b.WriteString("- missed_transitions: any cut, dissolve, fade, or wipe evident INSIDE the shot, with `offset_s` in seconds (media time matching the shot headers), `type` (CUT, DISSOLVE, FADE, WIPE, or OTHER), and optional `note`; empty array if none.\n")
	b.WriteString("- needs_closer_look: set to true ONLY when all extracted frames are too blurry, dark, or ambiguous, no frame could be extracted, or tiny on-screen text is unreadable; otherwise false.\n")
	return b.String()
}

// buildShotChunkParts constructs the interleaved multimodal parts for one chunk
// of shots, returning the parts slice, the set of shot indices whose extracted
// frames are all near-black, and the expected shot indices in chunk order.
// Returns ctx.Err() if ctx is cancelled before extraction completes.
func buildShotChunkParts(ctx context.Context, chunk []Shot, opts shotDescribeOptions) ([]*genai.Part, map[int]bool, []int, error) {
	extract := opts.extractFrame
	if extract == nil {
		extract = extractFrameJPEG
	}
	framesMode := opts.framesMode
	if framesMode == "" {
		framesMode = describeFramesAdaptive
	}
	maxFrames := opts.maxFrames
	if maxFrames <= 0 {
		maxFrames = defaultDescribeMaxFrames
	}

	parts := make([]*genai.Part, 0, 1+len(chunk)*7)
	parts = append(parts, genai.NewPartFromText(formatShotChunkPreamble(chunk, opts)))
	nearBlack := make(map[int]bool)
	expected := make([]int, len(chunk))
	for i, sh := range chunk {
		expected[i] = sh.Index
	}

	type labeledFrame struct {
		label string
		data  []byte
	}
	for _, sh := range chunk {
		if ctx != nil && ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		tsList := adaptiveFrameTimestampsMs(sh.StartMs, sh.EndMs, framesMode, maxFrames)
		labels := frameLabels(len(tsList))
		extracted := make([]labeledFrame, 0, len(tsList))
		for j, ts := range tsList {
			if ctx != nil && ctx.Err() != nil {
				return nil, nil, nil, ctx.Err()
			}
			data, err := extract(ctx, opts.mediaPath, ts)
			if err != nil {
				if ctx != nil && ctx.Err() != nil {
					return nil, nil, nil, ctx.Err()
				}
				log.Printf("Warning: segment %d shot %d: extract frame at %d ms failed: %v; skipping frame", opts.seq, sh.Index, ts, err)
				continue
			}
			if len(data) == 0 {
				log.Printf("Warning: segment %d shot %d: extract frame at %d ms returned empty JPEG; skipping frame", opts.seq, sh.Index, ts)
				continue
			}
			extracted = append(extracted, labeledFrame{label: labels[j], data: data})
		}

		allNearBlack := len(extracted) > 0
		for _, f := range extracted {
			if !isNearBlackJPEG(f.data) {
				allNearBlack = false
				break
			}
		}
		if allNearBlack {
			nearBlack[sh.Index] = true
		}

		startS := float64(sh.StartMs) / 1000.0
		endS := float64(sh.EndMs) / 1000.0
		durS := float64(max(0, sh.EndMs-sh.StartMs)) / 1000.0
		var hdr strings.Builder
		fmt.Fprintf(&hdr, "Shot %d (%.2f-%.2f s, %.2f s)", sh.Index, startS, endS, durS)
		if allNearBlack {
			hdr.WriteString(" [NEAR-BLACK]")
		}
		if len(extracted) == 0 {
			hdr.WriteString(" (no frame extracted; set needs_closer_look=true)")
		}
		if spoken := shotSpokenExcerpt(opts.utts, sh.StartMs, sh.EndMs); spoken != "" {
			fmt.Fprintf(&hdr, " | spoken: %q", spoken)
		}
		parts = append(parts, genai.NewPartFromText(hdr.String()))
		for _, f := range extracted {
			parts = append(parts,
				genai.NewPartFromText(f.label),
				genai.NewPartFromBytes(f.data, "image/jpeg"),
			)
		}
	}
	return parts, nearBlack, expected, nil
}

func validateShotChunk(shots []ShotDescription, expectedIndices []int, originMs int64) ([]ShotDescription, int, error) {
	if len(expectedIndices) == 0 {
		return nil, 0, fmt.Errorf("expected non-empty shot index list")
	}
	want := make(map[int]struct{}, len(expectedIndices))
	for _, idx := range expectedIndices {
		if _, dup := want[idx]; dup {
			return nil, 0, fmt.Errorf("duplicate expected shot index %d", idx)
		}
		want[idx] = struct{}{}
	}
	if len(shots) != len(expectedIndices) {
		return nil, 0, fmt.Errorf("got %d shots, want %d", len(shots), len(expectedIndices))
	}
	seen := make(map[int]struct{}, len(expectedIndices))
	for _, sh := range shots {
		if _, ok := want[sh.Index]; !ok {
			return nil, 0, fmt.Errorf("unexpected shot index %d (want %s)", sh.Index, formatIndexList(expectedIndices))
		}
		if _, dup := seen[sh.Index]; dup {
			return nil, 0, fmt.Errorf("duplicate shot index %d", sh.Index)
		}
		seen[sh.Index] = struct{}{}
	}
	out := slices.Clone(shots)
	sort.Slice(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	rejected := sanitizeShotDescriptions(out, originMs)
	return out, rejected, nil
}

// parseAndValidateShotChunk parses a chunked shot-description JSON object,
// checks that `shots` matches expectedIndices with no gaps or duplicates, sorts
// by Index, clears invalid MovieLabs grammar values, and computes MediaMs on
// missed transitions relative to originMs.
func parseAndValidateShotChunk(raw string, expectedIndices []int, originMs int64) ([]ShotDescription, int, error) {
	var parsed rawShotChunk
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, 0, err
	}
	return validateShotChunk(parsed.Shots, expectedIndices, originMs)
}

func shotChunkMismatchRetryNote(expected []int, reason error) string {
	return fmt.Sprintf("\nNote: your previous response did not match the requested shot list (%v). Return a `shots` array with exactly %d entries covering exact indices %s with no gaps or duplicates.\n",
		reason, len(expected), formatIndexList(expected))
}

// describeSegmentShots describes a segment's shots in frame-anchored chunks.
// Each chunk is retried at most once (on malformed JSON with the original parts,
// or on index/count mismatch with an appended retry note). If a chunk still
// fails, only that chunk is dropped and stats.mismatch is incremented. If ctx
// is cancelled at any point, it returns ctx.Err() with nil descriptions so a
// truncated segment is never saved and marked complete.
func describeSegmentShots(ctx context.Context, shots []Shot, opts shotDescribeOptions) (*SegmentShotDescriptions, error) {
	if len(shots) == 0 {
		return nil, nil
	}
	chunkSize := describeChunkSize(opts.chunkSize)
	var allShots []ShotDescription

	for start := 0; start < len(shots); start += chunkSize {
		if ctx != nil && ctx.Err() != nil {
			log.Printf("Warning: segment %d shot descriptions stopped: %v", opts.seq, ctx.Err())
			return nil, ctx.Err()
		}
		end := min(start+chunkSize, len(shots))
		chunk := shots[start:end]
		parts, nearBlack, expected, err := buildShotChunkParts(ctx, chunk, opts)
		if err != nil {
			log.Printf("Warning: segment %d shot descriptions stopped during frame extraction: %v", opts.seq, err)
			return nil, err
		}
		label := formatIndexList(expected)

		raw, err := opts.generate(parts)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			log.Printf("Warning: segment %d shot chunk [%s] failed (%v); dropping chunk", opts.seq, label, err)
			opts.stats.incMismatch()
			continue
		}

		retried := false
		var parsed rawShotChunk
		if jerr := json.Unmarshal([]byte(raw), &parsed); jerr != nil {
			log.Printf("Warning: segment %d shot chunk [%s] returned invalid JSON (%v); retrying once", opts.seq, label, jerr)
			opts.stats.incRetried()
			retried = true
			raw, err = opts.generate(parts)
			if err != nil {
				if ctx != nil && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				log.Printf("Warning: segment %d shot chunk [%s] retry failed (%v); dropping chunk", opts.seq, label, err)
				opts.stats.incMismatch()
				continue
			}
			parsed = rawShotChunk{}
			if jerr2 := json.Unmarshal([]byte(raw), &parsed); jerr2 != nil {
				log.Printf("Warning: segment %d shot chunk [%s] retry returned invalid JSON (%v); dropping chunk", opts.seq, label, jerr2)
				opts.stats.incMismatch()
				continue
			}
		}

		// Shot headers state absolute media times (opts.originMs == 0 in frames mode).
		validated, rejected, valErr := validateShotChunk(parsed.Shots, expected, opts.originMs)
		if valErr != nil {
			if retried {
				log.Printf("Warning: segment %d shot chunk [%s] mismatch after retry (%v); dropping chunk", opts.seq, label, valErr)
				opts.stats.incMismatch()
				continue
			}
			opts.stats.incRetried()
			retryParts := append(slices.Clone(parts), genai.NewPartFromText(shotChunkMismatchRetryNote(expected, valErr)))
			raw2, err2 := opts.generate(retryParts)
			if err2 != nil {
				if ctx != nil && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				log.Printf("Warning: segment %d shot chunk [%s] mismatch retry failed (%v); dropping chunk", opts.seq, label, err2)
				opts.stats.incMismatch()
				continue
			}
			validated, rejected, valErr = parseAndValidateShotChunk(raw2, expected, opts.originMs)
			if valErr != nil {
				log.Printf("Warning: segment %d shot chunk [%s] mismatch after retry (%v); dropping chunk", opts.seq, label, valErr)
				opts.stats.incMismatch()
				continue
			}
		}

		opts.stats.addRejectedGrammar(rejected)
		for i := range validated {
			validated[i].NearBlack = nearBlack[validated[i].Index]
		}
		allShots = append(allShots, validated...)
	}

	if len(allShots) == 0 {
		return nil, nil
	}
	sort.Slice(allShots, func(i, j int) bool { return allShots[i].Index < allShots[j].Index })
	return &SegmentShotDescriptions{
		Sequence:     opts.seq,
		VocabVersion: model.ShotGrammarVocabVersion,
		TimeOriginMs: opts.originMs,
		Shots:        allShots,
	}, nil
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
// 1-based Index. structShots must cover 1..n exactly with n > 0 and no gaps or
// duplicates. desc must contain at least one entry, and every desc.Index must
// be unique and within 1..n; shots without a matching description (for example,
// when one chunk failed in frame-anchored mode) keep their authoritative timing
// and transitions with empty description fields.
func mergeSegmentShots(structShots []Shot, desc *SegmentShotDescriptions) []*model.Shot {
	n := len(structShots)
	if n == 0 || desc == nil || len(desc.Shots) == 0 {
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
	descByIdx := make(map[int]ShotDescription, len(desc.Shots))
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
		merged := &model.Shot{
			Index:               s.Index,
			StartMs:             s.StartMs,
			EndMs:               s.EndMs,
			TransitionIn:        s.TransitionIn,
			TransitionOut:       s.TransitionOut,
			TransitionInReason:  s.TransitionInReason,
			TransitionOutReason: s.TransitionOutReason,
		}
		if d, ok := descByIdx[i]; ok {
			merged.Description = d.Description
			merged.ShotSize = d.ShotSize
			merged.CameraAngle = d.CameraAngle
			merged.CameraMovement = d.CameraMovement
			merged.OnScreenText = d.OnScreenText
			merged.People = slices.Clone(d.People)
			merged.InferredNames = slices.Clone(d.InferredNames)
		}
		out[i-1] = merged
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
			log.Printf("Warning: segment %d shot descriptions did not match shot list; skipping shots", seg.SequenceNumber)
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
