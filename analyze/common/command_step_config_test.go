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
//
// Author: kingman (Charlie Wang)

package common

import (
	"reflect"
	"testing"
)

const proxyTemplate = "-analyzeduration 0 -probesize 5000000 -y -hide_banner -i %s -filter:v scale=w=%s:h=trunc(ow/a/2)*2 -f mp4 %s"

func TestBuildCommandArgs_KeepsMaliciousFileNameInSingleArg(t *testing.T) {
	// A GCS object name crafted to inject extra ffmpeg options/outputs.
	malicious := "/mnt/bucket/clip.mp4 -f image2 /tmp/pwned_%03d.png"
	got, err := BuildCommandArgs(proxyTemplate, malicious, "740", "/tmp/out")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{
		"-analyzeduration", "0", "-probesize", "5000000", "-y", "-hide_banner",
		"-i", malicious,
		"-filter:v", "scale=w=740:h=trunc(ow/a/2)*2",
		"-f", "mp4", "/tmp/out",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestBuildCommandArgs_FFprobeTemplate(t *testing.T) {
	tmpl := "-v error -show_entries format=duration -of default=noprint_wrappers=1:nokey=1 %s"
	path := "/mnt/in/My Holiday Video.mov"
	got, err := BuildCommandArgs(tmpl, path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got[len(got)-1] != path {
		t.Fatalf("expected last arg to be the full path %q, got %q", path, got[len(got)-1])
	}
	if len(got) != 7 {
		t.Fatalf("expected 7 args, got %d: %q", len(got), got)
	}
}

func TestBuildCommandArgs_RejectsControlCharacters(t *testing.T) {
	if _, err := BuildCommandArgs("-i %s", "/mnt/a\nb.mp4"); err == nil {
		t.Fatal("expected error for value containing a newline")
	}
}

func TestBuildCommandArgs_PlaceholderCountMismatch(t *testing.T) {
	if _, err := BuildCommandArgs("-i %s -o %s", "/mnt/a.mp4"); err == nil {
		t.Fatal("expected error when too few values are provided")
	}
	if _, err := BuildCommandArgs("-i %s", "/mnt/a.mp4", "extra"); err == nil {
		t.Fatal("expected error when too many values are provided")
	}
}

func TestValidateMediaPath(t *testing.T) {
	cases := []struct {
		path string
		ok   bool
	}{
		{"/mnt/bucket/video.mp4", true},
		{"/mnt/bucket/video with spaces.mp4", true},
		{"-i", false},
		{"concat:/etc/passwd|/mnt/a.mp4", false},
		{"http://attacker.example/x.m3u8", false},
		{"relative/video.mp4", false},
		{"/mnt/bucket/evil\r.mp4", false},
	}
	for _, c := range cases {
		err := ValidateMediaPath(c.path)
		if (err == nil) != c.ok {
			t.Errorf("ValidateMediaPath(%q) err=%v, want ok=%v", c.path, err, c.ok)
		}
	}
}
