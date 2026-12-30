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

// Windowed segmentation: the summary model runs on overlapping windows (with
// the window's transcript in the prompt); boundaries are kept only from each
// window's core, snapped to cuts / speech gaps / silences, merged across seams,
// and stored with frame-accurate millisecond times.

import (
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

// SegmentationModeWindowed is the [segmentation] mode that runs the summary
// model on overlapping windows and snaps boundaries to cuts, gaps and silences.
const SegmentationModeWindowed = "windowed"

// WindowConfig is one summary-model call in windowed mode.
type WindowConfig struct {
	ContentSummaryConfig
	Window Window
	Multi  bool        // more than one window: clip the video to the window
	Utts   []Utterance // transcript for the window's prompt (nil: none)
}

func (c WindowConfig) getStepKey() string {
	return fmt.Sprintf("%s_w_%d_%d", common.CONTENT_SUMMARY_STEP, c.Window.StartSec, c.Window.EndSec)
}
func (c WindowConfig) getClipName() string {
	return fmt.Sprintf("window_%d_%d", c.Window.StartSec, c.Window.EndSec)
}
func (c WindowConfig) getLength() int         { return c.Window.EndSec - c.Window.StartSec }
func (c WindowConfig) getLengthStr() string   { return fmt.Sprint(c.getLength()) }
func (c WindowConfig) isChunk() bool          { return c.Multi }
func (c WindowConfig) getStartOffsetSec() int { return c.Window.StartSec }
func (c WindowConfig) getEndOffsetSec() int   { return c.Window.EndSec }

// getPromptSuffix is the transcript block for the window's request: the speech
// from originMs (the window start, or its clip's keyframe) to the window end,
// timed from originMs.
func (c WindowConfig) getPromptSuffix(originMs int64) string {
	if c.Utts == nil {
		return ""
	}
	return transcriptPromptBlock(c.Utts, originMs, originMs, int64(c.Window.EndSec)*1000, false)
}

func segmentationDefaults(s cloud.Segmentation) cloud.Segmentation {
	if s.WindowSeconds <= 0 {
		s.WindowSeconds = 300
	}
	if s.OverlapSeconds <= 0 || s.OverlapSeconds >= s.WindowSeconds {
		s.OverlapSeconds = 60
	}
	if s.SnapWindowMs <= 0 {
		s.SnapWindowMs = 1500
	}
	if s.SeamMergeMs <= 0 {
		s.SeamMergeMs = 4000
	}
	if s.MinSegmentMs <= 0 {
		s.MinSegmentMs = 2000
	}
	if s.SilenceMinMs <= 0 {
		s.SilenceMinMs = 300
	}
	if s.SilenceNoiseDb >= 0 {
		// 0 dB (an omitted key) would classify the whole track as silence.
		s.SilenceNoiseDb = -35
	}
	if _, err := strconv.ParseFloat(s.SceneThreshold, 64); err != nil {
		s.SceneThreshold = "0.3"
	}
	if s.TransitionSnapWindowMs <= 0 {
		s.TransitionSnapWindowMs = 5000
	}
	if s.FadeMinMs <= 0 {
		s.FadeMinMs = 200
	}
	if s.DissolveResidualMax <= 0 {
		s.DissolveResidualMax = 0.25
	}
	if s.DissolveAcrossMin <= 0 {
		s.DissolveAcrossMin = 20.0
	}
	return s
}

func snapInsideSpeech(s cloud.Segmentation) bool {
	return s.SnapInsideSpeech == nil || *s.SnapInsideSpeech
}

func transitionSnappingEnabled(s cloud.Segmentation) bool {
	return s.SnapTransitions && s.Mode == SegmentationModeWindowed
}

func softCutThreshold(s cloud.Segmentation, dedup bool) float64 {
	if s.SoftCutThreshold > 0 {
		return s.SoftCutThreshold
	}
	if dedup {
		return 0.12
	}
	return 0.15
}

func cutCandidates(cutsMs []int64) []Candidate {
	out := make([]Candidate, len(cutsMs))
	for i, ms := range cutsMs {
		out[i] = Candidate{Ms: ms, Kind: KindCut}
	}
	return out
}

// guardedSoftCuts returns the motion-guarded frames meeting the soft-cut
// threshold (shared by transitionCandidates and gradual-transition exclusion).
func guardedSoftCuts(cand CandidateData, seg cloud.Segmentation, shots cloud.Shots) []CutScore {
	strong, _ := strconv.ParseFloat(seg.SceneThreshold, 64)
	frames, source := shotFrames(cand, dropRepeatedFrames(shots))
	minScore := max(softCutThreshold(seg, source == FramesDedup), shots.ScoreFloor)
	return guardedCuts(frames, minScore, shots, strong)
}

// transitionCandidates collects the Tier 0 snapping candidates from cand. When
// seg.SnapTransitions is false it returns only cand.CutsMs (raw cuts above
// scene_threshold). Otherwise it combines strong cuts, guarded soft cuts,
// black/white fades and gradual transitions meeting the configured thresholds.
func transitionCandidates(cand CandidateData, seg cloud.Segmentation, shots cloud.Shots) []Candidate {
	if !seg.SnapTransitions {
		return cutCandidates(cand.CutsMs)
	}
	out := make([]Candidate, 0, len(cand.CutsMs)+len(cand.Fades)+len(cand.Transitions))
	strongSet := make(map[int64]bool, len(cand.CutsMs))
	for _, ms := range cand.CutsMs {
		strongSet[ms] = true
		out = append(out, Candidate{Ms: ms, Kind: KindCut})
	}
	for _, f := range guardedSoftCuts(cand, seg, shots) {
		if strongSet[f.Ms] {
			continue
		}
		out = append(out, Candidate{Ms: f.Ms, Kind: KindSoftCut})
	}
	for _, f := range cand.Fades {
		if f.EndMs-f.StartMs >= int64(seg.FadeMinMs) {
			out = append(out, Candidate{Ms: f.MidMs, Kind: KindFade})
		}
	}
	for _, tr := range cand.Transitions {
		if tr.Residual > seg.DissolveResidualMax || tr.Across < seg.DissolveAcrossMin {
			continue
		}
		switch tr.Kind {
		case GradualCut:
			out = append(out, Candidate{Ms: tr.Ms, Kind: KindSoftCut})
		case GradualFade, GradualDip:
			out = append(out, Candidate{Ms: tr.Ms, Kind: KindFade})
		case GradualDissolve:
			out = append(out, Candidate{Ms: tr.Ms, Kind: KindDissolve})
		}
	}
	return out
}

// transcriptionDefaults fills in values an older config may not set.
func transcriptionDefaults(t cloud.Transcription) cloud.Transcription {
	if t.Model == "" {
		t.Model = "gemini-3.5-transcribe"
	}
	if t.MaxChunkSeconds <= 0 {
		t.MaxChunkSeconds = 840
	}
	if t.OverlapSeconds < 0 || t.OverlapSeconds >= t.MaxChunkSeconds {
		t.OverlapSeconds = 15
	}
	if t.MaxConcurrentChunks <= 0 {
		t.MaxConcurrentChunks = 1
	}
	return t
}

func get_content_summary_windowed(genaiRunConfig *common.GenaiRunConfig, base *ContentSummaryConfig) {
	cfg := &genaiRunConfig.BasicRunConfig
	seg := segmentationDefaults(genaiRunConfig.CloudConfig.Segmentation)
	utts, _ := loadTranscript(cfg)
	windows := planWindows(base.ContentLength, seg.WindowSeconds, seg.OverlapSeconds)
	configs := make([]*WindowConfig, len(windows))
	for i, w := range windows {
		configs[i] = &WindowConfig{
			ContentSummaryConfig: *base,
			Window:               w,
			Multi:                len(windows) > 1,
			Utts:                 utts,
		}
	}
	// Windows are independent: run them in parallel (each is its own resumable step).
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, c := range configs {
		wg.Add(1)
		go func(c *WindowConfig) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			get_content_summary_dynamic(genaiRunConfig, c)
		}(c)
	}
	wg.Wait()

	step, err := common.NewGenaiStepConfig(common.CONTENT_SUMMARY_STEP, genaiRunConfig, nil)
	if err != nil {
		log.Fatal(err)
	}
	step.StepLogic = func() (string, error) {
		return consolidateWindows(genaiRunConfig, configs, utts, seg)
	}
	step.RunStep()
}

func consolidateWindows(genaiRunConfig *common.GenaiRunConfig, configs []*WindowConfig, utts []Utterance, seg cloud.Segmentation) (string, error) {
	cfg := &genaiRunConfig.BasicRunConfig
	keys := make([]string, len(configs))
	for i, c := range configs {
		keys[i] = c.getStepKey()
	}
	outputs := cfg.GetStepsOutput(keys)

	probe, err := loadProbe(cfg)
	if err != nil {
		return "", err
	}
	fps := probe.fps()
	var cand CandidateData
	if err := readDerived(cfg, derivedObject("boundaries", cfg), &cand); err != nil {
		log.Printf("Warning: no boundary candidates (%v); boundaries keep model times", err)
	}
	shots := shotsDefaults(genaiRunConfig.CloudConfig.Shots, seg)
	transitions := transitionCandidates(cand, seg, shots)
	cands := buildCandidates(transitions, cand.Silences, utts, int64(seg.SilenceMinMs), probe.DurationMs, fps, seg.SnapTransitions && snapInsideSpeech(seg), seg.SnapTransitions)

	windows := make([]Window, len(configs))
	origins := make([]int64, len(configs))
	summaries := make([]*model.MediaSummary, len(configs))
	for i, c := range configs {
		windows[i] = c.Window
		output := outputs[c.getStepKey()]
		origins[i] = storedTimeOriginMs(output, int64(c.Window.StartSec)*1000)
		summaries[i] = &model.MediaSummary{}
		if err := json.Unmarshal([]byte(output), summaries[i]); err != nil {
			return "", fmt.Errorf("window %d-%d: %w", c.Window.StartSec, c.Window.EndSec, err)
		}
	}
	out, stats := mergeWindowSummaries(windows, origins, summaries, cands, seg, fps, probe.DurationMs, configs[0].ContentLength)
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	log.Printf("Windowed segmentation: %d windows, %d raw boundaries, %d segments, snapped %v", len(windows), stats.raw, len(out.SegmentTimeStamps), stats.kinds)
	return string(b), nil
}

type mergeStats struct {
	raw   int
	kinds map[string]int
}

// mergeWindowSummaries combines per-window summaries into one: metadata from
// the first window, cast de-duplicated across windows, and segment boundaries
// taken from each window's core, snapped, seam-merged and turned into spans.
// origins[i] is the time origin of window i's request (its start, or its
// clip's keyframe), which its model times count from.
func mergeWindowSummaries(windows []Window, origins []int64, summaries []*model.MediaSummary, cands []Candidate, seg cloud.Segmentation, fps FrameRate, durationMs int64, contentLenSec int) (model.MediaSummary, mergeStats) {
	castSeen := map[string]bool{}
	var cast []*model.CastMember
	var raw []Boundary
	transitionReach := int64(seg.SnapWindowMs)
	if seg.SnapTransitions {
		transitionReach = int64(seg.TransitionSnapWindowMs)
	}
	for i, obj := range summaries {
		w := windows[i]
		for _, m := range obj.Cast {
			k := strings.ToLower(m.ActorName + "|" + m.CharacterName)
			if !castSeen[k] {
				castSeen[k] = true
				cast = append(cast, m)
			}
		}
		for j, ts := range obj.SegmentTimeStamps {
			if j == 0 {
				continue
			}
			sec, err := timeToSeconds(ts.Start)
			if err != nil {
				continue
			}
			at := mediaTimeMs(origins[i], int64(sec)*1000)
			if at < int64(w.CoreStartSec)*1000 || at >= int64(w.CoreEndSec)*1000 {
				continue // outside this window's core (or in its clip's lead-in): the neighbour owns it
			}
			ms, kind, dist := snapBoundary(at, cands, transitionReach, int64(seg.SnapWindowMs), fps)
			raw = append(raw, Boundary{Ms: ms, Window: i, Kind: kind, SnapDist: dist})
		}
	}
	bs := mergeBoundaries(raw, int64(seg.SeamMergeMs), int64(seg.MinSegmentMs), durationMs)

	out := *summaries[0]
	out.Cast = cast
	out.LengthInSeconds = contentLenSec
	out.SegmentTimeStamps = buildTimeSpans(bs, durationMs)
	stats := mergeStats{raw: len(raw), kinds: map[string]int{}}
	for _, x := range bs {
		stats.kinds[x.Kind]++
	}
	return out, stats
}

// buildTimeSpans turns sorted boundaries into contiguous spans covering [0, durationMs].
func buildTimeSpans(bs []Boundary, durationMs int64) []*model.TimeSpan {
	starts := []Boundary{{Ms: 0, Kind: KindStart}}
	starts = append(starts, bs...)
	spans := make([]*model.TimeSpan, 0, len(starts))
	for i, s := range starts {
		end := durationMs
		if i+1 < len(starts) {
			end = starts[i+1].Ms
		}
		spans = append(spans, &model.TimeSpan{
			Start:   formatHHMMSS(s.Ms),
			End:     formatHHMMSS(end),
			StartMs: s.Ms,
			EndMs:   end,
			Source:  s.Kind,
		})
	}
	return spans
}

// formatHHMMSS renders ms as HH:MM:SS, truncating sub-second precision.
func formatHHMMSS(ms int64) string {
	return convertIntSecondsToHHMMSS(int(ms / 1000))
}
