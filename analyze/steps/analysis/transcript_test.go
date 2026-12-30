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
	got := transcriptPromptBlock(u, 60_000, 60_000, 120_000, false)
	for _, want := range []string{"[00:01.500-00:02.000] spk:1: Hi", "[00:59.000-01:00.000] spk: Bye", "never end a scene"} {
		if !strings.Contains(got, want) {
			t.Errorf("transcriptPromptBlock(..., 60000, 60000, 120000, false) = %q, want it to contain %q", got, want)
		}
	}
	if got := transcriptPromptBlock(u, 60_000, 60_000, 120_000, true); !strings.Contains(got, "quote spoken lines") {
		t.Errorf("transcriptPromptBlock(..., forSegment=true) = %q, want the segment instruction", got)
	}
	if got := transcriptPromptBlock(nil, 0, 0, 10, true); !strings.Contains(got, "no speech detected") {
		t.Errorf("transcriptPromptBlock(nil, ...) = %q, want the no-speech marker", got)
	}
}

// TestTranscriptPromptBlockTimeOrigin checks transcript times for requests sent
// as clips, whose model times count from the clip's keyframe K.
func TestTranscriptPromptBlockTimeOrigin(t *testing.T) {
	u := []Utterance{
		{StartMs: 236_000, EndMs: 237_000, Text: "before"},
		{StartMs: 237_500, EndMs: 238_500, Text: "across"},
		{StartMs: 250_000, EndMs: 251_500, Text: "inside"},
	}
	// A window [240 s, 540 s) sent as a clip from K = 236.5 s: the speech from K, timed from K.
	got := transcriptPromptBlock(u, 236_500, 236_500, 540_000, false)
	for _, want := range []string{"[00:00.000-00:00.500] spk: before", "[00:01.000-00:02.000] spk: across", "[00:13.500-00:15.000] spk: inside"} {
		if !strings.Contains(got, want) {
			t.Errorf("window from K: transcriptPromptBlock(...) = %q, want it to contain %q", got, want)
		}
	}
	// A segment [238 s, 260 s) sent as a clip from K = 237.2 s (0.8 s lead-in):
	// only the segment's speech, timed from K.
	got = transcriptPromptBlock(u, 237_200, 238_000, 260_000, true)
	for _, want := range []string{"[00:00.300-00:01.300] spk: across", "[00:12.800-00:14.300] spk: inside"} {
		if !strings.Contains(got, want) {
			t.Errorf("segment from K: transcriptPromptBlock(...) = %q, want it to contain %q", got, want)
		}
	}
	if strings.Contains(got, "before") {
		t.Errorf("segment from K: transcriptPromptBlock(...) = %q, want no speech from before the segment start", got)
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
