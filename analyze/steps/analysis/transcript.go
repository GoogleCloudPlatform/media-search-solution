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

// Pure transcript helpers (no I/O): audio chunk planning, stitching, guards,
// utterance building and prompt formatting.

import (
	"fmt"
	"sort"
	"strings"
)

// Word is one transcribed word with absolute times in milliseconds.
type Word struct {
	Text    string `json:"text"`
	StartMs int64  `json:"start_ms"`
	EndMs   int64  `json:"end_ms"`
	Speaker string `json:"speaker,omitempty"`
}

// Utterance is a run of words from one speaker without a long pause.
type Utterance struct {
	ID      string `json:"id"`
	StartMs int64  `json:"start_ms"`
	EndMs   int64  `json:"end_ms"`
	Speaker string `json:"speaker,omitempty"`
	Text    string `json:"text"`
}

// Interval is a closed-open time range in milliseconds.
type Interval struct {
	StartMs int64 `json:"start_ms"`
	EndMs   int64 `json:"end_ms"`
}

// GuardReport counts what the deterministic checks dropped or flagged.
type GuardReport struct {
	BrokenTimes   int  `json:"broken_times"`    // missing/negative/inverted or > 3 s long
	PastEnd       int  `json:"past_end"`        // started at or after the media end
	Duplicates    int  `json:"duplicates"`      // dropped at chunk seams
	TooLittleText bool `json:"too_little_text"` // fewer than minSpeechWords words
	Speakers      int  `json:"speakers"`        // distinct labels (unverified)
}

// Transcript is the stored transcript document.
type Transcript struct {
	Media      string      `json:"media"`
	Model      string      `json:"model"`
	DurationMs int64       `json:"duration_ms"`
	HasSpeech  bool        `json:"has_speech"`
	Chunks     []Interval  `json:"chunks"`
	Guards     GuardReport `json:"guards"`
	Words      []Word      `json:"words"`
	Utterances []Utterance `json:"utterances"`
}

const (
	minSpeechWords  = 3
	maxWordMs       = 3000
	utteranceGapMs  = 350
	sentenceGapMs   = 150
	seamDuplicateMs = 200
	silenceSearchMs = 60000
)

// planAudioChunks splits [0, durationMs) into chunks of at most maxMs with
// overlapMs of overlap. Each cut is placed at the midpoint of the longest
// silence in the minute before the target, so seams rarely fall inside speech.
func planAudioChunks(durationMs, maxMs, overlapMs int64, silences []Interval) []Interval {
	if overlapMs < 0 {
		overlapMs = 0
	}
	if durationMs <= maxMs || maxMs <= overlapMs {
		return []Interval{{0, durationMs}}
	}
	var out []Interval
	start := int64(0)
	for start+maxMs < durationMs {
		target := start + maxMs - overlapMs/2
		mid := target
		best := int64(-1)
		for _, s := range silences {
			m := (s.StartMs + s.EndMs) / 2
			if m >= target-silenceSearchMs && m <= target && m > start+overlapMs && s.EndMs-s.StartMs > best {
				best, mid = s.EndMs-s.StartMs, m
			}
		}
		// mid <= target, so end <= start+maxMs < durationMs: no clamp needed.
		out = append(out, Interval{start, mid + overlapMs/2})
		start = mid - overlapMs/2
	}
	return append(out, Interval{start, durationMs})
}

// stitchChunks merges per-chunk words (already shifted to absolute times).
// Each chunk keeps the words that start on its side of the overlap midpoint;
// identical words within seamDuplicateMs across a seam are dropped. Words with
// broken times are counted in report.BrokenTimes here, because the midpoint
// filter would otherwise drop them silently.
func stitchChunks(chunks []Interval, words [][]Word, report *GuardReport) []Word {
	var out []Word
	for i, c := range chunks {
		lo, hi := int64(-1<<62), int64(1<<62)
		if i > 0 {
			lo = (chunks[i-1].EndMs + c.StartMs) / 2
		}
		if i < len(chunks)-1 {
			hi = (c.EndMs + chunks[i+1].StartMs) / 2
		}
		for _, w := range words[i] {
			if brokenTimes(w) {
				report.BrokenTimes++
				continue
			}
			if w.StartMs < lo || w.StartMs >= hi {
				continue
			}
			if n := len(out); n > 0 && strings.EqualFold(out[n-1].Text, w.Text) && abs64(out[n-1].StartMs-w.StartMs) < seamDuplicateMs {
				report.Duplicates++
				continue
			}
			out = append(out, w)
		}
	}
	return out
}

// applyGuards drops words with broken or out-of-range times and records counts.
func applyGuards(words []Word, durationMs int64, report *GuardReport) []Word {
	out := words[:0:0]
	speakers := map[string]bool{}
	for _, w := range words {
		switch {
		case brokenTimes(w):
			report.BrokenTimes++
		case w.StartMs >= durationMs:
			report.PastEnd++
		default:
			if w.EndMs > durationMs {
				w.EndMs = durationMs
			}
			out = append(out, w)
			if w.Speaker != "" {
				speakers[w.Speaker] = true
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartMs < out[j].StartMs })
	report.Speakers = len(speakers)
	report.TooLittleText = len(out) < minSpeechWords
	return out
}

// brokenTimes reports a missing (negative), inverted or implausibly long word time.
func brokenTimes(w Word) bool {
	return w.StartMs < 0 || w.EndMs < w.StartMs || w.EndMs-w.StartMs > maxWordMs
}

// buildUtterances groups words: a new utterance starts on a speaker change, a
// pause of utteranceGapMs or more, or a shorter pause after sentence-final punctuation.
func buildUtterances(words []Word) []Utterance {
	var out []Utterance
	for _, w := range words {
		if n := len(out); n > 0 {
			u := &out[n-1]
			gap := w.StartMs - u.EndMs
			sentenceEnd := strings.HasSuffix(u.Text, ".") || strings.HasSuffix(u.Text, "?") || strings.HasSuffix(u.Text, "!")
			if gap < utteranceGapMs && w.Speaker == u.Speaker && !(sentenceEnd && gap >= sentenceGapMs) {
				u.Text += " " + w.Text
				if w.EndMs > u.EndMs {
					u.EndMs = w.EndMs
				}
				continue
			}
		}
		out = append(out, Utterance{StartMs: w.StartMs, EndMs: w.EndMs, Speaker: w.Speaker, Text: w.Text})
	}
	for i := range out {
		out[i].ID = fmt.Sprintf("U%d", i+1)
	}
	return out
}

// utterancesIn returns utterances overlapping [startMs, endMs).
func utterancesIn(utts []Utterance, startMs, endMs int64) []Utterance {
	var out []Utterance
	for _, u := range utts {
		if u.EndMs > startMs && u.StartMs < endMs {
			out = append(out, u)
		}
	}
	return out
}

// insideUtterance reports whether t falls strictly inside an utterance (with guardMs margin).
func insideUtterance(t int64, utts []Utterance, guardMs int64) bool {
	for _, u := range utts {
		if u.StartMs+guardMs < t && t < u.EndMs-guardMs {
			return true
		}
	}
	return false
}

// formatClock renders ms as mm:ss.mmm (minutes may exceed 59).
func formatClock(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	return fmt.Sprintf("%02d:%06.3f", ms/60000, float64(ms%60000)/1000)
}

// transcriptPromptBlock renders the speech in [startMs, endMs) with times
// relative to startMs, for appending to the summary or segment prompt.
func transcriptPromptBlock(utts []Utterance, startMs, endMs int64, forSegment bool) string {
	us := utterancesIn(utts, startMs, endMs)
	if len(us) == 0 {
		return "\n\nTranscript of the speech in this media: (no speech detected)\n"
	}
	var b strings.Builder
	b.WriteString("\n\nTranscript of the speech in this media (times are relative to the start of the provided media, mm:ss.mmm; speaker labels are unverified):\n")
	for _, u := range us {
		s, e := u.StartMs-startMs, u.EndMs-startMs
		if e > endMs-startMs {
			e = endMs - startMs
		}
		spk := u.Speaker
		if spk == "" {
			spk = "spk"
		}
		fmt.Fprintf(&b, "[%s-%s] %s: %s\n", formatClock(s), formatClock(e), spk, u.Text)
	}
	if forSegment {
		b.WriteString("\nUse the transcript for dialogue: quote spoken lines from it, and treat voice-over as audio rather than on-screen action.\n")
	} else {
		b.WriteString("\nUse the transcript as context: never end a scene in the middle of an utterance, and prefer scene breaks where the conversation, topic or location changes.\n")
	}
	return b.String()
}

// transcriptText joins the utterance text inside [startMs, endMs).
func transcriptText(utts []Utterance, startMs, endMs int64) string {
	var parts []string
	for _, u := range utterancesIn(utts, startMs, endMs) {
		parts = append(parts, u.Text)
	}
	return strings.Join(parts, " ")
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}
