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

func TestContentCacheMetaDataKeyWithChunk(t *testing.T) {
	tests := []struct {
		start, end time.Duration
		want       string
	}{
		// Whole seconds keep the key format of earlier releases, so existing caches are reused.
		{300 * time.Second, 600 * time.Second, "ims_genai_cache_creative-flash_abc_300_600"},
		{10_010 * time.Millisecond, 25_500 * time.Millisecond, "ims_genai_cache_creative-flash_abc_10010ms_25500ms"},
	}
	for _, tc := range tests {
		if got := getContentCacheMetaDataKeyWithChunk("creative-flash", "abc", tc.start, tc.end); got != tc.want {
			t.Errorf("getContentCacheMetaDataKeyWithChunk(%q, %q, %v, %v) = %q, want %q", "creative-flash", "abc", tc.start, tc.end, got, tc.want)
		}
	}
}
