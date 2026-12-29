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
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/genai"
)

func TestPlanAudioChunks(t *testing.T) {
	tests := []struct {
		name                   string
		duration, max, overlap int64
		silences               []Interval
		want                   []Interval
	}{
		{"short media is one chunk", 600_000, 840_000, 15_000, nil, []Interval{{0, 600_000}}},
		{"max <= overlap is one chunk", 2_000_000, 10_000, 10_000, nil, []Interval{{0, 2_000_000}}},
		{
			"no silences: cut at the target, 15 s overlaps", 2_000_000, 840_000, 15_000, nil,
			[]Interval{{0, 840_000}, {825_000, 1_665_000}, {1_650_000, 2_000_000}},
		},
		{
			"longest silence in the minute before the target wins", 2_000_000, 840_000, 15_000,
			[]Interval{{790_000, 800_000}, {826_000, 826_400}, {700_000, 760_000}}, // the 60 s silence is too early
			[]Interval{{0, 802_500}, {787_500, 1_627_500}, {1_612_500, 2_000_000}},
		},
		{"negative overlap is treated as zero", 1_000_000, 600_000, -5_000, nil, []Interval{{0, 600_000}, {600_000, 1_000_000}}},
		{
			"silence after the target is ignored", 2_000_000, 840_000, 15_000,
			[]Interval{{835_000, 845_000}},
			[]Interval{{0, 840_000}, {825_000, 1_665_000}, {1_650_000, 2_000_000}},
		},
		{
			// With 70 s chunks the search minute reaches back to 2.5 s; a silence at or before start+overlap
			// (15 s) would make an almost empty first chunk, so it's ignored and the cut stays at the target.
			"silence at or before start+overlap is ignored", 200_000, 70_000, 15_000,
			[]Interval{{9_000, 11_000}, {14_000, 16_000}},
			[]Interval{{0, 70_000}, {55_000, 125_000}, {110_000, 180_000}, {165_000, 200_000}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := planAudioChunks(tc.duration, tc.max, tc.overlap, tc.silences)
			if !slices.Equal(got, tc.want) {
				t.Errorf("planAudioChunks(%d, %d, %d, %v) = %v, want %v", tc.duration, tc.max, tc.overlap, tc.silences, got, tc.want)
			}
		})
	}
}

func TestPlanAudioChunksLongFilm(t *testing.T) {
	const d = 5_643_000 // 94 min
	got := planAudioChunks(d, 840_000, 15_000, nil)
	if got[0].StartMs != 0 || got[len(got)-1].EndMs != d {
		t.Fatalf("planAudioChunks(%d, ...) = %v, want chunks covering [0, %d]", d, got, d)
	}
	for i, c := range got {
		if c.EndMs-c.StartMs > 840_000 {
			t.Errorf("planAudioChunks(%d, ...)[%d] = %v, longer than 840000 ms", d, i, c)
		}
	}
}

func TestStitchChunks(t *testing.T) {
	chunks := []Interval{{0, 100_000}, {85_000, 200_000}} // seam midpoint 92.5 s
	w := func(text string, start int64) Word { return Word{Text: text, StartMs: start, EndMs: start + 50} }
	tests := []struct {
		name           string
		words          [][]Word
		want           []string
		wantDuplicates int
		wantBroken     int
	}{
		{
			"each chunk keeps its side of the midpoint",
			[][]Word{{w("a", 90_000), w("b", 92_400), w("c", 95_000)}, {w("early", 92_000), w("d", 99_000)}},
			[]string{"a", "b", "d"}, 0, 0,
		},
		{
			"seam duplicate (other case, 150 ms later) is dropped",
			[][]Word{{w("word", 92_400)}, {w("WORD", 92_550), w("next", 93_000)}},
			[]string{"word", "next"}, 1, 0,
		},
		{
			"seam duplicate with trailing punctuation (150 ms later) is dropped",
			[][]Word{{w("hello", 92_400)}, {w("Hello,", 92_550), w("next", 93_000)}},
			[]string{"hello", "next"}, 1, 0,
		},
		{
			"seam repeat exactly 200 ms later is kept",
			[][]Word{{w("go", 92_400)}, {w("go", 92_600)}},
			[]string{"go", "go"}, 0, 0,
		},
		{
			"repeats inside a chunk are real speech and kept",
			[][]Word{{w("move", 10_000), w("move", 10_100), w("Move", 10_150)}, nil},
			[]string{"move", "move", "Move"}, 0, 0,
		},
		{
			"only the first word after a seam is compared",
			[][]Word{{w("go", 92_400)}, {w("x", 92_500), w("go", 92_550)}},
			[]string{"go", "x", "go"}, 0, 0,
		},
		{
			"broken word times are counted, not silently filtered",
			[][]Word{{w("a", 1_000)}, {{Text: "bad", StartMs: -1, EndMs: 99_000}}},
			[]string{"a"}, 0, 1,
		},
		{
			"a missing chunk contributes no words",
			[][]Word{nil, {w("d", 99_000)}},
			[]string{"d"}, 0, 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var report GuardReport
			var texts []string
			for _, x := range stitchChunks(chunks, tc.words, &report) {
				texts = append(texts, x.Text)
			}
			if !slices.Equal(texts, tc.want) || report.Duplicates != tc.wantDuplicates || report.BrokenTimes != tc.wantBroken {
				t.Errorf("stitchChunks(%v) = %v, duplicates %d, broken %d; want %v, %d, %d",
					tc.words, texts, report.Duplicates, report.BrokenTimes, tc.want, tc.wantDuplicates, tc.wantBroken)
			}
		})
	}
}

func TestApplyGuards(t *testing.T) {
	var r GuardReport
	in := []Word{
		{Text: "clamped", StartMs: 9_900, EndMs: 10_300, Speaker: "spk:1"},
		{Text: "ok", StartMs: 1000, EndMs: 1200, Speaker: "spk:0"},
		{Text: "inverted", StartMs: 2000, EndMs: 1900},
		{Text: "long", StartMs: 3000, EndMs: 7000},
		{Text: "negative", StartMs: -5, EndMs: 10},
		{Text: "late", StartMs: 10_000, EndMs: 10_100},
	}
	got := applyGuards(in, 10_000, &r)
	want := []Word{{Text: "ok", StartMs: 1000, EndMs: 1200, Speaker: "spk:0"}, {Text: "clamped", StartMs: 9_900, EndMs: 10_000, Speaker: "spk:1"}}
	if !slices.Equal(got, want) {
		t.Errorf("applyGuards(...) = %+v, want %+v", got, want)
	}
	if wantR := (GuardReport{BrokenTimes: 3, PastEnd: 1, Speakers: 2, TooLittleText: true}); r != wantR {
		t.Errorf("applyGuards(...) report = %+v, want %+v", r, wantR)
	}

	var r2 GuardReport
	applyGuards([]Word{{Text: "a", StartMs: 0, EndMs: 1}, {Text: "b", StartMs: 1, EndMs: 2}, {Text: "c", StartMs: 2, EndMs: 3}}, 10, &r2)
	if r2.TooLittleText {
		t.Errorf("applyGuards(3 words) report.TooLittleText = true, want false")
	}

	var r3 GuardReport
	got = applyGuards([]Word{{Text: "max", StartMs: 0, EndMs: maxWordMs}, {Text: "over", StartMs: 0, EndMs: maxWordMs + 1}}, 10_000, &r3)
	if len(got) != 1 || got[0].Text != "max" || r3.BrokenTimes != 1 {
		t.Errorf("applyGuards(words of %d and %d ms) = %+v, BrokenTimes=%d; want only the %d ms word kept, BrokenTimes=1",
			maxWordMs, maxWordMs+1, got, r3.BrokenTimes, maxWordMs)
	}
}

func repeatPhrase(phrase []string, count int, startMs, stepMs int64) []Word {
	out := make([]Word, 0, len(phrase)*count)
	t := startMs
	for range count {
		for _, tok := range phrase {
			out = append(out, Word{Text: tok, StartMs: t, EndMs: t + 100})
			t += stepMs
		}
	}
	return out
}

func TestApplyGuardsRepetitions(t *testing.T) {
	t.Run("14 identical words kept; 15 dropped", func(t *testing.T) {
		var r14 GuardReport
		in14 := repeatPhrase([]string{"ah"}, 14, 1_000, 200)
		if got := applyGuards(in14, 60_000, &r14); len(got) != 14 || r14.Repetitions != 0 {
			t.Errorf("14 identical words: kept %d, Repetitions=%d; want 14, 0", len(got), r14.Repetitions)
		}

		// Mixed case and surrounding punctuation fold to the same normalized token.
		in15 := repeatPhrase([]string{"Ah,", "AH!", "ah."}, 5, 1_000, 200)
		in15[0].Speaker = "spk:loop"
		var r15 GuardReport
		got := applyGuards(in15, 60_000, &r15)
		if len(got) != 0 || r15.Repetitions != 15 || !r15.TooLittleText || r15.Speakers != 0 {
			t.Errorf("15 identical words: kept %d, report=%+v; want 0 kept, Repetitions=15, TooLittleText=true, Speakers=0", len(got), r15)
		}
	})

	t.Run("Unicode normalization and empty punctuation tokens", func(t *testing.T) {
		var rUni GuardReport
		inUni := repeatPhrase([]string{"Café", "CAFÉ,", "«café»"}, 5, 0, 200)
		if got := applyGuards(inUni, 60_000, &rUni); len(got) != 0 || rUni.Repetitions != 15 {
			t.Errorf("15 Unicode folded words: kept %d, Repetitions=%d; want 0, 15", len(got), rUni.Repetitions)
		}

		var rPunct GuardReport
		inPunct := repeatPhrase([]string{"..."}, 20, 0, 200)
		if got := applyGuards(inPunct, 60_000, &rPunct); len(got) != 20 || rPunct.Repetitions != 0 {
			t.Errorf("20 punctuation-only tokens: kept %d, Repetitions=%d; want 20, 0", len(got), rPunct.Repetitions)
		}
	})

	t.Run("synthetic 4926 ah burst alongside two Hm words", func(t *testing.T) {
		in := make([]Word, 0, 4928)
		in = append(in, Word{Text: "Hm.", StartMs: 50_400, EndMs: 50_600})
		in = append(in, Word{Text: "Hm.", StartMs: 75_000, EndMs: 75_200})
		const (
			totalAh   = 4926
			zeroDurAh = 4830
			loopStart = int64(85_100)
			loopSpan  = int64(9_900)
		)
		for i := range totalAh {
			s := loopStart + int64(i)*loopSpan/totalAh
			e := s
			if i >= zeroDurAh {
				e = s + 100
			}
			in = append(in, Word{Text: "ah", StartMs: s, EndMs: e})
		}

		var r GuardReport
		got := applyGuards(in, 600_000, &r)
		if len(got) != 2 || got[0].Text != "Hm." || got[1].Text != "Hm." {
			t.Fatalf("kept %d words (%+v), want only the two Hm. words", len(got), got)
		}
		// The 96 positive-duration "ah" words are ~2 ms apart with 100 ms
		// duration, so dedupOverlappingWords collapses 94 of them into 2
		// anchored copies before dropRepetitions removes the remaining 4832.
		const (
			wantDuplicates  = 94
			wantRepetitions = totalAh - wantDuplicates
		)
		hasSpeech := !r.TooLittleText
		if r.Duplicates != wantDuplicates || r.Repetitions != wantRepetitions || r.BrokenTimes != 0 || !r.TooLittleText || hasSpeech {
			t.Errorf("report=%+v, hasSpeech=%v; want Duplicates=%d, Repetitions=%d, BrokenTimes=0, TooLittleText=true, hasSpeech=false",
				r, hasSpeech, wantDuplicates, wantRepetitions)
		}

		// Verify the same result through assembleTranscript.
		a := assembleTranscript([]chunkOutcome{{Interval: Interval{0, 600_000}, Words: in}}, 600_000)
		if len(a.Words) != 2 || a.Report.Duplicates != wantDuplicates || a.Report.Repetitions != wantRepetitions || !a.Report.TooLittleText {
			t.Errorf("assembleTranscript() kept %d words, report=%+v; want 2, Duplicates=%d, Repetitions=%d, TooLittleText=true",
				len(a.Words), a.Report, wantDuplicates, wantRepetitions)
		}
	})

	t.Run("n-gram thresholds and no double-counting", func(t *testing.T) {
		// Excited repeated dialogue: 2-gram x8 across ~5.5 s with 200-600 ms words.
		durs := [][2]int64{{200, 450}, {250, 500}, {200, 400}, {300, 600}, {200, 450}, {250, 500}, {200, 400}, {300, 550}}
		var excited []Word
		cur := int64(1_000)
		for _, d := range durs {
			excited = append(excited,
				Word{Text: "We", StartMs: cur, EndMs: cur + d[0]},
				Word{Text: "won,", StartMs: cur + d[0] + 20, EndMs: cur + d[0] + 20 + d[1]},
			)
			cur += d[0] + 20 + d[1] + 50
		}
		var r2x8 GuardReport
		if got := applyGuards(excited, 60_000, &r2x8); len(got) != 16 || r2x8.Repetitions != 0 || r2x8.Duplicates != 0 {
			t.Errorf("2-gram x8: kept %d, report=%+v; want 16, Repetitions=0, Duplicates=0", len(got), r2x8)
		}

		var r2x11 GuardReport
		if got := applyGuards(repeatPhrase([]string{"go", "now"}, 11, 0, 200), 60_000, &r2x11); len(got) != 22 || r2x11.Repetitions != 0 {
			t.Errorf("2-gram x11: kept %d, Repetitions=%d; want 22, 0", len(got), r2x11.Repetitions)
		}

		var r2x12 GuardReport
		in2x12 := slices.Concat(
			[]Word{{Text: "before", StartMs: 0, EndMs: 100}},
			repeatPhrase([]string{"go", "now"}, 12, 1_000, 200),
			[]Word{{Text: "after", StartMs: 10_000, EndMs: 10_100}},
		)
		if got := applyGuards(in2x12, 60_000, &r2x12); len(got) != 2 || got[0].Text != "before" || got[1].Text != "after" || r2x12.Repetitions != 24 {
			t.Errorf("2-gram x12: kept %+v, Repetitions=%d; want [before after], 24", got, r2x12.Repetitions)
		}

		// Trailing partial repeat (12.5x: "go now" x12 + trailing "go") drops all 25 words.
		var r2x12Half GuardReport
		in2x12Half := append(repeatPhrase([]string{"go", "now"}, 12, 1_000, 200), Word{Text: "go", StartMs: 5_800, EndMs: 5_900})
		if got := applyGuards(in2x12Half, 60_000, &r2x12Half); len(got) != 0 || r2x12Half.Repetitions != 25 {
			t.Errorf("2-gram x12.5: kept %+v, Repetitions=%d; want empty, 25", got, r2x12Half.Repetitions)
		}

		var r3x12 GuardReport
		if got := applyGuards(repeatPhrase([]string{"one", "two", "three"}, 12, 0, 200), 60_000, &r3x12); len(got) != 0 || r3x12.Repetitions != 36 {
			t.Errorf("3-gram x12: kept %d, Repetitions=%d; want 0, 36", len(got), r3x12.Repetitions)
		}

		var r5x11 GuardReport
		if got := applyGuards(repeatPhrase([]string{"a", "b", "c", "d", "e"}, 11, 0, 200), 60_000, &r5x11); len(got) != 55 || r5x11.Repetitions != 0 {
			t.Errorf("5-gram x11: kept %d, Repetitions=%d; want 55, 0", len(got), r5x11.Repetitions)
		}

		var r5x12 GuardReport
		if got := applyGuards(repeatPhrase([]string{"a", "b", "c", "d", "e"}, 12, 0, 200), 60_000, &r5x12); len(got) != 0 || r5x12.Repetitions != 60 {
			t.Errorf("5-gram x12: kept %d, Repetitions=%d; want 0, 60", len(got), r5x12.Repetitions)
		}

		// 2-gram x24 is also a 4-gram x12; each word must be counted once (48, not 96)
		// and merged into a single flagged span.
		in2x24 := repeatPhrase([]string{"foo", "bar"}, 24, 1_000, 200)
		kept, dropped, spans := dropRepetitions(in2x24)
		if len(kept) != 0 || dropped != 48 || len(spans) != 1 {
			t.Errorf("2-gram x24: kept %d, dropped=%d, spans=%v; want 0, 48, 1 span", len(kept), dropped, spans)
		}
	})

	t.Run("sparse dialogue pauses and distinct speaker turns are kept", func(t *testing.T) {
		// 15 identical words spaced > repetitionMaxGapMs apart across silences.
		sparse1 := repeatPhrase([]string{"Hello?"}, 15, 1_000, 3_000)
		var rSparse1 GuardReport
		if got := applyGuards(sparse1, 120_000, &rSparse1); len(got) != 15 || rSparse1.Repetitions != 0 {
			t.Errorf("sparse 1-gram x15: kept %d, Repetitions=%d; want 15, 0", len(got), rSparse1.Repetitions)
		}

		// 12 2-gram responses with 3 s pauses between turns.
		var sparse2 []Word
		for i := range 12 {
			base := int64(1_000 + i*3_500)
			sparse2 = append(sparse2,
				Word{Text: "Yes,", StartMs: base, EndMs: base + 150},
				Word{Text: "sir.", StartMs: base + 200, EndMs: base + 400},
			)
		}
		var rSparse2 GuardReport
		if got := applyGuards(sparse2, 120_000, &rSparse2); len(got) != 24 || rSparse2.Repetitions != 0 {
			t.Errorf("sparse 2-gram x12: kept %d, Repetitions=%d; want 24, 0", len(got), rSparse2.Repetitions)
		}

		// Two labeled speakers alternating the same 2-word phrase 6 times each (12 total).
		var alternating []Word
		cur := int64(1_000)
		for i := range 12 {
			spk := "spk:0"
			if i%2 == 1 {
				spk = "spk:1"
			}
			alternating = append(alternating,
				Word{Text: "No,", StartMs: cur, EndMs: cur + 150, Speaker: spk},
				Word{Text: "wait", StartMs: cur + 200, EndMs: cur + 350, Speaker: spk},
			)
			cur += 450
		}
		var rAlt GuardReport
		if got := applyGuards(alternating, 60_000, &rAlt); len(got) != 24 || rAlt.Repetitions != 0 {
			t.Errorf("alternating speakers 2-gram x12: kept %d, Repetitions=%d; want 24, 0", len(got), rAlt.Repetitions)
		}
	})

	t.Run("zero-duration density burst vs scattered", func(t *testing.T) {
		var burst21 []Word
		for i := range 21 {
			s := int64(5_000 + i*25) // 500 ms span
			burst21 = append(burst21, Word{Text: fmt.Sprintf("word%d", i), StartMs: s, EndMs: s})
		}
		var r21 GuardReport
		if got := applyGuards(burst21, 60_000, &r21); len(got) != 0 || r21.Repetitions != 21 || r21.BrokenTimes != 0 {
			t.Errorf("21 zero-dur in 500ms: kept %d, report=%+v; want 0, Repetitions=21, BrokenTimes=0", len(got), r21)
		}

		var burst20 []Word
		for i := range 20 {
			s := int64(5_000 + i*25)
			burst20 = append(burst20, Word{Text: fmt.Sprintf("word%d", i), StartMs: s, EndMs: s})
		}
		var r20 GuardReport
		if got := applyGuards(burst20, 60_000, &r20); len(got) != 20 || r20.Repetitions != 0 || r20.BrokenTimes != 0 {
			t.Errorf("20 zero-dur in 500ms: kept %d, report=%+v; want 20, Repetitions=0, BrokenTimes=0", len(got), r20)
		}

		var scattered []Word
		for i := range 10 {
			s := int64(i * 3_000) // across 30 s
			scattered = append(scattered, Word{Text: fmt.Sprintf("tok%d", i), StartMs: s, EndMs: s})
		}
		var rScat GuardReport
		if got := applyGuards(scattered, 60_000, &rScat); len(got) != 10 || rScat.Repetitions != 0 || rScat.BrokenTimes != 0 {
			t.Errorf("10 scattered zero-dur: kept %d, report=%+v; want 10, Repetitions=0, BrokenTimes=0", len(got), rScat)
		}
	})
}

func TestApplyGuardsOverlappingDuplicates(t *testing.T) {
	t.Run("5x overlapping identical word with 100 ms offset collapses to 1", func(t *testing.T) {
		in := []Word{
			{Text: "worse,", StartMs: 1_880_218, EndMs: 1_880_518},
			{Text: "worse,", StartMs: 1_880_218, EndMs: 1_880_518},
			{Text: "Worse", StartMs: 1_880_118, EndMs: 1_880_518},
			{Text: "worse,", StartMs: 1_880_218, EndMs: 1_880_518},
			{Text: "worse,", StartMs: 1_880_218, EndMs: 1_880_518},
		}
		var r GuardReport
		got := applyGuards(in, 2_000_000, &r)
		want := []Word{{Text: "Worse", StartMs: 1_880_118, EndMs: 1_880_518}}
		if !slices.Equal(got, want) || r.Duplicates != 4 || r.Repetitions != 0 || !r.TooLittleText {
			t.Errorf("got=%+v, report=%+v; want %+v, Duplicates=4, Repetitions=0, TooLittleText=true", got, r, want)
		}
	})

	t.Run("3-word sentence repeated 4x with overlapping timestamps", func(t *testing.T) {
		offsets := []int64{0, 0, 50, 0}
		var in []Word
		for i, off := range offsets {
			in = append(in,
				Word{Text: "it", StartMs: 1_000 + off, EndMs: 1_150},
				Word{Text: "gets", StartMs: 1_150 + off, EndMs: 1_350},
			)
			wOff := int64(0)
			if i == 3 {
				wOff = -100 // 100 ms earlier than the other copies, consecutive after sort
			}
			in = append(in, Word{Text: "worse,", StartMs: 1_450 + wOff, EndMs: 1_750})
		}
		var r GuardReport
		got := applyGuards(in, 60_000, &r)
		want := []Word{
			{Text: "it", StartMs: 1_000, EndMs: 1_150},
			{Text: "gets", StartMs: 1_150, EndMs: 1_350},
			{Text: "worse,", StartMs: 1_350, EndMs: 1_750},
		}
		if !slices.Equal(got, want) || r.Duplicates != 9 || r.Repetitions != 0 || r.TooLittleText {
			t.Errorf("got=%+v, report=%+v; want %+v, Duplicates=9, Repetitions=0, TooLittleText=false", got, r, want)
		}
	})

	t.Run("disjoint and touching repeats are kept", func(t *testing.T) {
		// 50 ms gap between copies.
		disjoint := []Word{
			{Text: "move", StartMs: 1_000, EndMs: 1_150},
			{Text: "move", StartMs: 1_200, EndMs: 1_350},
			{Text: "move", StartMs: 1_400, EndMs: 1_550},
			{Text: "move", StartMs: 1_600, EndMs: 1_750},
			{Text: "move", StartMs: 1_800, EndMs: 1_950},
		}
		var rDis GuardReport
		if got := applyGuards(disjoint, 60_000, &rDis); len(got) != 5 || rDis.Duplicates != 0 {
			t.Errorf("disjoint 5x: kept %d, Duplicates=%d; want 5, 0", len(got), rDis.Duplicates)
		}

		// Touching back-to-back (b.StartMs == a.EndMs), including 80 ms start delta.
		touching := []Word{
			{Text: "move", StartMs: 1_000, EndMs: 1_080},
			{Text: "move", StartMs: 1_080, EndMs: 1_160},
			{Text: "move", StartMs: 1_160, EndMs: 1_310},
			{Text: "move", StartMs: 1_310, EndMs: 1_460},
			{Text: "move", StartMs: 1_460, EndMs: 1_610},
		}
		var rTouch GuardReport
		if got := applyGuards(touching, 60_000, &rTouch); len(got) != 5 || rTouch.Duplicates != 0 {
			t.Errorf("touching 5x: kept %d, Duplicates=%d; want 5, 0", len(got), rTouch.Duplicates)
		}
	})

	t.Run("zero-duration, offset > 100 ms, different words, punctuation, and broken times", func(t *testing.T) {
		in := []Word{
			{Text: "hm", StartMs: 500, EndMs: 500},
			{Text: "hm", StartMs: 500, EndMs: 500}, // zero-duration untouched
			{Text: "far", StartMs: 1_000, EndMs: 1_500},
			{Text: "far", StartMs: 1_101, EndMs: 1_500}, // 101 ms delta > overlapDuplicateMs
			{Text: "left", StartMs: 2_000, EndMs: 2_300},
			{Text: "right", StartMs: 2_000, EndMs: 2_300}, // cross-talk: different normalized words
			{Text: "...", StartMs: 3_000, EndMs: 3_200},
			{Text: "...", StartMs: 3_000, EndMs: 3_200}, // empty after normalizeWord
		}
		var r GuardReport
		if got := applyGuards(in, 60_000, &r); len(got) != len(in) || r.Duplicates != 0 || r.BrokenTimes != 0 {
			t.Errorf("got %d words, report=%+v; want %d, Duplicates=0, BrokenTimes=0", len(got), r, len(in))
		}

		// Comparisons anchor to the kept word so offsets do not chain indefinitely.
		chain := []Word{
			{Text: "go", StartMs: 1_000, EndMs: 1_300},
			{Text: "go", StartMs: 1_080, EndMs: 1_380},
			{Text: "go", StartMs: 1_160, EndMs: 1_460},
		}
		var rChain GuardReport
		if got := applyGuards(chain, 60_000, &rChain); len(got) != 2 || rChain.Duplicates != 1 {
			t.Errorf("chain: kept %+v, Duplicates=%d; want 2 words, 1", got, rChain.Duplicates)
		}

		// Direct call to dedupOverlappingWords leaves broken timestamps untouched.
		broken := []Word{
			{Text: "bad", StartMs: 1_000, EndMs: 5_000},
			{Text: "bad", StartMs: 1_000, EndMs: 5_000},
		}
		if got, dropped := dedupOverlappingWords(broken); len(got) != 2 || dropped != 0 {
			t.Errorf("broken: kept %d, dropped=%d; want 2, 0", len(got), dropped)
		}
	})

	t.Run("interleaved overlapping phrases and cross-speaker overlap", func(t *testing.T) {
		// Equal StartMs across a 2-word phrase repeated 4x (interleaved after stable sort).
		var equalStart []Word
		for range 4 {
			equalStart = append(equalStart,
				Word{Text: "I'm", StartMs: 1_000, EndMs: 1_100},
				Word{Text: "a", StartMs: 1_000, EndMs: 1_150},
			)
		}
		var rEq GuardReport
		gotEq := applyGuards(equalStart, 60_000, &rEq)
		wantEq := []Word{
			{Text: "I'm", StartMs: 1_000, EndMs: 1_100},
			{Text: "a", StartMs: 1_000, EndMs: 1_150},
		}
		if !slices.Equal(gotEq, wantEq) || rEq.Duplicates != 6 {
			t.Errorf("equal-StartMs phrase x4: got=%+v, Duplicates=%d; want %+v, 6", gotEq, rEq.Duplicates, wantEq)
		}

		// Shifted StartMs that interleaves words across copies after sorting.
		interleaved := []Word{
			{Text: "it", StartMs: 1_000, EndMs: 1_150},
			{Text: "gets", StartMs: 1_050, EndMs: 1_300},
			{Text: "it", StartMs: 1_060, EndMs: 1_150},
			{Text: "gets", StartMs: 1_100, EndMs: 1_300},
		}
		var rInt GuardReport
		gotInt := applyGuards(interleaved, 60_000, &rInt)
		wantInt := []Word{
			{Text: "it", StartMs: 1_000, EndMs: 1_150},
			{Text: "gets", StartMs: 1_050, EndMs: 1_300},
		}
		if !slices.Equal(gotInt, wantInt) || rInt.Duplicates != 2 {
			t.Errorf("interleaved phrase: got=%+v, Duplicates=%d; want %+v, 2", gotInt, rInt.Duplicates, wantInt)
		}

		// Distinct labeled speakers saying the same word at overlapping times stay separate.
		crossSpeaker := []Word{
			{Text: "Yeah", StartMs: 2_000, EndMs: 2_200, Speaker: "spk:0"},
			{Text: "Yeah", StartMs: 2_040, EndMs: 2_240, Speaker: "spk:1"},
		}
		var rSpk GuardReport
		if got := applyGuards(crossSpeaker, 60_000, &rSpk); len(got) != 2 || rSpk.Duplicates != 0 {
			t.Errorf("cross-speaker overlap: kept %d, Duplicates=%d; want 2, 0", len(got), rSpk.Duplicates)
		}
	})

	t.Run("16 overlapping identical copies in 300 ms collapse to 1 instead of dropping as loop", func(t *testing.T) {
		in := make([]Word, 16)
		for i := range in {
			in[i] = Word{Text: "Wait", StartMs: 1_000 + int64(i*5), EndMs: 1_300}
		}
		var r GuardReport
		got := applyGuards(in, 60_000, &r)
		if len(got) != 1 || got[0].Text != "Wait" || r.Duplicates != 15 || r.Repetitions != 0 {
			t.Errorf("got %+v, report=%+v; want 1 word \"Wait\", Duplicates=15, Repetitions=0", got, r)
		}
	})
}

func TestBuildUtterances(t *testing.T) {
	w := []Word{
		{Text: "Hello", StartMs: 0, EndMs: 300, Speaker: "a"},
		{Text: "there.", StartMs: 300, EndMs: 600, Speaker: "a"},
		{Text: "New", StartMs: 800, EndMs: 900, Speaker: "a"},      // 200 ms after a sentence end
		{Text: "speaker", StartMs: 900, EndMs: 1000, Speaker: "b"}, // speaker change
		{Text: "pause", StartMs: 1500, EndMs: 1600, Speaker: "b"},  // 500 ms gap
	}
	got := buildUtterances(w)
	want := []Utterance{
		{ID: "U1", StartMs: 0, EndMs: 600, Speaker: "a", Text: "Hello there."},
		{ID: "U2", StartMs: 800, EndMs: 900, Speaker: "a", Text: "New"},
		{ID: "U3", StartMs: 900, EndMs: 1000, Speaker: "b", Text: "speaker"},
		{ID: "U4", StartMs: 1500, EndMs: 1600, Speaker: "b", Text: "pause"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("buildUtterances(...) = %+v, want %+v", got, want)
	}
}

func TestBuildUtterancesThresholds(t *testing.T) {
	w := []Word{
		{Text: "a", StartMs: 0, EndMs: 100},
		{Text: "b", StartMs: 449, EndMs: 500},     // 349 ms pause: same utterance
		{Text: "c", StartMs: 850, EndMs: 900},     // 350 ms pause: new utterance
		{Text: "end.", StartMs: 900, EndMs: 1000}, // sentence end
		{Text: "x", StartMs: 1149, EndMs: 1200},   // 149 ms after a sentence end: same utterance
		{Text: "stop.", StartMs: 1200, EndMs: 1300},
		{Text: "y", StartMs: 1450, EndMs: 1500}, // 150 ms after a sentence end: new utterance
	}
	got := buildUtterances(w)
	want := []Utterance{
		{ID: "U1", StartMs: 0, EndMs: 500, Text: "a b"},
		{ID: "U2", StartMs: 850, EndMs: 1300, Text: "c end. x stop."},
		{ID: "U3", StartMs: 1450, EndMs: 1500, Text: "y"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("buildUtterances(...) = %+v, want %+v", got, want)
	}
}

func TestFormatClock(t *testing.T) {
	for _, tc := range []struct {
		ms   int64
		want string
	}{{1500, "00:01.500"}, {-20, "00:00.000"}, {3_725_250, "62:05.250"}} {
		if got := formatClock(tc.ms); got != tc.want {
			t.Errorf("formatClock(%d) = %q, want %q", tc.ms, got, tc.want)
		}
	}
}

func TestTranscriptPromptBlock(t *testing.T) {
	u := []Utterance{{StartMs: 61_500, EndMs: 62_000, Speaker: "spk:1", Text: "Hi"}, {StartMs: 119_000, EndMs: 125_000, Text: "Bye"}}
	got := transcriptPromptBlock(u, 60_000, 120_000, false)
	for _, want := range []string{"[00:01.500-00:02.000] spk:1: Hi", "[00:59.000-01:00.000] spk: Bye", "never end a scene"} {
		if !strings.Contains(got, want) {
			t.Errorf("transcriptPromptBlock(..., 60000, 120000, false) = %q, want it to contain %q", got, want)
		}
	}
	if got := transcriptPromptBlock(u, 60_000, 120_000, true); !strings.Contains(got, "quote spoken lines") {
		t.Errorf("transcriptPromptBlock(..., forSegment=true) = %q, want the segment instruction", got)
	}
	if got := transcriptPromptBlock(nil, 0, 10, true); !strings.Contains(got, "no speech detected") {
		t.Errorf("transcriptPromptBlock(nil, ...) = %q, want the no-speech marker", got)
	}
}

func TestTranscriptText(t *testing.T) {
	u := []Utterance{{StartMs: 0, EndMs: 1000, Text: "one"}, {StartMs: 1500, EndMs: 2500, Text: "two"}, {StartMs: 5000, EndMs: 6000, Text: "three"}}
	if got, want := transcriptText(u, 900, 2000), "one two"; got != want {
		t.Errorf("transcriptText(..., 900, 2000) = %q, want %q", got, want)
	}
}

func TestWordsFromResponse(t *testing.T) {
	resp := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{
		{Text: "no transcription in this part"},
		{AudioTranscription: &genai.Transcription{SpeakerLabel: "spk:0", Words: []*genai.WordInfo{
			{Word: "Something's", StartOffset: "0.400s", EndOffset: "1.100s"},
			nil,
			{Word: "bad", StartOffset: "x", EndOffset: "2s"},
		}}},
	}}}}}
	got := wordsFromResponse(resp, 60_000)
	want := []Word{
		{Text: "Something's", StartMs: 60_400, EndMs: 61_100, Speaker: "spk:0"},
		{Text: "bad", StartMs: -1, EndMs: 62_000, Speaker: "spk:0"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("wordsFromResponse(..., 60000) = %+v, want %+v", got, want)
	}
	for _, r := range []*genai.GenerateContentResponse{nil, {}, {Candidates: []*genai.Candidate{{}}}} {
		if got := wordsFromResponse(r, 0); len(got) != 0 {
			t.Errorf("wordsFromResponse(%+v, 0) = %+v, want no words", r, got)
		}
	}
}

func TestParseProbe(t *testing.T) {
	got, err := parseProbe(`{"streams":[{"codec_type":"video","r_frame_rate":"24000/1001"},{"codec_type":"audio","r_frame_rate":"0/0"}],"format":{"duration":"88.142993"}}`)
	if want := (MediaProbe{DurationMs: 88_142, FrameRate: "24000/1001", HasAudio: true}); err != nil || got != want {
		t.Errorf("parseProbe(video+audio) = %+v, %v, want %+v, nil", got, err, want)
	}
	got, err = parseProbe(`{"streams":[{"codec_type":"video","r_frame_rate":"25/1"}],"format":{"duration":"10"}}`)
	if err != nil || got.HasAudio {
		t.Errorf("parseProbe(video only) = %+v, %v, want HasAudio=false", got, err)
	}
	for _, bad := range []string{`not json`, `{"format":{"duration":"n/a"}}`} {
		if _, err := parseProbe(bad); err == nil {
			t.Errorf("parseProbe(%q) error = nil, want an error", bad)
		}
	}
}

func TestMediaProbeFps(t *testing.T) {
	for _, tc := range []struct {
		rate string
		want FrameRate
	}{{"24000/1001", FrameRate{24000, 1001}}, {"25/1", FrameRate{25, 1}}, {"", FrameRate{}}, {"25", FrameRate{}}, {"a/b", FrameRate{}}} {
		if got := (MediaProbe{FrameRate: tc.rate}).fps(); got != tc.want {
			t.Errorf("MediaProbe{FrameRate: %q}.fps() = %v, want %v", tc.rate, got, tc.want)
		}
	}
}

func TestParseCuts(t *testing.T) {
	got := parseCuts("[Parsed_showinfo_2 @ 0x1] n:0 pts:1 pts_time:12.512 duration\n... pts_time:40.04 x")
	if want := []int64{12_512, 40_040}; !slices.Equal(got, want) {
		t.Errorf("parseCuts(...) = %v, want %v", got, want)
	}
}

func TestParseSilences(t *testing.T) {
	stderr := strings.Join([]string{
		"[silencedetect @ 0x] silence_start: -0.0001",
		"[silencedetect @ 0x] silence_end: 0.5 | silence_duration: 0.5",
		"[silencedetect @ 0x] silence_start: 1.5",
		"[silencedetect @ 0x] silence_end: 2.25 | silence_duration: 0.75",
		"[silencedetect @ 0x] silence_end: 3.0 | silence_duration: 0.1", // no open start: ignored
		"[silencedetect @ 0x] silence_start: 5.0",
		"[silencedetect @ 0x] silence_end: 5.0 | silence_duration: 0", // end == start: ignored
		"[silencedetect @ 0x] silence_start: 7.0",
		"[silencedetect @ 0x] silence_end: 6.5 | silence_duration: 0", // end before start: ignored
		"[silencedetect @ 0x] silence_start: 9.0",                     // never closed: ignored
	}, "\n")
	got := parseSilences(stderr)
	if want := []Interval{{0, 500}, {1500, 2250}}; !slices.Equal(got, want) {
		t.Errorf("parseSilences(...) = %v, want %v", got, want)
	}
}
