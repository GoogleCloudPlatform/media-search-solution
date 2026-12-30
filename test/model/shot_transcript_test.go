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

package model_test

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"github.com/stretchr/testify/assert"
)

func TestFormatShotEmbedTextWithTranscript(t *testing.T) {
	base := &model.Shot{
		Description:  "A runner crosses the bridge.",
		People:       []string{"a runner", "a cyclist"},
		OnScreenText: "EXIT 4",
	}
	wantBase := model.FormatShotEmbedText(base)

	// Empty or whitespace-only transcript must be byte-for-byte unchanged.
	withEmpty := *base
	withEmpty.Transcript = ""
	assert.Equal(t, wantBase, model.FormatShotEmbedText(&withEmpty))

	withSpaces := *base
	withSpaces.Transcript = "  \t\n "
	assert.Equal(t, wantBase, model.FormatShotEmbedText(&withSpaces))

	// Non-empty transcript is trimmed and appended after a newline.
	withSpoken := *base
	withSpoken.Transcript = "  Keep moving forward. \n"
	assert.Equal(t, wantBase+"\nSpoken: Keep moving forward.", model.FormatShotEmbedText(&withSpoken))

	// Transcript alone still produces a non-empty embed string.
	assert.Equal(t, "Spoken: Hello there.", model.FormatShotEmbedText(&model.Shot{
		Transcript: " Hello there. ",
	}))

	// Whitespace-only across all fields yields empty string.
	assert.Equal(t, "", model.FormatShotEmbedText(&model.Shot{
		Description:  " ",
		OnScreenText: "\t",
		Transcript:   "\n ",
	}))

	// Exactly MaxShotEmbedTranscriptRunes characters is kept verbatim.
	exact := strings.Repeat("a", model.MaxShotEmbedTranscriptRunes)
	assert.Equal(t, "Spoken: "+exact, model.FormatShotEmbedText(&model.Shot{Transcript: exact}))

	// A long monologue is capped in FormatShotEmbedText without mutating Shot.Transcript.
	longASCII := strings.Repeat("word ", 400) // 2000 runes
	longShot := *base
	longShot.Transcript = longASCII
	gotLong := model.FormatShotEmbedText(&longShot)
	assert.Equal(t, longASCII, longShot.Transcript, "Shot.Transcript must not be mutated")
	assert.True(t, strings.HasPrefix(gotLong, wantBase+"\nSpoken: "))
	spokenPart := strings.TrimPrefix(gotLong, wantBase+"\nSpoken: ")
	assert.LessOrEqual(t, utf8.RuneCountInString(spokenPart), model.MaxShotEmbedTranscriptRunes)
	assert.Greater(t, utf8.RuneCountInString(spokenPart), model.MaxShotEmbedTranscriptRunes-5)

	// Multi-byte UTF-8 transcript is truncated cleanly on a rune boundary.
	longUTF8 := strings.Repeat("é", model.MaxShotEmbedTranscriptRunes+250)
	gotUTF8 := model.FormatShotEmbedText(&model.Shot{Transcript: longUTF8})
	utf8Spoken := strings.TrimPrefix(gotUTF8, "Spoken: ")
	assert.True(t, utf8.ValidString(gotUTF8))
	assert.Equal(t, model.MaxShotEmbedTranscriptRunes, utf8.RuneCountInString(utf8Spoken))
}

func TestShotTranscriptJSON(t *testing.T) {
	// Empty transcript and false continuation flags are omitted from JSON.
	rawEmpty, err := json.Marshal(&model.Shot{Index: 2, StartMs: 3000, EndMs: 6000})
	if err != nil {
		t.Fatalf("json.Marshal empty shot: %v", err)
	}
	var mEmpty map[string]any
	if err := json.Unmarshal(rawEmpty, &mEmpty); err != nil {
		t.Fatalf("json.Unmarshal empty shot: %v", err)
	}
	assert.NotContains(t, mEmpty, "transcript")
	assert.NotContains(t, mEmpty, "transcript_continues_prev")
	assert.NotContains(t, mEmpty, "transcript_continues_next")

	// Populated transcript and true continuation flag are serialized; false flag is omitted.
	rawPop, err := json.Marshal(&model.Shot{
		Index:                   1,
		StartMs:                 0,
		EndMs:                   3000,
		Transcript:              "Good morning",
		TranscriptContinuesPrev: false,
		TranscriptContinuesNext: true,
	})
	if err != nil {
		t.Fatalf("json.Marshal populated shot: %v", err)
	}
	var mPop map[string]any
	if err := json.Unmarshal(rawPop, &mPop); err != nil {
		t.Fatalf("json.Unmarshal populated shot: %v", err)
	}
	assert.Equal(t, "Good morning", mPop["transcript"])
	assert.NotContains(t, mPop, "transcript_continues_prev")
	assert.Equal(t, true, mPop["transcript_continues_next"])
}
