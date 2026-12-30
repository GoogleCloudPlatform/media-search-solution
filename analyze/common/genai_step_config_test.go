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

package common

import (
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"google.golang.org/genai"
)

func TestClipInterval(t *testing.T) {
	tests := []struct {
		name               string
		cfg                GenerateContentConfig
		wantStart, wantEnd time.Duration
	}{
		{"seconds", GenerateContentConfig{StartOffset: 300, EndOffset: 600}, 300 * time.Second, 600 * time.Second},
		{"milliseconds override seconds", GenerateContentConfig{StartOffset: 1, EndOffset: 2, StartOffsetMs: 10_010, EndOffsetMs: 25_500}, 10_010 * time.Millisecond, 25_500 * time.Millisecond},
		{"ms start of zero is allowed", GenerateContentConfig{StartOffsetMs: 0, EndOffsetMs: 1_500}, 0, 1_500 * time.Millisecond},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			start, end := tc.cfg.clipInterval()
			if start != tc.wantStart || end != tc.wantEnd {
				t.Errorf("%+v.clipInterval() = (%v, %v), want (%v, %v)", tc.cfg, start, end, tc.wantStart, tc.wantEnd)
			}
		})
	}
}

func TestClippedContents(t *testing.T) {
	const uri = "gs://low-res/_derived/clips/film.mp4/3.mp4"
	got := clippedContents("Describe the segment.", uri, 1_300*time.Millisecond, 5_700*time.Millisecond)
	if len(got) != 1 || got[0].Role != genai.RoleUser || len(got[0].Parts) != 2 {
		t.Fatalf("clippedContents(...) = %+v, want one user content with a text part and a video part", got)
	}
	if text := got[0].Parts[0].Text; text != "Describe the segment." {
		t.Errorf("clippedContents(...) text = %q, want %q", text, "Describe the segment.")
	}
	video := got[0].Parts[1]
	if video.FileData == nil || video.FileData.FileURI != uri || video.FileData.MIMEType != GENAI_INPUT_FILE_TYPE {
		t.Errorf("clippedContents(...) file = %+v, want %s (%s)", video.FileData, uri, GENAI_INPUT_FILE_TYPE)
	}
	if m := video.VideoMetadata; m == nil || m.StartOffset != 1_300*time.Millisecond || m.EndOffset != 5_700*time.Millisecond {
		t.Errorf("clippedContents(...) video metadata = %+v, want offsets 1.3s-5.7s", m)
	}
}

func TestUserPartsContents(t *testing.T) {
	parts := []*genai.Part{
		genai.NewPartFromText("Shot 1"),
		genai.NewPartFromBytes([]byte{0xff, 0xd8}, "image/jpeg"),
	}
	got := userPartsContents(parts)
	if len(got) != 1 || got[0].Role != genai.RoleUser || len(got[0].Parts) != 2 {
		t.Fatalf("userPartsContents(...) = %+v, want one user content with 2 parts", got)
	}
	if got[0].Parts[0].Text != "Shot 1" {
		t.Errorf("part 0 text = %q, want %q", got[0].Parts[0].Text, "Shot 1")
	}
	if got[0].Parts[1].InlineData == nil || got[0].Parts[1].InlineData.MIMEType != "image/jpeg" {
		t.Errorf("part 1 inline data = %+v, want image/jpeg", got[0].Parts[1].InlineData)
	}
}

func TestGenerateContentConfigOptions(t *testing.T) {
	var nilCfg *GenerateContentConfig
	if got := nilCfg.contentOptions(); got != nil {
		t.Errorf("nil.contentOptions() = %+v, want nil", got)
	}
	if got := (&GenerateContentConfig{}).contentOptions(); got != nil {
		t.Errorf("empty.contentOptions() = %+v, want nil", got)
	}
	want := cloud.GenerateContentOptions{
		MediaResolution: genai.MediaResolutionLow,
		ThinkingLevel:   genai.ThinkingLevelLow,
	}
	got := (&GenerateContentConfig{
		MediaResolution: genai.MediaResolutionLow,
		ThinkingLevel:   genai.ThinkingLevelLow,
	}).contentOptions()
	if got == nil || *got != want {
		t.Errorf("contentOptions() = %+v, want %+v", got, want)
	}
	onlyThinking := (&GenerateContentConfig{ThinkingLevel: genai.ThinkingLevelHigh}).contentOptions()
	if onlyThinking == nil || onlyThinking.MediaResolution != "" || onlyThinking.ThinkingLevel != genai.ThinkingLevelHigh {
		t.Errorf("onlyThinking = %+v, want ThinkingLevelHigh only", onlyThinking)
	}
}
