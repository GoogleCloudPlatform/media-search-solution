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

package cloud

import (
	"testing"

	"github.com/BurntSushi/toml"
)

func TestSegmentationClipSegments(t *testing.T) {
	on, off := true, false
	tests := []struct {
		name  string
		files []string // decoded in order, like LoadConfig's base and environment files
		want  *bool
	}{
		{"omitted", []string{"[segmentation]\nmode = \"windowed\"\n"}, nil},
		{"false", []string{"[segmentation]\nclip_segments = false\n"}, &off},
		{"environment file without the key keeps the base value", []string{"[segmentation]\nclip_segments = true\n", "[segmentation]\nmode = \"windowed\"\n"}, &on},
		{"environment file turns it off", []string{"[segmentation]\nclip_segments = true\n", "[segmentation]\nclip_segments = false\n"}, &off},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := NewConfig()
			for _, f := range tc.files {
				if _, err := toml.Decode(f, cfg); err != nil {
					t.Fatalf("toml.Decode(%q) error: %v", f, err)
				}
			}
			got := cfg.Segmentation.ClipSegments
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("Segmentation.ClipSegments after %q = %v, want %v", tc.files, deref(got), deref(tc.want))
			}
		})
	}
}

func deref(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}
