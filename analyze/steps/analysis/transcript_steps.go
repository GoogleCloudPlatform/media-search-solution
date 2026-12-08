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
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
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
	Status     string      `json:"status"` // ok, no_audio, failed, disabled
	URI        string      `json:"uri,omitempty"`
	Words      int         `json:"words"`
	Utterances int         `json:"utterances"`
	HasSpeech  bool        `json:"has_speech"`
	Guards     GuardReport `json:"guards"`
	Error      string      `json:"error,omitempty"`
}

// CandidateData is stored at _derived/boundaries/<object>.json.
type CandidateData struct {
	CutsMs   []int64    `json:"cuts_ms"`
	Silences []Interval `json:"silences"`
}

const (
	probeArgs   = "-v error -show_entries stream=codec_type,r_frame_rate:format=duration -of json %s"
	audioArgs   = "-v error -y -ss %s -to %s -i %s -vn -ac 1 -ar 16000 -b:a 64k %s"
	cutArgs     = "-v info -i %s -an -vf %s -f null -"
	silenceArgs = "-v info -i %s -vn -af %s -f null -"
)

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
	ptsRe          = regexp.MustCompile(`pts_time:([0-9.]+)`)
	silenceStartRe = regexp.MustCompile(`silence_start: (-?[0-9.eE+-]+)`)
	silenceEndRe   = regexp.MustCompile(`silence_end: (-?[0-9.eE+-]+)`)
)

func get_boundary_candidates(genaiRunConfig *common.GenaiRunConfig) {
	cfg := &genaiRunConfig.BasicRunConfig
	seg := segmentationDefaults(genaiRunConfig.CloudConfig.Segmentation)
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
				_, se, err := runFF(ffmpegPath(), cutArgs, path, fmt.Sprintf("scale=320:-2,select=gt(scene\\,%s),showinfo", seg.SceneThreshold))
				if err != nil {
					cutErr = fmt.Errorf("cut detection: %w", err)
					return
				}
				data.CutsMs = parseCuts(se)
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
		b, _ := json.Marshal(map[string]any{"uri": uri, "cuts": len(data.CutsMs), "silences": len(data.Silences)})
		return string(b), nil
	})
	step.RunStep()
}

func parseCuts(stderr string) []int64 {
	out := []int64{}
	for _, m := range ptsRe.FindAllStringSubmatch(stderr, -1) {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil { // if NO error
			out = append(out, int64(v*1000))
		}
	}
	return out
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

func get_transcript(genaiRunConfig *common.GenaiRunConfig) {
	cfg := &genaiRunConfig.BasicRunConfig
	step := common.NewBasicStepConfig(cfg, common.TRANSCRIPT_STEP, func() (string, error) {
		summary := transcribe(genaiRunConfig)
		if summary.Status == "failed" {
			// The transcript is optional: log and continue the pipeline without it.
			log.Printf("Warning: transcript step failed, continuing without a transcript: %s", summary.Error)
		}
		b, _ := json.Marshal(summary)
		return string(b), nil
	})
	step.RunStep()
}

func transcribe(genaiRunConfig *common.GenaiRunConfig) TranscriptSummary {
	cfg := &genaiRunConfig.BasicRunConfig
	conf := transcriptionDefaults(genaiRunConfig.CloudConfig.Transcription)
	probe, err := loadProbe(cfg)
	if err != nil {
		return TranscriptSummary{Status: "failed", Error: err.Error()}
	}
	if !probe.HasAudio {
		return TranscriptSummary{Status: "no_audio"}
	}
	path, err := inputPath(cfg)
	if err != nil {
		return TranscriptSummary{Status: "failed", Error: err.Error()}
	}
	var silences []Interval
	var cand CandidateData
	if err := readDerived(cfg, derivedObject("boundaries", cfg), &cand); err == nil { // if NO error: silences are optional
		silences = cand.Silences
	}
	maxMs := int64(conf.MaxChunkSeconds) * 1000
	overlapMs := int64(conf.OverlapSeconds) * 1000
	chunks := planAudioChunks(probe.DurationMs, maxMs, overlapMs, silences)

	words := make([][]Word, len(chunks))
	errs := make([]error, len(chunks))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, c := range chunks {
		wg.Add(1)
		go func(i int, c Interval) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			words[i], errs[i] = transcribeChunk(genaiRunConfig, conf.Model, conf.LanguageCodes, conf.Diarization, path, c)
		}(i, c)
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return TranscriptSummary{Status: "failed", Error: e.Error()}
		}
	}

	var report GuardReport
	stitched := stitchChunks(chunks, words, &report)
	clean := applyGuards(stitched, probe.DurationMs, &report)
	t := Transcript{
		Media:      "gs://" + cfg.InputBucket + "/" + cfg.InputFile,
		Model:      conf.Model,
		DurationMs: probe.DurationMs,
		HasSpeech:  !report.TooLittleText,
		Chunks:     chunks,
		Guards:     report,
		Words:      clean,
	}
	if t.HasSpeech {
		t.Utterances = buildUtterances(clean)
	}
	uri, err := writeDerived(cfg, derivedObject("transcripts", cfg), t)
	if err != nil {
		return TranscriptSummary{Status: "failed", Error: err.Error()}
	}
	return TranscriptSummary{Status: "ok", URI: uri, Words: len(clean), Utterances: len(t.Utterances), HasSpeech: t.HasSpeech, Guards: report}
}

func transcribeChunk(genaiRunConfig *common.GenaiRunConfig, model string, langs []string, diarize bool, path string, c Interval) ([]Word, error) {
	tmp, err := os.CreateTemp("", "chunk-*.mp3")
	if err != nil {
		return nil, err
	}
	name := tmp.Name()
	tmp.Close()
	defer os.Remove(name)
	if _, se, err := runFF(ffmpegPath(), audioArgs, fmt.Sprintf("%.3f", float64(c.StartMs)/1000), fmt.Sprintf("%.3f", float64(c.EndMs)/1000), path, name); err != nil {
		return nil, fmt.Errorf("extract audio %d-%d ms: %w: %s", c.StartMs, c.EndMs, err, tail(se, 300))
	}
	audio, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	gc := &genai.GenerateContentConfig{
		AudioTranscriptionConfig: &genai.AudioTranscriptionConfig{
			Mode:          genai.AudioTranscriptionConfigModeVerbatim,
			WordTimestamp: genai.Ptr(true),
			Diarization:   genai.Ptr(diarize),
			LanguageCodes: langs,
		},
	}
	contents := []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromBytes(audio, "audio/mpeg")}}}
	const attempts = 5
	var resp *genai.GenerateContentResponse
	for attempt := 0; attempt < attempts; attempt++ {
		ctx, cancel := context.WithTimeout(genaiRunConfig.Ctx, 10*time.Minute)
		resp, err = genaiRunConfig.GenAIClient.Models.GenerateContent(ctx, model, contents, gc)
		cancel()
		if err == nil { // if NO error
			break
		}
		log.Printf("transcription attempt %d for %d-%d ms failed: %v", attempt+1, c.StartMs, c.EndMs, err)
		if attempt < attempts-1 {
			time.Sleep(time.Duration(10*(attempt+1)) * time.Second)
		}
	}
	if err != nil {
		return nil, err
	}
	return wordsFromResponse(resp, c.StartMs), nil
}

// wordsFromResponse converts a transcription response to absolute-time words.
// A response without content (no speech) yields no words.
func wordsFromResponse(resp *genai.GenerateContentResponse, offsetMs int64) []Word {
	var out []Word
	if resp == nil || len(resp.Candidates) == 0 || resp.Candidates[0].Content == nil {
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

// loadTranscript returns the stored utterances, or nil when there is no usable transcript.
func loadTranscript(cfg *common.BasicRunConfig) ([]Utterance, string) {
	out := cfg.GetStepsOutput([]string{common.TRANSCRIPT_STEP})[common.TRANSCRIPT_STEP]
	if out == "" {
		return nil, ""
	}
	var s TranscriptSummary
	if json.Unmarshal([]byte(out), &s) != nil || s.Status != "ok" {
		return nil, ""
	}
	var t Transcript
	if err := readDerived(cfg, derivedObject("transcripts", cfg), &t); err != nil {
		log.Printf("Warning: could not read transcript %s: %v", s.URI, err)
		return nil, ""
	}
	return t.Utterances, s.URI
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

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
