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
	"strings"
	"testing"

	"google.golang.org/genai"
)

func TestPlanAudioChunks(t *testing.T) {
	if got := planAudioChunks(600_000, 840_000, 15_000, nil); len(got) != 1 || got[0] != (Interval{0, 600_000}) {
		t.Fatalf("short media: got %v", got)
	}
	// 94 min with no silences: cuts at the targets, every chunk <= max, overlaps of 15 s.
	d := int64(5_643_000)
	got := planAudioChunks(d, 840_000, 15_000, nil)
	if got[0].StartMs != 0 || got[len(got)-1].EndMs != d {
		t.Fatalf("chunks don't cover the media: %v", got)
	}
	for i, c := range got {
		if c.EndMs-c.StartMs > 840_000 {
			t.Errorf("chunk %d too long: %v", i, c)
		}
		if i > 0 && got[i-1].EndMs-c.StartMs != 15_000 {
			t.Errorf("overlap %d = %d ms, want 15000", i, got[i-1].EndMs-c.StartMs)
		}
	}
	// A long silence 30 s before the target wins.
	sil := []Interval{{790_000, 800_000}, {826_000, 826_400}}
	got = planAudioChunks(2_000_000, 840_000, 15_000, sil)
	if mid := (got[0].EndMs + got[1].StartMs) / 2; mid != 795_000 {
		t.Errorf("first cut at %d, want 795000 (longest silence)", mid)
	}
}

func TestStitchChunksKeepsEachSideOfMidpointAndDropsDuplicates(t *testing.T) {
	chunks := []Interval{{0, 100_000}, {85_000, 200_000}} // seam midpoint 92.5 s
	words := [][]Word{
		{{Text: "a", StartMs: 90_000}, {Text: "b", StartMs: 92_400}, {Text: "c", StartMs: 95_000}},
		{{Text: "b", StartMs: 92_450}, {Text: "c", StartMs: 95_010}, {Text: "d", StartMs: 99_000}},
	}
	var r GuardReport
	got := stitchChunks(chunks, words, &r)
	var texts []string
	for _, w := range got {
		texts = append(texts, w.Text)
	}
	if strings.Join(texts, " ") != "a b c d" {
		t.Fatalf("got %v", texts)
	}
}

func TestApplyGuards(t *testing.T) {
	var r GuardReport
	in := []Word{
		{Text: "ok", StartMs: 1000, EndMs: 1200, Speaker: "spk:0"},
		{Text: "inverted", StartMs: 2000, EndMs: 1900},
		{Text: "long", StartMs: 3000, EndMs: 7000},
		{Text: "negative", StartMs: -5, EndMs: 10},
		{Text: "late", StartMs: 10_000, EndMs: 10_100},
		{Text: "clamped", StartMs: 9_900, EndMs: 10_300, Speaker: "spk:1"},
	}
	got := applyGuards(in, 10_000, &r)
	if len(got) != 2 || got[1].EndMs != 10_000 {
		t.Fatalf("got %+v", got)
	}
	if r.BrokenTimes != 3 || r.PastEnd != 1 || r.Speakers != 2 || !r.TooLittleText {
		t.Fatalf("report %+v", r)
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
	if len(got) != 4 || got[0].Text != "Hello there." || got[0].ID != "U1" || got[3].StartMs != 1500 {
		t.Fatalf("got %+v", got)
	}
}

func TestTranscriptPromptBlockUsesRelativeTimes(t *testing.T) {
	u := []Utterance{{StartMs: 61_500, EndMs: 62_000, Speaker: "spk:1", Text: "Hi"}}
	got := transcriptPromptBlock(u, 60_000, 120_000, false)
	if !strings.Contains(got, "[00:01.500-00:02.000] spk:1: Hi") {
		t.Fatalf("got %q", got)
	}
	if !strings.Contains(transcriptPromptBlock(nil, 0, 10, true), "no speech") {
		t.Fatal("expected no-speech marker")
	}
}

func TestWordsFromResponse(t *testing.T) {
	resp := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{
		AudioTranscription: &genai.Transcription{SpeakerLabel: "spk:0", Words: []*genai.WordInfo{
			{Word: "Something's", StartOffset: "0.400s", EndOffset: "1.100s"},
			{Word: "bad", StartOffset: "x", EndOffset: "2s"},
		}},
	}}}}}}
	got := wordsFromResponse(resp, 60_000)
	if len(got) != 2 || got[0].StartMs != 60_400 || got[0].EndMs != 61_100 || got[1].StartMs >= 0 {
		t.Fatalf("got %+v", got)
	}
	if len(wordsFromResponse(&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{}}}, 0)) != 0 {
		t.Fatal("no content should give no words")
	}
}

func TestParseProbe(t *testing.T) {
	out := `{"streams":[{"codec_type":"video","r_frame_rate":"24000/1001"},{"codec_type":"audio","r_frame_rate":"0/0"}],"format":{"duration":"88.142993"}}`
	p, err := parseProbe(out)
	if err != nil || p.DurationMs != 88_142 || p.FrameRate != "24000/1001" || !p.HasAudio {
		t.Fatalf("got %+v %v", p, err)
	}
	if f := p.fps(); f.Num != 24000 || f.Den != 1001 {
		t.Fatalf("fps %+v", f)
	}
}

func TestParseCutsAndSilences(t *testing.T) {
	cuts := parseCuts("[Parsed_showinfo_2 @ 0x1] n:0 pts:1 pts_time:12.512 duration\n... pts_time:40.04 x")
	if len(cuts) != 2 || cuts[0] != 12_512 || cuts[1] != 40_040 {
		t.Fatalf("cuts %v", cuts)
	}
	sil := parseSilences("[silencedetect @ 0x] silence_start: 1.5\n[silencedetect @ 0x] silence_end: 2.25 | silence_duration: 0.75")
	if len(sil) != 1 || sil[0] != (Interval{1500, 2250}) {
		t.Fatalf("silences %v", sil)
	}
}
