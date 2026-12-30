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
	"context"
	"fmt"
	"log"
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
	Status     string      `json:"status"`
	Coverage   float64     `json:"coverage"`
	Gaps       []Interval  `json:"gaps,omitempty"`
	NonSpeech  []Interval  `json:"non_speech,omitempty"`
	Unchecked  []Interval  `json:"unchecked,omitempty"` // re-requests that failed; the main transcription is kept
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
// Each chunk keeps the words that start on its side of the overlap midpoint.
// Only across a seam, the first kept word of a chunk is dropped when it repeats
// the last kept word of the previous chunk within seamDuplicateMs; repeats
// inside a chunk ("move, move") are real speech and stay. Words with broken
// times are counted in report.BrokenTimes here, because the midpoint filter
// would otherwise drop them silently. A missing chunk has no words.
func stitchChunks(chunks []Interval, words [][]Word, report *GuardReport) []Word {
	var out []Word
	for i, c := range chunks {
		firstInChunk := true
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
			if firstInChunk && i > 0 {
				if n := len(out); n > 0 && strings.EqualFold(out[n-1].Text, w.Text) && abs64(out[n-1].StartMs-w.StartMs) < seamDuplicateMs {
					report.Duplicates++
					continue
				}
			}
			firstInChunk = false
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

// transcriptPromptBlock renders the speech in [startMs, endMs) for appending to
// the summary or segment prompt, with times relative to originMs: the time
// origin of the request (see mediaTimeMs), at or before startMs.
func transcriptPromptBlock(utts []Utterance, originMs, startMs, endMs int64, forSegment bool) string {
	us := utterancesIn(utts, startMs, endMs)
	if len(us) == 0 {
		return "\n\nTranscript of the speech in this media: (no speech detected)\n"
	}
	var b strings.Builder
	b.WriteString("\n\nTranscript of the speech in this media (times are relative to the start of the provided media, mm:ss.mmm; speaker labels are unverified):\n")
	for _, u := range us {
		s, e := modelTimeMs(originMs, u.StartMs), modelTimeMs(originMs, min(u.EndMs, endMs))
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

func wordMidMs(w Word) int64 {
	return w.StartMs + (w.EndMs-w.StartMs)/2
}

func wordInUtterance(w Word, u Utterance) bool {
	if w.Speaker != u.Speaker {
		return false
	}
	return w.StartMs >= u.StartMs && w.EndMs <= u.EndMs
}

type indexedShotWord struct {
	ord       int
	text      string
	startMs   int64
	endMs     int64
	mid       int64
	speaker   string
	minUttMid int64
	maxUttMid int64
}

// shotTranscriptIndex precomputes each non-blank word's midpoint and the min/max
// word midpoints across any non-blank utterance containing it in a single sweep,
// allowing O(log W + words_in_shot) binary-searched slicing per shot.
type shotTranscriptIndex struct {
	byMid []indexedShotWord
}

func newShotTranscriptIndex(words []Word, utts []Utterance) *shotTranscriptIndex {
	ws := make([]indexedShotWord, 0, len(words))
	for _, w := range words {
		trimmed := strings.TrimSpace(w.Text)
		if trimmed == "" {
			continue
		}
		mid := wordMidMs(w)
		ws = append(ws, indexedShotWord{
			ord:       len(ws),
			text:      trimmed,
			startMs:   w.StartMs,
			endMs:     w.EndMs,
			mid:       mid,
			speaker:   w.Speaker,
			minUttMid: mid,
			maxUttMid: mid,
		})
	}
	if len(ws) == 0 {
		return &shotTranscriptIndex{}
	}

	var candUtts []Utterance
	uttsSorted := true
	for _, u := range utts {
		if strings.TrimSpace(u.Text) == "" {
			continue
		}
		if len(candUtts) > 0 && u.StartMs < candUtts[len(candUtts)-1].StartMs {
			uttsSorted = false
		}
		candUtts = append(candUtts, u)
	}
	if len(candUtts) > 0 {
		if !uttsSorted {
			sort.Slice(candUtts, func(i, j int) bool { return candUtts[i].StartMs < candUtts[j].StartMs })
		}
		wordOrder := make([]int, len(ws))
		wordsSorted := true
		for i := range ws {
			wordOrder[i] = i
			if i > 0 && ws[i].startMs < ws[i-1].startMs {
				wordsSorted = false
			}
		}
		if !wordsSorted {
			sort.Slice(wordOrder, func(i, j int) bool { return ws[wordOrder[i]].startMs < ws[wordOrder[j]].startMs })
		}

		type activeUtt struct {
			u       Utterance
			wordIdx []int
			minMid  int64
			maxMid  int64
		}
		flushUtt := func(a *activeUtt) {
			for _, wi := range a.wordIdx {
				if a.minMid < ws[wi].minUttMid {
					ws[wi].minUttMid = a.minMid
				}
				if a.maxMid > ws[wi].maxUttMid {
					ws[wi].maxUttMid = a.maxMid
				}
			}
		}

		var active []activeUtt
		uPos := 0
		for _, wi := range wordOrder {
			w := ws[wi]
			for uPos < len(candUtts) && candUtts[uPos].StartMs <= w.startMs {
				if candUtts[uPos].EndMs >= w.startMs {
					active = append(active, activeUtt{u: candUtts[uPos]})
				}
				uPos++
			}
			keep := active[:0]
			for i := range active {
				if active[i].u.EndMs < w.startMs {
					flushUtt(&active[i])
					continue
				}
				keep = append(keep, active[i])
			}
			active = keep

			rawWord := Word{StartMs: w.startMs, EndMs: w.endMs, Speaker: w.speaker}
			for i := range active {
				if !wordInUtterance(rawWord, active[i].u) {
					continue
				}
				if len(active[i].wordIdx) == 0 {
					active[i].minMid, active[i].maxMid = w.mid, w.mid
				} else {
					if w.mid < active[i].minMid {
						active[i].minMid = w.mid
					}
					if w.mid > active[i].maxMid {
						active[i].maxMid = w.mid
					}
				}
				active[i].wordIdx = append(active[i].wordIdx, wi)
			}
		}
		for i := range active {
			flushUtt(&active[i])
		}
	}

	sort.SliceStable(ws, func(i, j int) bool { return ws[i].mid < ws[j].mid })
	return &shotTranscriptIndex{byMid: ws}
}

func (idx *shotTranscriptIndex) slice(startMs, endMs int64, includeEnd bool) (text string, continuesPrev, continuesNext bool) {
	if idx == nil || endMs <= startMs || len(idx.byMid) == 0 {
		return "", false, false
	}
	lo := sort.Search(len(idx.byMid), func(i int) bool { return idx.byMid[i].mid >= startMs })
	hi := sort.Search(len(idx.byMid), func(i int) bool {
		if includeEnd {
			return idx.byMid[i].mid > endMs
		}
		return idx.byMid[i].mid >= endMs
	})
	if lo >= hi {
		return "", false, false
	}
	matched := idx.byMid[lo:hi]
	needsSort := false
	for i := 1; i < len(matched); i++ {
		if matched[i].ord < matched[i-1].ord {
			needsSort = true
			break
		}
	}
	if needsSort {
		cp := make([]indexedShotWord, len(matched))
		copy(cp, matched)
		sort.Slice(cp, func(i, j int) bool { return cp[i].ord < cp[j].ord })
		matched = cp
	}
	parts := make([]string, len(matched))
	for i, w := range matched {
		parts[i] = w.text
		if w.minUttMid < startMs {
			continuesPrev = true
		}
		if w.maxUttMid > endMs || (!includeEnd && w.maxUttMid == endMs) {
			continuesNext = true
		}
	}
	return strings.Join(parts, " "), continuesPrev, continuesNext
}

// sliceShotTranscript assigns every non-blank word whose midpoint falls inside
// [startMs, endMs) (or [startMs, endMs] when includeEnd is true, for the final
// shot so a trailing word whose midpoint lands on endMs is not dropped) and
// joins them with single spaces.
//
// continuesPrev is true when at least one non-empty utterance contains both a
// non-blank word assigned strictly before startMs and one assigned to this shot.
// continuesNext is true symmetrically when at least one non-empty utterance
// contains both a non-blank word assigned to this shot and one assigned after it.
// Note: if a brief wordless shot sits between two halves of an utterance, that
// shot returns ("", false, false) while the flanking shots keep continuesNext
// and continuesPrev set, so callers must not assume adjacent shots always have
// matching continuation flags.
// Returns ("", false, false) when endMs <= startMs or no words fall in the shot.
func sliceShotTranscript(words []Word, utts []Utterance, startMs, endMs int64, includeEnd bool) (text string, continuesPrev, continuesNext bool) {
	if endMs <= startMs || len(words) == 0 {
		return "", false, false
	}
	return newShotTranscriptIndex(words, utts).slice(startMs, endMs, includeEnd)
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// ---- Completeness and chunk assembly ----

const (
	completenessGapMs = 60_000 // a longer stretch without words is checked once
	minRerequestMs    = 2_000  // shorter spans aren't worth a request
	finishStop        = "STOP" // genai.FinishReasonStop
)

// ChunkResult is one transcription request's output (absolute times).
type ChunkResult struct {
	Words        []Word     `json:"words"`
	FinishReason string     `json:"finish_reason"`
	InputTokens  int32      `json:"input_tokens"`
	OutputTokens int32      `json:"output_tokens"`
	Rerequests   int        `json:"rerequests"`
	NonSpeech    []Interval `json:"non_speech,omitempty"` // re-requested spans that still had no words
	Unchecked    []Interval `json:"unchecked,omitempty"`  // spans whose re-request failed
}

// transcriber transcribes one span of the media. quick is true for the inline
// completeness re-request inside a chunk step, which uses short retries; spans
// it leaves unchecked get a second pass with the full retry window.
type transcriber interface {
	Transcribe(ctx context.Context, span Interval, quick bool) (ChunkResult, error)
}

// suspiciousSpans returns the parts of chunk c to request again: everything
// after the last word when the request didn't finish with STOP, and stretches
// longer than completenessGapMs without words (at the start, between words or
// before the end) that detected silences don't explain (cover less than half).
func suspiciousSpans(c Interval, words []Word, finishReason string, silences []Interval) []Interval {
	var out []Interval
	last := c.StartMs
	for _, w := range words {
		if w.StartMs < c.StartMs || w.StartMs >= c.EndMs {
			continue
		}
		if g := (Interval{last, w.StartMs}); g.EndMs-g.StartMs > completenessGapMs && !explainedBySilence(g, silences) {
			out = append(out, g)
		}
		if w.EndMs > last {
			last = w.EndMs
		}
	}
	tailSpan := Interval{last, c.EndMs}
	tailLong := tailSpan.EndMs-tailSpan.StartMs > completenessGapMs && !explainedBySilence(tailSpan, silences)
	if (!finishedNormally(finishReason) || tailLong) && tailSpan.EndMs-tailSpan.StartMs >= minRerequestMs {
		out = append(out, tailSpan)
	}
	return out
}

// finishedNormally reports whether a request ended with STOP; an empty finish
// reason (not reported) counts as STOP.
func finishedNormally(finishReason string) bool {
	return finishReason == "" || finishReason == finishStop
}

// wordsIn counts the words that start inside c.
func wordsIn(words []Word, c Interval) int {
	n := 0
	for _, w := range words {
		if w.StartMs >= c.StartMs && w.StartMs < c.EndMs {
			n++
		}
	}
	return n
}

func explainedBySilence(span Interval, silences []Interval) bool {
	var covered int64
	for _, s := range silences {
		lo, hi := max(s.StartMs, span.StartMs), min(s.EndMs, span.EndMs)
		if hi > lo {
			covered += hi - lo
		}
	}
	return 2*covered >= span.EndMs-span.StartMs
}

// transcribeComplete transcribes chunk c and re-requests suspicious spans once.
// Words from a re-request are merged in; a span that still has no words is
// accepted as non-speech. A chunk that finished normally without any words
// (music or ambience without speech) is recorded as non-speech and isn't
// re-requested: that would only pay for the same audio again. A chunk with even
// a few words is still checked, so speech cut off early is requested again.
// Re-requests are best effort: if one fails, the main transcription is kept and
// the span is recorded as unchecked. Only an error from the main request (or a
// cancelled context) is returned, so the caller retries the chunk later.
func transcribeComplete(ctx context.Context, tr transcriber, c Interval, silences []Interval) (ChunkResult, error) {
	res, err := tr.Transcribe(ctx, c, false)
	if err != nil {
		return res, err
	}
	if wordsIn(res.Words, c) == 0 && finishedNormally(res.FinishReason) {
		res.NonSpeech = append(res.NonSpeech, c)
		return res, nil
	}
	for _, span := range suspiciousSpans(c, res.Words, res.FinishReason, silences) {
		extra, err := tr.Transcribe(ctx, span, true)
		res.Rerequests++
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return res, cerr
			}
			log.Printf("Re-request %d-%d ms failed; keeping the chunk without it: %v", span.StartMs, span.EndMs, err)
			res.Unchecked = append(res.Unchecked, span)
			continue
		}
		res.InputTokens += extra.InputTokens
		res.OutputTokens += extra.OutputTokens
		var added []Word
		for _, w := range extra.Words {
			if w.StartMs >= span.StartMs && w.StartMs < span.EndMs {
				added = append(added, w)
			}
		}
		if len(added) == 0 {
			res.NonSpeech = append(res.NonSpeech, span)
			continue
		}
		res.Words = append(res.Words, added...)
		sort.SliceStable(res.Words, func(i, j int) bool { return res.Words[i].StartMs < res.Words[j].StartMs })
	}
	return res, nil
}

// Transcript statuses.
const (
	TranscriptOK      = "ok"
	TranscriptPartial = "partial"
	TranscriptFailed  = "failed"
	TranscriptNoAudio = "no_audio"
)

// chunkOutcome is a finished chunk step: its words, or Missing when it couldn't be transcribed.
type chunkOutcome struct {
	Interval
	Missing   bool
	Words     []Word
	NonSpeech []Interval
	Unchecked []Interval
}

// assembledTranscript is the stitched result of all chunk steps.
type assembledTranscript struct {
	Words     []Word
	Report    GuardReport
	Status    string
	Coverage  float64    // share of the media whose transcript is complete: not in a gap or an unchecked span
	Gaps      []Interval // media owned by missing chunks
	NonSpeech []Interval
	Unchecked []Interval // spans that still couldn't be re-requested after the second pass
}

// Second-pass (recheck) outcomes for a span left unchecked by its chunk step.
const (
	recheckOK        = "ok"         // words found and merged into the chunk
	recheckNonSpeech = "non_speech" // re-requested, no words: accepted as non-speech
	recheckUnchecked = "unchecked"  // still failing on the last task attempt
)

// recheckOutcome is the result of a second-pass step for one span.
type recheckOutcome struct {
	Status string
	Words  []Word
}

// applyRechecks merges second-pass results into a chunk: words found in an
// unchecked span are added, a span without words becomes non-speech, and a
// span without a usable result stays unchecked.
func applyRechecks(o chunkOutcome, results map[Interval]recheckOutcome) chunkOutcome {
	var still []Interval
	for _, span := range o.Unchecked {
		r, ok := results[span]
		switch {
		case ok && r.Status == recheckOK:
			for _, w := range r.Words {
				if w.StartMs >= span.StartMs && w.StartMs < span.EndMs {
					o.Words = append(o.Words, w)
				}
			}
		case ok && r.Status == recheckNonSpeech:
			o.NonSpeech = append(o.NonSpeech, span)
		default:
			still = append(still, span)
		}
	}
	sort.SliceStable(o.Words, func(i, j int) bool { return o.Words[i].StartMs < o.Words[j].StartMs })
	o.Unchecked = still
	return o
}

// assembleTranscript stitches the chunks that finished and reports the parts
// owned by missing chunks. Unchecked spans may hold speech that was never
// transcribed, so they count against coverage like gaps, and any unchecked
// time makes the transcript partial.
func assembleTranscript(chunks []chunkOutcome, durationMs int64) assembledTranscript {
	var a assembledTranscript
	intervals := make([]Interval, len(chunks))
	words := make([][]Word, len(chunks))
	missing := 0
	var gapMs, uncheckedMs int64
	for i, c := range chunks {
		intervals[i] = c.Interval
		a.NonSpeech = append(a.NonSpeech, c.NonSpeech...)
		lo, hi := c.StartMs, c.EndMs // the part of the media this chunk owns
		if i > 0 {
			lo = (chunks[i-1].EndMs + c.StartMs) / 2
		}
		if i < len(chunks)-1 {
			hi = (c.EndMs + chunks[i+1].StartMs) / 2
		}
		if !c.Missing {
			words[i] = c.Words
			for _, u := range c.Unchecked {
				a.Unchecked = append(a.Unchecked, u)
				if s, e := max(u.StartMs, lo), min(u.EndMs, hi); e > s {
					uncheckedMs += e - s
				}
			}
			continue
		}
		missing++
		if n := len(a.Gaps); n > 0 && a.Gaps[n-1].EndMs == lo {
			a.Gaps[n-1].EndMs = hi
		} else {
			a.Gaps = append(a.Gaps, Interval{lo, hi})
		}
		gapMs += hi - lo
	}
	a.Words = applyGuards(stitchChunks(intervals, words, &a.Report), durationMs, &a.Report)
	switch {
	case len(chunks) == 0 || missing == len(chunks):
		a.Status = TranscriptFailed
	case missing > 0 || uncheckedMs > 0:
		a.Status = TranscriptPartial
	default:
		a.Status = TranscriptOK
	}
	if durationMs > 0 && a.Status != TranscriptFailed {
		a.Coverage = 1 - float64(gapMs+uncheckedMs)/float64(durationMs)
	}
	return a
}
