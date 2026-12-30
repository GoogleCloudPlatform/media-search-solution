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

package model

import "testing"

func TestShotThumbnailRelPath(t *testing.T) {
	tests := []struct {
		name     string
		fileName string
		seq      int
		shotIdx  int
		want     string
	}{
		{"bare filename", "clip_01.mp4", 1, 2, "_derived/thumbnails/clip_01.mp4/seg_1_shot_2.jpg"},
		{"nested object path preserves subdirectory prefix", "folder/sub/clip_01.mp4", 3, 4, "_derived/thumbnails/folder/sub/clip_01.mp4/seg_3_shot_4.jpg"},
		{"distinct prefixes do not collide (a)", "a/clip.mp4", 1, 1, "_derived/thumbnails/a/clip.mp4/seg_1_shot_1.jpg"},
		{"distinct prefixes do not collide (b)", "b/clip.mp4", 1, 1, "_derived/thumbnails/b/clip.mp4/seg_1_shot_1.jpg"},
		{"duplicate slashes and dot segments normalized", "folder//./sub/clip_01.mp4", 1, 1, "_derived/thumbnails/folder/sub/clip_01.mp4/seg_1_shot_1.jpg"},
		{"leading slash stripped", "/abs/clip.mp4", 2, 1, "_derived/thumbnails/abs/clip.mp4/seg_2_shot_1.jpg"},
		{"parent traversal rejected", "../evil.mp4", 1, 5, ""},
		{"nested parent traversal rejected", "a/../b/clip.mp4", 1, 5, ""},
		{"leading slash parent traversal rejected", "/../evil.mp4", 1, 5, ""},
		{"trailing slash rejected", "folder/sub/", 1, 1, ""},
		{"empty filename", "", 1, 1, ""},
		{"dot filename", ".", 1, 1, ""},
		{"dotdot filename", "..", 1, 1, ""},
		{"root slash", "/", 1, 1, ""},
		{"zero sequence rejected", "clip.mp4", 0, 1, ""},
		{"negative sequence rejected", "clip.mp4", -1, 1, ""},
		{"zero shot index rejected", "clip.mp4", 1, 0, ""},
		{"negative shot index rejected", "clip.mp4", 1, -2, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShotThumbnailRelPath(tc.fileName, tc.seq, tc.shotIdx); got != tc.want {
				t.Errorf("ShotThumbnailRelPath(%q, %d, %d) = %q, want %q", tc.fileName, tc.seq, tc.shotIdx, got, tc.want)
			}
		})
	}
}
