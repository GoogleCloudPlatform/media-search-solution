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

import (
	"fmt"
	"path"
	"strings"
)

// ShotThumbnailRelPath returns the deterministic derived GCS object path for a
// shot's frame_middle JPEG: _derived/thumbnails/<file>/seg_<seq>_shot_<shotIdx>.jpg.
// Subdirectory prefixes are preserved so identically named files in different
// folders do not collide. Leading slashes are stripped, duplicate slashes and
// "." segments are normalized with path.Clean, and an empty string is returned
// when seq <= 0, shotIdx <= 0, or fileName is empty, ".", trailing-slash, or
// contains any ".." traversal segment.
func ShotThumbnailRelPath(fileName string, seq, shotIdx int) string {
	if seq <= 0 || shotIdx <= 0 {
		return ""
	}
	for _, seg := range strings.Split(fileName, "/") {
		if seg == ".." {
			return ""
		}
	}
	trimmed := strings.TrimLeft(fileName, "/")
	if trimmed == "" || strings.HasSuffix(trimmed, "/") {
		return ""
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "" || cleaned == "." {
		return ""
	}
	return fmt.Sprintf("_derived/thumbnails/%s/seg_%d_shot_%d.jpg", cleaned, seq, shotIdx)
}
