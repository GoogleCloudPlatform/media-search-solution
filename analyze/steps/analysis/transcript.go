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
	"unicode"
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
	Duplicates    int  `json:"duplicates"`      // dropped at chunk seams or as overlapping identical words
	Repetitions   int  `json:"repetitions"`     // dropped as runaway repetition loops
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
	Unchecked  []Interval  `json:"unchecked,omitempty"` // re-requests that failed or still looped; the main transcription is kept
	HasSpeech  bool        `json:"has_speech"`
	Chunks     []Interval  `json:"chunks"`
	Guards     GuardReport `json:"guards"`
	Words      []Word      `json:"words"`
	Utterances []Utterance `json:"utterances"`
}

const (
	minSpeechWords     = 3
	maxWordMs          = 3000
	utteranceGapMs     = 350
	sentenceGapMs      = 150
	seamDuplicateMs    = 200
	overlapDuplicateMs = 100 // max start-time delta for collapsing overlapping identical words
	silenceSearchMs    = 60000

	repetitionRunMinWords   = 15   // consecutive identical normalized non-empty words
	repetitionNgramMinN     = 2    // shortest repeated phrase length
	repetitionNgramMaxN     = 5    // longest repeated phrase length
	repetitionNgramMinCount = 12   // consecutive repeats of an n-gram
	repetitionMaxGapMs      = 2000 // longer pause between words breaks a repetition run
	repetitionBurstWindowMs = 1000 // sliding window for zero-duration word bursts
	repetitionBurstMaxWords = 20   // more than this many zero-duration words in a window is flagged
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
				if n := len(out); n > 0 {
					prevNorm, curNorm := normalizeWord(out[n-1].Text), normalizeWord(w.Text)
					if prevNorm != "" && prevNorm == curNorm && abs64(out[n-1].StartMs-w.StartMs) < seamDuplicateMs {
						report.Duplicates++
						continue
					}
				}
			}
			firstInChunk = false
			out = append(out, w)
		}
	}
	return out
}

// applyGuards drops broken or past-end timestamps, collapses overlapping
// duplicate words, removes runaway repetition loops, and records counts.
func applyGuards(words []Word, durationMs int64, report *GuardReport) []Word {
	out, _ := applyGuardsWithSpans(words, durationMs, report)
	return out
}

func applyGuardsWithSpans(words []Word, durationMs int64, report *GuardReport) ([]Word, []Interval) {
	out := words[:0:0]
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
		}
	}
	sortWordsByStart(out)
	var dropped int
	var loopSpans []Interval
	out, dropped = dedupOverlappingWords(out)
	report.Duplicates += dropped
	out, dropped, loopSpans = dropRepetitions(out)
	report.Repetitions += dropped
	speakers := map[string]bool{}
	for _, w := range out {
		if w.Speaker != "" {
			speakers[w.Speaker] = true
		}
	}
	report.Speakers = len(speakers)
	report.TooLittleText = len(out) < minSpeechWords
	return out, loopSpans
}

func sortWordsByStart(words []Word) {
	sort.SliceStable(words, func(i, j int) bool { return words[i].StartMs < words[j].StartMs })
}

func distinctSpeakers(a, b Word) bool {
	return a.Speaker != "" && b.Speaker != "" && a.Speaker != b.Speaker
}

// clipSpans clips spans to bounds and keeps those at least minMs long.
func clipSpans(spans []Interval, bounds Interval, minMs int64) []Interval {
	var out []Interval
	for _, s := range spans {
		c := Interval{max(s.StartMs, bounds.StartMs), min(s.EndMs, bounds.EndMs)}
		if c.EndMs-c.StartMs >= minMs {
			out = append(out, c)
		}
	}
	return out
}

// normalizeWord folds case (Unicode) and trims leading/trailing punctuation and
// whitespace for repetition matching.
func normalizeWord(s string) string {
	return strings.TrimFunc(strings.ToLower(s), func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSpace(r)
	})
}

// isOverlappingDuplicate reports whether b repeats a's non-empty normalized
// text (without crossing between two distinct labeled speakers) with
// overlapping positive-duration timestamps (start delta within
// overlapDuplicateMs and b starting before a ends).
func isOverlappingDuplicate(a Word, aNorm string, b Word, bNorm string) bool {
	if aNorm == "" || bNorm != aNorm || distinctSpeakers(a, b) {
		return false
	}
	if brokenTimes(a) || brokenTimes(b) || a.EndMs <= a.StartMs || b.EndMs <= b.StartMs {
		return false
	}
	return b.StartMs >= a.StartMs && b.StartMs-a.StartMs <= overlapDuplicateMs && b.StartMs < a.EndMs
}

// dedupOverlappingWords collapses overlapping copies of the same normalized
// non-empty word with positive duration from words (expected sorted by
// StartMs), keeping the first copy of each cluster. Scanning all kept words
// within overlapDuplicateMs also catches interleaved phrase repeats (e.g.
// equal-StartMs words), while anchoring to kept words so offsets cannot chain.
// Zero-duration words, broken timestamps, distinct labeled speakers, and
// disjoint or touching repeats (b.StartMs >= a.EndMs) are left untouched.
func dedupOverlappingWords(words []Word) ([]Word, int) {
	if len(words) < 2 {
		return words, 0
	}
	kept := make([]Word, 0, len(words))
	keptNorm := make([]string, 0, len(words))
	for _, b := range words {
		bNorm := normalizeWord(b.Text)
		dup := false
		if bNorm != "" && !brokenTimes(b) && b.EndMs > b.StartMs {
			for j := len(kept) - 1; j >= 0 && b.StartMs-kept[j].StartMs <= overlapDuplicateMs; j-- {
				if isOverlappingDuplicate(kept[j], keptNorm[j], b, bNorm) {
					dup = true
					break
				}
			}
		}
		if !dup {
			kept = append(kept, b)
			keptNorm = append(keptNorm, bNorm)
		}
	}
	return kept, len(words) - len(kept)
}

// breaksRepetitionRun reports whether a pause longer than repetitionMaxGapMs
// or a change between two labeled speakers separates a and b, so sparse real
// dialogue or back-and-forth speaker turns are not fused into a single loop.
func breaksRepetitionRun(a, b Word) bool {
	if distinctSpeakers(a, b) {
		return true
	}
	return !brokenTimes(a) && !brokenTimes(b) && b.StartMs-a.EndMs > repetitionMaxGapMs
}

// dropRepetitions removes runaway repetition loops from words (expected sorted
// by StartMs) and returns the kept words, total dropped word count, and merged
// time spans covering each contiguous flagged run (computed from non-broken
// timestamps). Flagged indices are unioned so overlapping rules (such as a
// repeated 2-gram that is also a 4-gram) count each dropped word once.
func dropRepetitions(words []Word) ([]Word, int, []Interval) {
	if len(words) == 0 {
		return words, 0, nil
	}
	norm := make([]string, len(words))
	flagged := make([]bool, len(words))
	for i, w := range words {
		norm[i] = normalizeWord(w.Text)
	}

	// Consecutive run of >= repetitionRunMinWords identical non-empty words.
	for i := 0; i < len(norm); {
		if norm[i] == "" {
			i++
			continue
		}
		j := i + 1
		for j < len(norm) && norm[j] == norm[i] && !breaksRepetitionRun(words[j-1], words[j]) {
			j++
		}
		if j-i >= repetitionRunMinWords {
			for k := i; k < j; k++ {
				flagged[k] = true
			}
		}
		i = j
	}

	// Consecutive n-gram (n = 2..5) of non-empty words repeated >= repetitionNgramMinCount times.
	for n := repetitionNgramMinN; n <= repetitionNgramMaxN; n++ {
		for i := 0; i+n*repetitionNgramMinCount <= len(norm); {
			validBase := true
			for k := range n {
				if norm[i+k] == "" || (k > 0 && breaksRepetitionRun(words[i+k-1], words[i+k])) {
					validBase = false
					break
				}
			}
			if !validBase {
				i++
				continue
			}
			count := 1
			for i+(count+1)*n <= len(norm) {
				match := true
				for k := range n {
					idx := i + count*n + k
					if norm[idx] != norm[i+k] || breaksRepetitionRun(words[idx-1], words[idx]) {
						match = false
						break
					}
				}
				if !match {
					break
				}
				count++
			}
			if count >= repetitionNgramMinCount {
				end := i + count*n
				// Also include any trailing partial repeat (e.g. A B ... A B A).
				for end < len(norm) && norm[end] == norm[end-n] && !breaksRepetitionRun(words[end-1], words[end]) {
					end++
				}
				for k := i; k < end; k++ {
					flagged[k] = true
				}
				i = end
				continue
			}
			i++
		}
	}

	// Density burst of > repetitionBurstMaxWords zero-duration words within any
	// repetitionBurstWindowMs window. Single zero-duration words stay allowed.
	var zeros []int
	for i, w := range words {
		if !brokenTimes(w) && w.EndMs == w.StartMs {
			zeros = append(zeros, i)
		}
	}
	l, markedUpTo := 0, 0
	for r, idx := range zeros {
		for words[idx].StartMs-words[zeros[l]].StartMs > repetitionBurstWindowMs {
			l++
		}
		if r-l+1 > repetitionBurstMaxWords {
			for k := max(l, markedUpTo); k <= r; k++ {
				flagged[zeros[k]] = true
			}
			markedUpTo = r + 1
		}
	}

	dropped := 0
	for _, f := range flagged {
		if f {
			dropped++
		}
	}
	if dropped == 0 {
		return words, 0, nil
	}

	kept := make([]Word, 0, len(words)-dropped)
	var spans []Interval
	for i := 0; i < len(words); {
		if !flagged[i] {
			kept = append(kept, words[i])
			i++
			continue
		}
		var minStart, maxEnd int64
		haveTime := false
		for ; i < len(words) && flagged[i]; i++ {
			w := words[i]
			if brokenTimes(w) {
				continue
			}
			if !haveTime {
				minStart, maxEnd, haveTime = w.StartMs, w.EndMs, true
				continue
			}
			minStart = min(minStart, w.StartMs)
			maxEnd = max(maxEnd, w.EndMs)
		}
		if haveTime {
			spans = append(spans, Interval{minStart, maxEnd})
		}
	}
	return kept, dropped, mergeIntervals(spans)
}

func mergeIntervals(spans []Interval) []Interval {
	if len(spans) <= 1 {
		return spans
	}
	sorted := make([]Interval, len(spans))
	copy(sorted, spans)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].StartMs != sorted[j].StartMs {
			return sorted[i].StartMs < sorted[j].StartMs
		}
		return sorted[i].EndMs < sorted[j].EndMs
	})
	out := sorted[:1]
	for _, s := range sorted[1:] {
		last := &out[len(out)-1]
		if s.StartMs <= last.EndMs {
			if s.EndMs > last.EndMs {
				last.EndMs = s.EndMs
			}
			continue
		}
		out = append(out, s)
	}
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
	Duplicates   int        `json:"duplicates,omitempty"`  // overlapping identical words collapsed
	Repetitions  int        `json:"repetitions,omitempty"` // words dropped as runaway repetition loops
	NonSpeech    []Interval `json:"non_speech,omitempty"`  // re-requested spans that still had no words
	Unchecked    []Interval `json:"unchecked,omitempty"`   // spans whose re-request failed or still looped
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

// wordsInSpan returns the words that start inside span.
func wordsInSpan(words []Word, span Interval) []Word {
	var out []Word
	for _, w := range words {
		if w.StartMs >= span.StartMs && w.StartMs < span.EndMs {
			out = append(out, w)
		}
	}
	return out
}

// transcribeComplete transcribes chunk c, collapses overlapping duplicate
// words, drops any runaway repetition loops, and re-requests dropped loop spans (of
// at least minRerequestMs) and suspicious gaps once. Words from a clean re-request are merged in; a span
// that still has no words is accepted as non-speech. A chunk that finished
// normally without any words (music or ambience without speech) is recorded as
// non-speech and isn't re-requested: that would only pay for the same audio
// again. A chunk with even a few words is still checked, so speech cut off
// early is requested again. Re-requests are best effort: if one fails or still
// loops, the main transcription (minus dropped loops) is kept and the span is
// recorded as unchecked. Only an error from the main request (or a cancelled
// context) is returned, so the caller retries the chunk later.
func transcribeComplete(ctx context.Context, tr transcriber, c Interval, silences []Interval) (ChunkResult, error) {
	res, err := tr.Transcribe(ctx, c, false)
	if err != nil {
		return res, err
	}
	if wordsIn(res.Words, c) == 0 && finishedNormally(res.FinishReason) {
		res.NonSpeech = append(res.NonSpeech, c)
		return res, nil
	}
	sortWordsByStart(res.Words)
	if deduped, n := dedupOverlappingWords(res.Words); n > 0 {
		log.Printf("Chunk %d-%d ms dropped %d overlapping duplicate words", c.StartMs, c.EndMs, n)
		res.Words = deduped
		res.Duplicates += n
	}
	kept, dropped, loopSpans := dropRepetitions(res.Words)
	if dropped > 0 {
		log.Printf("Chunk %d-%d ms dropped %d repeated words across %v", c.StartMs, c.EndMs, dropped, loopSpans)
		res.Words = kept
		res.Repetitions += dropped
	}
	rereq := append(suspiciousSpans(c, res.Words, res.FinishReason, silences), clipSpans(loopSpans, c, minRerequestMs)...)
	for _, span := range mergeIntervals(rereq) {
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
		added := wordsInSpan(extra.Words, span)
		sortWordsByStart(added)
		added, addedDup := dedupOverlappingWords(added)
		extraKept, extraDropped, extraLoopSpans := dropRepetitions(added)
		if extraDropped > 0 {
			log.Printf("Re-request %d-%d ms still looped (%d repeated words dropped)", span.StartMs, span.EndMs, extraDropped)
			res.Repetitions += extraDropped
			if len(extraKept) == 0 {
				res.Duplicates += addedDup
				res.Unchecked = append(res.Unchecked, span)
				continue
			}
			extraUnchecked := append(clipSpans(extraLoopSpans, span, minRerequestMs), suspiciousSpans(span, extraKept, extra.FinishReason, silences)...)
			res.Unchecked = append(res.Unchecked, mergeIntervals(extraUnchecked)...)
			added = extraKept
		}
		if len(added) == 0 {
			res.NonSpeech = append(res.NonSpeech, span)
			continue
		}
		res.Words = append(res.Words, added...)
		sortWordsByStart(res.Words)
		var mergedDup int
		res.Words, mergedDup = dedupOverlappingWords(res.Words)
		if totalDup := addedDup + mergedDup; totalDup > 0 {
			log.Printf("Chunk %d-%d ms dropped %d overlapping duplicate words after re-request %d-%d ms", c.StartMs, c.EndMs, totalDup, span.StartMs, span.EndMs)
			res.Duplicates += totalDup
		}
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
	Missing     bool
	Words       []Word
	Duplicates  int
	Repetitions int
	NonSpeech   []Interval
	Unchecked   []Interval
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
	Status      string
	Words       []Word
	Duplicates  int
	Repetitions int
}

// applyRechecks merges second-pass results into a chunk: words found in an
// unchecked span are added, a span without words becomes non-speech, and a
// span without a usable result stays unchecked.
func applyRechecks(o chunkOutcome, results map[Interval]recheckOutcome) chunkOutcome {
	var still []Interval
	for _, span := range o.Unchecked {
		r, ok := results[span]
		if ok {
			o.Duplicates += r.Duplicates
			o.Repetitions += r.Repetitions
		}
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
	sortWordsByStart(o.Words)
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
	var gapMs int64
	var countedUnchecked []Interval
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
			a.Report.Duplicates += c.Duplicates
			a.Report.Repetitions += c.Repetitions
			for _, u := range c.Unchecked {
				a.Unchecked = append(a.Unchecked, u)
				if s, e := max(u.StartMs, lo), min(u.EndMs, hi); e > s {
					countedUnchecked = append(countedUnchecked, Interval{s, e})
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
	var droppedSpans []Interval
	a.Words, droppedSpans = applyGuardsWithSpans(stitchChunks(intervals, words, &a.Report), durationMs, &a.Report)
	seamUnchecked := clipSpans(droppedSpans, Interval{0, durationMs}, minRerequestMs)
	a.Unchecked = mergeIntervals(append(a.Unchecked, seamUnchecked...))
	countedUnchecked = append(countedUnchecked, seamUnchecked...)
	var uncheckedMs int64
	for _, u := range mergeIntervals(countedUnchecked) {
		uncheckedMs += u.EndMs - u.StartMs
	}
	switch {
	case len(chunks) == 0 || missing == len(chunks):
		a.Status = TranscriptFailed
	case missing > 0 || uncheckedMs > 0:
		a.Status = TranscriptPartial
	default:
		a.Status = TranscriptOK
	}
	if durationMs > 0 && a.Status != TranscriptFailed {
		a.Coverage = max(0, 1-float64(gapMs+uncheckedMs)/float64(durationMs))
	}
	return a
}
