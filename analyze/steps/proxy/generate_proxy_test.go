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
	"testing"

	common "github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
)

func TestDefaultArgs(t *testing.T) {
	got, err := common.BuildCommandArgs(DefaultArgsStringTemplate, "/mnt/hi/in.mov", "740", "/tmp/out")
	if err != nil {
		t.Fatalf("BuildCommandArgs() error = %v", err)
	}
	want := []string{
		"-analyzeduration", "0", "-probesize", "5000000", "-y", "-hide_banner",
		"-i", "/mnt/hi/in.mov",
		// One argument: \, keeps the comma inside min() from splitting the filter graph.
		"-filter:v", `scale=w=trunc(min(iw\,740)/2)*2:h=-2`,
		"-movflags", "+faststart",
		"-f", "mp4", "/tmp/out",
	}
	if !slices.Equal(got, want) {
		t.Errorf("BuildCommandArgs(DefaultArgsStringTemplate) =\n%q\nwant\n%q", got, want)
	}
}
