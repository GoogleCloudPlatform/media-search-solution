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

// Analysis steps that feed transcript-aware segmentation:
//   ims_media_probe          exact duration, frame rate, audio presence (ffprobe)
//   ims_transcript           word-level transcript (Gemini transcription model)
//   ims_boundary_candidates  shot cuts and silences (ffmpeg)
// Large outputs are written to <bucket>/_derived/... ; step metadata keeps a small summary.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"google.golang.org/genai"
)

// MediaProbe is the output of ims_media_probe.
type MediaProbe struct {
	DurationMs int64  `json:"duration_ms"`
	FrameRate  string `json:"frame_rate"`
	HasAudio   bool   `json:"has_audio"`
}

func (p MediaProbe) fps() FrameRate {
	parts := strings.Split(p.FrameRate, "/")
	if len(parts) != 2 {
		return FrameRate{}
	}
	n, err1 := strconv.ParseInt(parts[0], 10, 64)
	d, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil {
		return FrameRate{}
	}
	return FrameRate{n, d}
}

// TranscriptSummary is the (small) output of ims_transcript kept in step metadata.
type TranscriptSummary struct {
	Status     string      `json:"status"` // ok, partial, failed, no_audio
	Coverage   float64     `json:"coverage"`
	Gaps       []Interval  `json:"gaps,omitempty"`
	Unchecked  []Interval  `json:"unchecked,omitempty"`
	URI        string      `json:"uri,omitempty"`
	Words      int         `json:"words"`
	Utterances int         `json:"utterances"`
	HasSpeech  bool        `json:"has_speech"`
	Guards     GuardReport `json:"guards"`
}

// CandidateData is stored at _derived/boundaries/<object>.json.
type CandidateData struct {
	CutsMs   []int64    `json:"cuts_ms"` // raw cuts scoring above segmentation.scene_threshold, used for snapping
	Silences []Interval `json:"silences"`
	// Cuts holds every frame scoring at least shots.score_floor with its score,
	// for the shot list. Boundary data written before scores were kept lacks it.
	Cuts []CutScore `json:"cuts,omitempty"`
	// CutsDedup holds the same for the frames left after repeated frames are
	// dropped (dedupFilter), each scored against the previous frame kept; the
	// shot list and soft-cut snapping prefer it. It is null when the cut pass
	// didn't score them (neither the shot list nor transition snapping is on,
	// or shots.drop_repeated_frames is off; older boundary data lacks it) and
	// [] when it did and no frame reached the floor, so it has no omitempty.
	CutsDedup []CutScore `json:"cuts_dedup"`
	// Fades holds contiguous black/white stretches whose two sides differ.
	// Transitions holds monotonic linear blends stored down to loose floors
	// (residual <= 0.35, across >= 15) so snapping thresholds can be tuned
	// without re-decoding. Both are null when transition detection didn't run
	// (snap_transitions off or older boundary data) and [] when it ran and
	// found none.
	Fades       []Fade              `json:"fades"`
	Transitions []GradualTransition `json:"transitions"`
}

// setCuts stores the cut pass's scores. Snapping reads only the raw scores, so
// segment boundaries don't depend on [shots].
func (d *CandidateData) setCuts(raw, dedup []CutScore, sceneThreshold float64) {
	d.Cuts, d.CutsDedup = raw, dedup
	d.CutsMs = cutsAbove(raw, sceneThreshold)
}

const (
	probeArgs   = "-v error -show_entries stream=codec_type,r_frame_rate:format=duration -of json %s"
	audioArgs   = "-v error -y -ss %s -to %s -i %s -vn -ac 1 -ar 16000 -b:a 64k %s"
	silenceArgs = "-v info -i %s -vn -af %s -f null -"
	// The cut pass's filter graph (cutGraph) writes its scores to files; the
	// optional thumbnail branch writes raw 32x24 grayscale frames to a temp file.
	cutArgs           = "-v error -i %s -filter_complex %s -map [raw] -f null -"
	cutDedupArgs      = cutArgs + " -map [dedup] -f null -"
	cutThumbsArgs     = cutArgs + " -map [thb] -f rawvideo %s"
	cutDedupThumbArgs = cutDedupArgs + " -map [thb] -f rawvideo %s"
)

// dedupFilter drops a frame that repeats the previous one, but never two frames
// in a row. That removes the repeated frame of film transferred to video (one
// frame in five for 24 fps film in 29.97 fps video), which otherwise makes the
// next frame score as high as the camera's whole movement between the two, while
// a hold, flash or fade is never dropped entirely.
const dedupFilter = "mpdecimate=max=1"

// filterSafePath matches paths that can be written into a filter graph as they
// are: : , ; [ ] ' \ = and spaces are filter graph syntax.
var filterSafePath = regexp.MustCompile(`^/[A-Za-z0-9/._+-]+$`)

func ffprobePath() string { return common.Getenv("FFPROBE_PATH", "bin/ffprobe") }
func ffmpegPath() string  { return common.Getenv("FFMPEG_PATH", "bin/ffmpeg") }

func inputPath(cfg *common.BasicRunConfig) (string, error) {
	p := cfg.MountPoint + "/" + cfg.InputBucket + "/" + cfg.InputFile
	if err := common.ValidateMediaPath(p); err != nil {
		return "", err
	}
	return p, nil
}

func derivedObject(kind string, cfg *common.BasicRunConfig) string {
	return common.DerivedPrefix + kind + "/" + cfg.InputFile + ".json"
}

func writeDerived(cfg *common.BasicRunConfig, object string, v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	w := cfg.GetStorageClient().Bucket(cfg.InputBucket).Object(object).NewWriter(cfg.Ctx)
	w.ContentType = "application/json"
	if _, err := w.Write(b); err != nil {
		w.Close()
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return "gs://" + cfg.InputBucket + "/" + object, nil
}

func readDerived(cfg *common.BasicRunConfig, object string, v any) error {
	r, err := cfg.GetStorageClient().Bucket(cfg.InputBucket).Object(object).NewReader(cfg.Ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func runFF(bin, template string, values ...string) (stdout, stderr string, err error) {
	args, err := common.BuildCommandArgs(template, values...)
	if err != nil {
		return "", "", err
	}
	cmd := exec.Command(bin, args...)
	var so, se strings.Builder
	cmd.Stdout, cmd.Stderr = &so, &se
	err = cmd.Run()
	return so.String(), se.String(), err
}

// ---- ims_media_probe ----

func get_media_probe(cfg *common.BasicRunConfig) {
	step := common.NewBasicStepConfig(cfg, common.MEDIA_PROBE_STEP, func() (string, error) {
		path, err := inputPath(cfg)
		if err != nil {
			return "", err
		}
		out, _, err := runFF(ffprobePath(), probeArgs, path)
		if err != nil {
			return "", fmt.Errorf("ffprobe: %w", err)
		}
		probe, err := parseProbe(out)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(probe)
		return string(b), nil
	})
	step.RunStep()
}

func parseProbe(out string) (MediaProbe, error) {
	var raw struct {
		Streams []struct {
			CodecType  string `json:"codec_type"`
			RFrameRate string `json:"r_frame_rate"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return MediaProbe{}, fmt.Errorf("parse ffprobe output: %w", err)
	}
	d, err := strconv.ParseFloat(raw.Format.Duration, 64)
	if err != nil {
		return MediaProbe{}, fmt.Errorf("invalid duration %q", raw.Format.Duration)
	}
	p := MediaProbe{DurationMs: int64(d * 1000)}
	for _, s := range raw.Streams {
		switch s.CodecType {
		case "video":
			if p.FrameRate == "" {
				p.FrameRate = s.RFrameRate
			}
		case "audio":
			p.HasAudio = true
		}
	}
	return p, nil
}

func loadProbe(cfg *common.BasicRunConfig) (MediaProbe, error) {
	var p MediaProbe
	out := cfg.GetStepsOutput([]string{common.MEDIA_PROBE_STEP})[common.MEDIA_PROBE_STEP]
	if out == "" {
		return p, fmt.Errorf("missing %s output", common.MEDIA_PROBE_STEP)
	}
	return p, json.Unmarshal([]byte(out), &p)
}

// ---- ims_boundary_candidates ----

var (
	ptsRe          = regexp.MustCompile(`pts_time:(-?[0-9.eE+-]+)`)
	silenceStartRe = regexp.MustCompile(`silence_start: (-?[0-9.eE+-]+)`)
	silenceEndRe   = regexp.MustCompile(`silence_end: (-?[0-9.eE+-]+)`)
)

func get_boundary_candidates(genaiRunConfig *common.GenaiRunConfig) {
	cfg := &genaiRunConfig.BasicRunConfig
	seg := segmentationDefaults(genaiRunConfig.CloudConfig.Segmentation)
	shots := shotsDefaults(genaiRunConfig.CloudConfig.Shots, seg)
	sceneThreshold, _ := strconv.ParseFloat(seg.SceneThreshold, 64) // segmentationDefaults keeps it parseable
	wantTransitions := transitionSnappingEnabled(seg)
	dedup := (shotListEnabled(genaiRunConfig.CloudConfig) || wantTransitions) && dropRepeatedFrames(shots)
	var trans *transitionOptions
	if wantTransitions {
		trans = &transitionOptions{seg: seg, shots: shots, sceneThreshold: sceneThreshold}
	}
	step := common.NewBasicStepConfig(cfg, common.BOUNDARY_CANDIDATES_STEP, func() (string, error) {
		path, err := inputPath(cfg)
		if err != nil {
			return "", err
		}
		probe, err := loadProbe(cfg)
		if err != nil {
			return "", err
		}
		data := CandidateData{CutsMs: []int64{}, Silences: []Interval{}}
		var wg sync.WaitGroup
		var cutErr, silErr error
		if probe.FrameRate != "" { // audio-only media has no shots to cut on
			wg.Add(1)
			go func() {
				defer wg.Done()
				// One decode keeps every frame scoring at least the floor with its score:
				// raw cuts above scene_threshold snap segment boundaries (as before), and
				// the shot list reads the lower scores, measured after repeated frames are
				// dropped when drop_repeated_frames is on.
				res, err := detectCuts(path, shots.ScoreFloor, dedup, trans)
				if err != nil {
					cutErr = fmt.Errorf("cut detection: %w", err)
					return
				}
				data.setCuts(res.raw, res.dedup, sceneThreshold)
				data.Fades = res.fades
				data.Transitions = res.transitions
			}()
		}
		if probe.HasAudio {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, se, err := runFF(ffmpegPath(), silenceArgs, path, fmt.Sprintf("silencedetect=noise=%ddB:d=%.3f", seg.SilenceNoiseDb, float64(seg.SilenceMinMs)/1000))
				if err != nil {
					silErr = fmt.Errorf("silence detection: %w", err)
					return
				}
				data.Silences = parseSilences(se)
			}()
		}
		wg.Wait()
		if cutErr != nil {
			return "", cutErr
		}
		if silErr != nil {
			log.Printf("Warning: %v; continuing without silences", silErr)
		}
		uri, err := writeDerived(cfg, derivedObject("boundaries", cfg), data)
		if err != nil {
			return "", err
		}
		summary := map[string]any{"uri": uri, "cuts": len(data.CutsMs), "scored_frames": len(data.Cuts), "silences": len(data.Silences)}
		if data.CutsDedup != nil {
			summary["scored_frames_dedup"] = len(data.CutsDedup)
		}
		if data.Fades != nil {
			summary["fades"] = len(data.Fades)
		}
		if data.Transitions != nil {
			summary["transitions"] = len(data.Transitions)
		}
		b, _ := json.Marshal(summary)
		return string(b), nil
	})
	step.RunStep()
}

type transitionOptions struct {
	seg            cloud.Segmentation
	shots          cloud.Shots
	sceneThreshold float64
}

type cutPassResult struct {
	raw         []CutScore
	dedup       []CutScore
	fades       []Fade
	transitions []GradualTransition
}

func cutPassArgs(dedup, snapTransitions bool) string {
	switch {
	case dedup && snapTransitions:
		return cutDedupThumbArgs
	case dedup:
		return cutDedupArgs
	case snapTransitions:
		return cutThumbsArgs
	default:
		return cutArgs
	}
}

// detectCuts runs the cut pass on the media at path: one decode, scaled to 320
// px wide, with ffmpeg's scene score for every frame against the one before it.
// raw holds every frame scoring at least floor. With dedup, dedup holds the
// same for the frames left after dedupFilter, scored against the previous frame
// kept (empty, non-nil when none reached the floor); otherwise it is nil. With
// trans != nil, an additional 8 fps 32x24 grayscale branch is written to a temp
// file and scanned in Go for fades and gradual transitions before the temp dir
// is removed; fades and transitions are non-nil when measured, nil otherwise.
func detectCuts(path string, floor float64, dedup bool, trans *transitionOptions) (cutPassResult, error) {
	var res cutPassResult
	dir, err := os.MkdirTemp("", "cuts-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(dir)
	if !filterSafePath.MatchString(dir) {
		return res, fmt.Errorf("temporary directory %q can't be named in an ffmpeg filter graph", dir)
	}
	wantThumbs := trans != nil
	rawFile, dedupFile := filepath.Join(dir, "raw.txt"), ""
	if dedup {
		dedupFile = filepath.Join(dir, "dedup.txt")
	}
	graph := cutGraph(floor, rawFile, dedupFile, wantThumbs)
	vals := []string{path, graph}
	thumbFile := ""
	if wantThumbs {
		thumbFile = filepath.Join(dir, "thumbs.gray")
		vals = append(vals, thumbFile)
	}
	if _, se, err := runFF(ffmpegPath(), cutPassArgs(dedup, wantThumbs), vals...); err != nil {
		return res, fmt.Errorf("%w: %s", err, tail(se, maxStoredErrorBytes))
	}
	read := func(file string) ([]CutScore, error) {
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("read scene scores: %w", err)
		}
		return parseCutScores(string(b)), nil
	}
	if res.raw, err = read(rawFile); err != nil {
		return res, err
	}
	if dedup {
		if res.dedup, err = read(dedupFile); err != nil {
			return res, err
		}
	}
	if wantThumbs {
		thumbs, err := os.ReadFile(thumbFile)
		if err != nil {
			return res, fmt.Errorf("read thumbnails: %w", err)
		}
		res.fades = detectFades(thumbs, trans.seg.FadeMinMs)
		res.transitions = detectGradualTransitions(thumbs, exclusionCuts(res.raw, res.dedup, *trans), res.fades)
	}
	return res, nil
}

// exclusionCuts returns the timestamps of guarded strong and soft cuts used to
// suppress duplicate gradual-transition hits within blendExcludeMs.
func exclusionCuts(raw, dedup []CutScore, trans transitionOptions) []int64 {
	var cand CandidateData
	cand.setCuts(raw, dedup, trans.sceneThreshold)
	cuts := append([]int64(nil), cand.CutsMs...)
	for _, f := range guardedSoftCuts(cand, trans.seg, trans.shots) {
		cuts = append(cuts, f.Ms)
	}
	return cuts
}

// cutGraph is the cut pass's filter graph. Frames are scaled once; the [raw]
// branch writes every frame scoring at least floor, with its scene score, to
// rawFile in metadata=print's format. When dedupFile isn't empty, a [dedup]
// branch does the same after dedupFilter, so each frame it keeps is scored
// against the previous frame kept. When snapTransitions is true, a [thb] branch
// emits 8 fps 32x24 grayscale frames anchored at start_time=0 for fade and
// gradual-transition detection. The files must match filterSafePath.
func cutGraph(floor float64, rawFile, dedupFile string, snapTransitions bool) string {
	sel := fmt.Sprintf(`select=gte(scene\,%s)`, strconv.FormatFloat(floor, 'f', -1, 64))
	thumb := fmt.Sprintf("fps=%d:start_time=0,scale=%d:%d,format=gray[thb]", thumbFPS, thumbWidth, thumbHeight)
	switch {
	case dedupFile == "" && !snapTransitions:
		return fmt.Sprintf("[0:v]scale=320:-2,%s,metadata=print:file=%s[raw]", sel, rawFile)
	case dedupFile != "" && !snapTransitions:
		return fmt.Sprintf("[0:v]scale=320:-2,split=2[r][d];[r]%s,metadata=print:file=%s[raw];[d]%s,%s,metadata=print:file=%s[dedup]",
			sel, rawFile, dedupFilter, sel, dedupFile)
	case dedupFile == "":
		return fmt.Sprintf("[0:v]scale=320:-2,split=2[r][t];[r]%s,metadata=print:file=%s[raw];[t]%s",
			sel, rawFile, thumb)
	default:
		return fmt.Sprintf("[0:v]scale=320:-2,split=3[r][d][t];[r]%s,metadata=print:file=%s[raw];[d]%s,%s,metadata=print:file=%s[dedup];[t]%s",
			sel, rawFile, dedupFilter, sel, dedupFile, thumb)
	}
}

// parseSilences pairs each silence_end line with the most recent silence_start,
// so one unparsable line can't shift later pairs out of sync.
func parseSilences(stderr string) []Interval {
	out := []Interval{}
	start, open := 0.0, false
	for _, line := range strings.Split(stderr, "\n") {
		if m := silenceStartRe.FindStringSubmatch(line); m != nil {
			v, err := strconv.ParseFloat(m[1], 64)
			start, open = math.Max(v, 0), err == nil
			continue
		}
		if m := silenceEndRe.FindStringSubmatch(line); m != nil && open {
			if e, err := strconv.ParseFloat(m[1], 64); err == nil && e > start {
				out = append(out, Interval{int64(start * 1000), int64(e * 1000)})
			}
			open = false
		}
	}
	return out
}

// ---- ims_transcript ----
//
// Each audio chunk is its own resumable step (ims_transcript_c_<startMs>_<endMs>),
// like the segmentation windows: a finished chunk is never requested again. A
// chunk that can't be transcribed returns its error, so the job exits and Cloud
// Run's task retry resumes with only the missing chunks. On the last task attempt
// a failed chunk is saved as missing, and the parent ims_transcript step stitches
// what exists and records status "partial" with the gaps.

// Chunk step statuses.
const (
	chunkOK      = "ok"      // transcribed; words are in the chunk object
	chunkMissing = "missing" // still failing on the last task attempt
)

// chunkStepOutput is the (small) step metadata of one chunk.
type chunkStepOutput struct {
	Status       string     `json:"status"` // chunkOK or chunkMissing
	URI          string     `json:"uri,omitempty"`
	Words        int        `json:"words"`
	FinishReason string     `json:"finish_reason,omitempty"`
	Rerequests   int        `json:"rerequests"`
	InputTokens  int32      `json:"input_tokens"`
	OutputTokens int32      `json:"output_tokens"`
	NonSpeech    []Interval `json:"non_speech,omitempty"`
	Unchecked    []Interval `json:"unchecked,omitempty"`
	Error        string     `json:"error,omitempty"`
}

func chunkStepKey(c Interval) string {
	return fmt.Sprintf("%s_c_%d_%d", common.TRANSCRIPT_STEP, c.StartMs, c.EndMs)
}

func chunkObject(cfg *common.BasicRunConfig, c Interval) string {
	return fmt.Sprintf("%stranscripts/%s/chunk_%d_%d.json", common.DerivedPrefix, cfg.InputFile, c.StartMs, c.EndMs)
}

// defaultTaskMaxRetries is used when TASK_MAX_RETRIES isn't set; it matches the
// job's max_retries in Terraform (local.analysis_job_max_retries).
const defaultTaskMaxRetries = 3

// lastTaskAttempt reports whether this is the last Cloud Run task attempt
// (CLOUD_RUN_TASK_ATTEMPT starts at 0; TASK_MAX_RETRIES matches the job's
// max_retries). Outside Cloud Run there is no retry, so every run is the last.
func lastTaskAttempt(getenv func(string) (string, bool)) bool {
	a, ok := getenv("CLOUD_RUN_TASK_ATTEMPT")
	if !ok {
		return true
	}
	attempt, err := strconv.Atoi(a)
	if err != nil {
		return true
	}
	maxRetries := defaultTaskMaxRetries
	if m, ok := getenv("TASK_MAX_RETRIES"); ok {
		if v, err := strconv.Atoi(m); err == nil {
			maxRetries = v
		}
	}
	return attempt >= maxRetries
}

func get_transcript(genaiRunConfig *common.GenaiRunConfig) {
	cfg := &genaiRunConfig.BasicRunConfig
	if common.NewBasicStepConfig(cfg, common.TRANSCRIPT_STEP, nil).StepCompleted() {
		log.Printf("Step %s already completed for %s/%s, skipping step", common.TRANSCRIPT_STEP, cfg.InputBucket, cfg.InputFile)
		return
	}
	conf := transcriptionDefaults(genaiRunConfig.CloudConfig.Transcription)
	probe, err := loadProbe(cfg)
	if err != nil {
		log.Fatalf("transcript: %v", err)
	}
	if !probe.HasAudio {
		saveTranscriptSummary(cfg, TranscriptSummary{Status: TranscriptNoAudio})
		return
	}
	path, err := inputPath(cfg)
	if err != nil {
		log.Fatalf("transcript: %v", err)
	}
	// The chunk plan (and so every chunk step key) depends on the silences, so
	// planning without them after a failed read would orphan finished chunks.
	// The boundary step always writes this file, so a failed read is transient:
	// exit and let the task retry.
	var cand CandidateData
	if err := readDerived(cfg, derivedObject("boundaries", cfg), &cand); err != nil {
		log.Fatalf("transcript: read boundary candidates for chunk planning: %v", err)
	}
	chunks := planAudioChunks(probe.DurationMs, int64(conf.MaxChunkSeconds)*1000, int64(conf.OverlapSeconds)*1000, cand.Silences)
	tr := &geminiTranscriber{genaiRunConfig: genaiRunConfig, conf: conf, path: path}

	var wg sync.WaitGroup
	sem := make(chan struct{}, conf.MaxConcurrentChunks)
	for _, c := range chunks {
		wg.Add(1)
		sem <- struct{}{}
		go func(c Interval) {
			defer func() { <-sem; wg.Done() }()
			common.NewBasicStepConfig(cfg, chunkStepKey(c), func() (string, error) {
				return runChunk(cfg, tr, c, cand.Silences, lastTaskAttempt(os.LookupEnv))
			}).RunStep() // exits the job on error; the task retry resumes here
		}(c)
	}
	wg.Wait()

	// Second pass: spans whose inline re-request failed are re-requested with
	// the full retry window, each as its own resumable step, one at a time. A
	// failure exits the task (the retry resumes with the remaining spans); on
	// the last attempt the span stays unchecked.
	chunkOutputs, err := readChunkSteps(cfg, chunks)
	if err != nil {
		log.Fatalf("transcript: %v", err)
	}
	for _, span := range pendingRechecks(chunkOutputs) {
		common.NewBasicStepConfig(cfg, recheckStepKey(span), func() (string, error) {
			return runRecheck(cfg, tr, span, lastTaskAttempt(os.LookupEnv))
		}).RunStep()
	}

	step := common.NewBasicStepConfig(cfg, common.TRANSCRIPT_STEP, func() (string, error) {
		s, err := assembleAndSave(cfg, conf.Model, probe.DurationMs, chunks)
		if err != nil {
			return "", err
		}
		if s.Status != TranscriptOK || len(s.Unchecked) > 0 {
			log.Printf("Warning: transcript is %s (coverage %.1f%%, gaps %v, unchecked %v)", s.Status, 100*s.Coverage, s.Gaps, s.Unchecked)
		}
		b, _ := json.Marshal(s)
		return string(b), nil
	})
	step.RunStep()
}

// runChunk transcribes one chunk. On failure it returns the error (so the task
// retry resumes), unless this is the last attempt or the model rejected the
// request permanently (for example HTTP 400): then the chunk is saved as missing.
func runChunk(cfg *common.BasicRunConfig, tr transcriber, c Interval, silences []Interval, last bool) (string, error) {
	res, err := transcribeComplete(cfg.Ctx, tr, c, silences)
	if err != nil {
		permanent := cloud.PermanentAPIError(err)
		if !last && !permanent {
			return "", fmt.Errorf("chunk %d-%d ms: %w", c.StartMs, c.EndMs, err)
		}
		log.Printf("Warning: chunk %d-%d ms failed (last attempt %v, permanent error %v), saving it as missing: %v", c.StartMs, c.EndMs, last, permanent, err)
		b, _ := json.Marshal(chunkStepOutput{Status: chunkMissing, Error: tail(err.Error(), maxStoredErrorBytes)})
		return string(b), nil
	}
	uri, err := writeDerived(cfg, chunkObject(cfg, c), res)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(chunkStepOutput{
		Status: chunkOK, URI: uri, Words: len(res.Words), FinishReason: res.FinishReason, Rerequests: res.Rerequests,
		InputTokens: res.InputTokens, OutputTokens: res.OutputTokens, NonSpeech: res.NonSpeech, Unchecked: res.Unchecked,
	})
	return string(b), nil
}

// assembleAndSave stitches the finished chunks, writes the transcript document and returns its summary.
func assembleAndSave(cfg *common.BasicRunConfig, model string, durationMs int64, chunks []Interval) (TranscriptSummary, error) {
	chunkOutputs, err := readChunkSteps(cfg, chunks)
	if err != nil {
		return TranscriptSummary{}, err
	}
	rechecks, err := readRechecks(cfg, pendingRechecks(chunkOutputs))
	if err != nil {
		return TranscriptSummary{}, err
	}
	outcomes := make([]chunkOutcome, len(chunks))
	for i, c := range chunks {
		if chunkOutputs[i].Status != chunkOK {
			outcomes[i] = chunkOutcome{Interval: c, Missing: true}
			continue
		}
		var res ChunkResult
		if err := readDerived(cfg, chunkObject(cfg, c), &res); err != nil {
			return TranscriptSummary{}, fmt.Errorf("read chunk %d-%d ms: %w", c.StartMs, c.EndMs, err)
		}
		outcomes[i] = applyRechecks(chunkOutcome{Interval: c, Words: res.Words, NonSpeech: res.NonSpeech, Unchecked: res.Unchecked}, rechecks)
	}
	a := assembleTranscript(outcomes, durationMs)
	t := Transcript{
		Media:      "gs://" + cfg.InputBucket + "/" + cfg.InputFile,
		Model:      model,
		DurationMs: durationMs,
		Status:     a.Status,
		Coverage:   a.Coverage,
		Gaps:       a.Gaps,
		NonSpeech:  a.NonSpeech,
		Unchecked:  a.Unchecked,
		HasSpeech:  !a.Report.TooLittleText,
		Chunks:     chunks,
		Guards:     a.Report,
		Words:      a.Words,
	}
	if t.HasSpeech {
		t.Utterances = buildUtterances(a.Words)
	}
	s := TranscriptSummary{Status: a.Status, Coverage: a.Coverage, Gaps: a.Gaps, Unchecked: a.Unchecked, Words: len(a.Words), Utterances: len(t.Utterances), HasSpeech: t.HasSpeech, Guards: a.Report}
	if a.Status == TranscriptFailed {
		return s, nil // nothing usable to store
	}
	uri, err := writeDerived(cfg, derivedObject("transcripts", cfg), t)
	if err != nil {
		return TranscriptSummary{}, err
	}
	s.URI = uri
	return s, nil
}

// parseChunkStep decodes a chunk step's stored output. Every chunk step has
// completed by the time the transcript is assembled, so an absent or unreadable
// value means the metadata read failed: it returns an error (the task retries)
// instead of treating the chunk as missing, which would lose its transcript.
func parseChunkStep(raw string, present bool) (chunkStepOutput, error) {
	var o chunkStepOutput
	if !present {
		return o, errors.New("step output not found in object metadata")
	}
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		return o, fmt.Errorf("parse step output: %w", err)
	}
	if o.Status != chunkOK && o.Status != chunkMissing {
		return o, fmt.Errorf("unknown chunk status %q", o.Status)
	}
	return o, nil
}

// readChunkSteps reads and parses every chunk step's output (see parseChunkStep).
func readChunkSteps(cfg *common.BasicRunConfig, chunks []Interval) ([]chunkStepOutput, error) {
	keys := make([]string, len(chunks))
	for i, c := range chunks {
		keys[i] = chunkStepKey(c)
	}
	outputs := cfg.GetStepsOutput(keys)
	out := make([]chunkStepOutput, len(chunks))
	for i, c := range chunks {
		raw, ok := outputs[keys[i]]
		o, err := parseChunkStep(raw, ok)
		if err != nil {
			return nil, fmt.Errorf("chunk %d-%d ms: %w", c.StartMs, c.EndMs, err)
		}
		out[i] = o
	}
	return out, nil
}

// pendingRechecks lists the unchecked spans of the transcribed chunks, in order.
func pendingRechecks(chunkOutputs []chunkStepOutput) []Interval {
	var out []Interval
	for _, o := range chunkOutputs {
		if o.Status == chunkOK {
			out = append(out, o.Unchecked...)
		}
	}
	return out
}

func recheckStepKey(span Interval) string {
	return fmt.Sprintf("%s_r_%d_%d", common.TRANSCRIPT_STEP, span.StartMs, span.EndMs)
}

func recheckObject(cfg *common.BasicRunConfig, span Interval) string {
	return fmt.Sprintf("%stranscripts/%s/recheck_%d_%d.json", common.DerivedPrefix, cfg.InputFile, span.StartMs, span.EndMs)
}

// recheckStepOutput is the (small) step metadata of one second-pass span.
type recheckStepOutput struct {
	Status       string `json:"status"` // recheckOK, recheckNonSpeech or recheckUnchecked
	URI          string `json:"uri,omitempty"`
	Words        int    `json:"words"`
	InputTokens  int32  `json:"input_tokens"`
	OutputTokens int32  `json:"output_tokens"`
	Error        string `json:"error,omitempty"`
}

// recheckCutoff stops the second pass from starting new requests late in the
// last task attempt, where a failing span no longer exits the task, so a long
// list of unchecked spans can't run into the task timeout.
const recheckCutoff = 2 * time.Hour

// jobStart is when this task attempt started.
var jobStart = time.Now()

// runRecheck re-requests one unchecked span with the full retry window. On
// failure it returns the error (the task retry resumes here), unless this is the
// last attempt or the error is permanent: then the span stays unchecked.
func runRecheck(cfg *common.BasicRunConfig, tr transcriber, span Interval, last bool) (string, error) {
	if last && time.Since(jobStart) > recheckCutoff {
		b, _ := json.Marshal(recheckStepOutput{Status: recheckUnchecked, Error: "skipped: late in the last task attempt"})
		return string(b), nil
	}
	res, err := tr.Transcribe(cfg.Ctx, span, false)
	if err != nil {
		permanent := cloud.PermanentAPIError(err)
		if !last && !permanent {
			return "", fmt.Errorf("re-request %d-%d ms: %w", span.StartMs, span.EndMs, err)
		}
		log.Printf("Warning: re-request %d-%d ms failed (last attempt %v, permanent error %v), leaving it unchecked: %v", span.StartMs, span.EndMs, last, permanent, err)
		b, _ := json.Marshal(recheckStepOutput{Status: recheckUnchecked, Error: tail(err.Error(), maxStoredErrorBytes)})
		return string(b), nil
	}
	out := recheckStepOutput{Status: recheckNonSpeech, InputTokens: res.InputTokens, OutputTokens: res.OutputTokens}
	if n := wordsIn(res.Words, span); n > 0 {
		uri, err := writeDerived(cfg, recheckObject(cfg, span), res)
		if err != nil {
			return "", err
		}
		out.Status, out.URI, out.Words = recheckOK, uri, n
	}
	b, _ := json.Marshal(out)
	return string(b), nil
}

// parseRecheckStep decodes a second-pass step's output; like parseChunkStep, an
// absent or unreadable value is a read error, not an outcome.
func parseRecheckStep(raw string, present bool) (recheckStepOutput, error) {
	var o recheckStepOutput
	if !present {
		return o, errors.New("step output not found in object metadata")
	}
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		return o, fmt.Errorf("parse step output: %w", err)
	}
	switch o.Status {
	case recheckOK, recheckNonSpeech, recheckUnchecked:
		return o, nil
	}
	return o, fmt.Errorf("unknown re-request status %q", o.Status)
}

// readRechecks loads the second-pass results for the given spans.
func readRechecks(cfg *common.BasicRunConfig, spans []Interval) (map[Interval]recheckOutcome, error) {
	keys := make([]string, len(spans))
	for i, s := range spans {
		keys[i] = recheckStepKey(s)
	}
	outputs := cfg.GetStepsOutput(keys)
	out := make(map[Interval]recheckOutcome, len(spans))
	for i, s := range spans {
		raw, ok := outputs[keys[i]]
		o, err := parseRecheckStep(raw, ok)
		if err != nil {
			return nil, fmt.Errorf("re-request %d-%d ms: %w", s.StartMs, s.EndMs, err)
		}
		r := recheckOutcome{Status: o.Status}
		if o.Status == recheckOK {
			var res ChunkResult
			if err := readDerived(cfg, recheckObject(cfg, s), &res); err != nil {
				return nil, fmt.Errorf("read re-request %d-%d ms: %w", s.StartMs, s.EndMs, err)
			}
			r.Words = res.Words
		}
		out[s] = r
	}
	return out, nil
}

func saveTranscriptSummary(cfg *common.BasicRunConfig, s TranscriptSummary) {
	common.NewBasicStepConfig(cfg, common.TRANSCRIPT_STEP, func() (string, error) {
		b, _ := json.Marshal(s)
		return string(b), nil
	}).RunStep()
}

// geminiTranscriber calls the Gemini transcription model on an audio span.
type geminiTranscriber struct {
	genaiRunConfig *common.GenaiRunConfig
	conf           cloud.Transcription
	path           string
}

// transcribeCallTimeout bounds one transcription request (a 14-minute chunk
// usually takes about 20 s); a request that hits it is retried.
const transcribeCallTimeout = 5 * time.Minute

// Retry policies for transcription requests. The model's 429s come from shared
// capacity and can last 20 minutes or more, so a main request waits up to 10
// minutes per task attempt (waits start at about 30 s, double, and are capped
// at 2 min); with the job's task retries that covers about 40 minutes. The
// worst case for one request, 10 calls that all time out plus 10 minutes of
// waiting, is about 60 minutes, well inside the 3-hour task timeout.
// The inline completeness re-request inside a chunk step uses the default
// timing and at most 3 attempts; spans it can't finish get a second pass with
// the full policy (see get_transcript).
var (
	transcribeRetryPolicy = cloud.RetryPolicy{Initial: 30 * time.Second, MaxAttempts: 10, Budget: 10 * time.Minute}
	quickRetryPolicy      = cloud.RetryPolicy{MaxAttempts: 3}
)

func (g *geminiTranscriber) Transcribe(ctx context.Context, span Interval, quick bool) (ChunkResult, error) {
	tmp, err := os.CreateTemp("", "chunk-*.mp3")
	if err != nil {
		return ChunkResult{}, err
	}
	name := tmp.Name()
	tmp.Close()
	defer os.Remove(name)
	if _, se, err := runFF(ffmpegPath(), audioArgs, fmt.Sprintf("%.3f", float64(span.StartMs)/1000), fmt.Sprintf("%.3f", float64(span.EndMs)/1000), g.path, name); err != nil {
		return ChunkResult{}, fmt.Errorf("extract audio %d-%d ms: %w: %s", span.StartMs, span.EndMs, err, tail(se, maxStoredErrorBytes))
	}
	audio, err := os.ReadFile(name)
	if err != nil {
		return ChunkResult{}, err
	}
	gc := &genai.GenerateContentConfig{
		AudioTranscriptionConfig: &genai.AudioTranscriptionConfig{
			Mode:          genai.AudioTranscriptionConfigModeVerbatim,
			WordTimestamp: genai.Ptr(true),
			Diarization:   genai.Ptr(g.conf.Diarization),
			LanguageCodes: g.conf.LanguageCodes,
		},
	}
	contents := []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromBytes(audio, "audio/mpeg")}}}
	var resp *genai.GenerateContentResponse
	policy := transcribeRetryPolicy
	if quick {
		policy = quickRetryPolicy
	}
	err = policy.Do(ctx, func(rctx context.Context) error {
		cctx, cancel := context.WithTimeout(rctx, transcribeCallTimeout)
		defer cancel()
		r, callErr := g.genaiRunConfig.GenAIClient.Models.GenerateContent(cctx, g.conf.Model, contents, gc)
		if callErr != nil {
			log.Printf("Transcription request %d-%d ms failed: %v", span.StartMs, span.EndMs, callErr)
			return callErr
		}
		if r == nil || len(r.Candidates) == 0 || r.Candidates[0] == nil {
			// No candidate (for example a blocked prompt) is not "no speech": retry,
			// and if it persists the chunk counts as missing, not as silence.
			log.Printf("Transcription request %d-%d ms returned no candidate: %s", span.StartMs, span.EndMs, noCandidateReason(r))
			return cloud.ErrEmptyResponse
		}
		resp = r
		return nil
	})
	if err != nil {
		return ChunkResult{}, err
	}
	res := ChunkResult{Words: wordsFromResponse(resp, span.StartMs), FinishReason: string(resp.Candidates[0].FinishReason)}
	if u := resp.UsageMetadata; u != nil {
		res.InputTokens, res.OutputTokens = u.PromptTokenCount, u.CandidatesTokenCount
	}
	return res, nil
}

// wordsFromResponse converts a transcription response to absolute-time words.
// A response without content (no speech) yields no words.
func wordsFromResponse(resp *genai.GenerateContentResponse, offsetMs int64) []Word {
	var out []Word
	if resp == nil || len(resp.Candidates) == 0 || resp.Candidates[0] == nil || resp.Candidates[0].Content == nil {
		return out
	}
	for _, p := range resp.Candidates[0].Content.Parts {
		t := p.AudioTranscription
		if t == nil {
			continue
		}
		for _, w := range t.Words {
			if w == nil {
				continue
			}
			// Offsets are protobuf durations such as "1.400s"; a missing or
			// unparsable one becomes -1 and is dropped by the guards.
			out = append(out, Word{
				Text:    w.Word,
				StartMs: offsetMs + parseOffsetMs(w.StartOffset, offsetMs),
				EndMs:   offsetMs + parseOffsetMs(w.EndOffset, offsetMs),
				Speaker: t.SpeakerLabel,
			})
		}
	}
	return out
}

// loadTranscriptDoc returns the stored transcript document and summary, or a
// nil document when there is no usable transcript (partial transcripts are usable).
func loadTranscriptDoc(cfg *common.BasicRunConfig) (*Transcript, TranscriptSummary) {
	var s TranscriptSummary
	out := cfg.GetStepsOutput([]string{common.TRANSCRIPT_STEP})[common.TRANSCRIPT_STEP]
	if out == "" || json.Unmarshal([]byte(out), &s) != nil {
		return nil, s
	}
	if s.Status != TranscriptOK && s.Status != TranscriptPartial {
		return nil, s
	}
	var t Transcript
	if err := readDerived(cfg, derivedObject("transcripts", cfg), &t); err != nil {
		log.Printf("Warning: could not read transcript %s: %v", s.URI, err)
		return nil, s
	}
	return &t, s
}

// loadTranscript returns the stored utterances and summary, or nil utterances
// when there is no usable transcript (partial transcripts are usable).
func loadTranscript(cfg *common.BasicRunConfig) ([]Utterance, TranscriptSummary) {
	t, s := loadTranscriptDoc(cfg)
	if t == nil {
		return nil, s
	}
	return t.Utterances, s
}

// parseOffsetMs parses a duration string like "1.400s"; on failure it returns a
// value that makes the absolute time negative so the word is dropped.
func parseOffsetMs(s string, offsetMs int64) int64 {
	d, err := time.ParseDuration(s)
	if err != nil {
		return -offsetMs - 1
	}
	return d.Milliseconds()
}

// noCandidateReason describes a response without candidates: its block reason, if any.
func noCandidateReason(r *genai.GenerateContentResponse) string {
	if r == nil {
		return "nil response"
	}
	if r.PromptFeedback != nil && r.PromptFeedback.BlockReason != "" {
		return fmt.Sprintf("blockReason=%s", r.PromptFeedback.BlockReason)
	}
	return "no candidates"
}

// maxStoredErrorBytes caps error text stored in step metadata and logs.
const maxStoredErrorBytes = 300

// tail returns the last n bytes of s (it may split a multi-byte character).
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
