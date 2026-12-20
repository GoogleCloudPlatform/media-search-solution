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

func TestShotsSaveThumbnailsConfig(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		want  bool
	}{
		{
			name:  "omitted defaults to false",
			files: []string{"[shots]\nenabled = true\nembed = true\n"},
			want:  false,
		},
		{
			name:  "explicit true",
			files: []string{"[shots]\nsave_thumbnails = true\n"},
			want:  true,
		},
		{
			name: "overlay overrides true to false",
			files: []string{
				"[shots]\nsave_thumbnails = true\n",
				"[shots]\nsave_thumbnails = false\n",
			},
			want: false,
		},
		{
			name: "overlay without key keeps base value",
			files: []string{
				"[shots]\nsave_thumbnails = true\n",
				"[shots]\nembed = true\n",
			},
			want: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := NewConfig()
			for _, src := range tc.files {
				if _, err := toml.Decode(src, cfg); err != nil {
					t.Fatalf("toml.Decode(%q) error: %v", src, err)
				}
			}
			if cfg.Shots.SaveThumbnails != tc.want {
				t.Errorf("Shots.SaveThumbnails = %v, want %v", cfg.Shots.SaveThumbnails, tc.want)
			}
		})
	}
}
