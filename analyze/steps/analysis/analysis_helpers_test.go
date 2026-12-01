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

package main

import (
	"reflect"
	"testing"
)

func TestTimeToSeconds(t *testing.T) {
	ok := map[string]int{
		"00:00:00": 0,
		"00:01:05": 65,
		"01:00:00": 3600,
		"02:03:04": 7384,
		"00:06":    6, // MM:SS, as returned by gemini-3.8-flash for short clips
		"01:59":    119,
		"75:00":    4500, // MM:SS with minutes > 59 (long video, no hours field)
		" 00:10 ":  10,
	}
	for in, want := range ok {
		got, err := timeToSeconds(in)
		if err != nil || got != want {
			t.Errorf("timeToSeconds(%q) = %d, %v; want %d, nil", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "12", "aa:bb", "00:60", "00:00:60", "1:2:3:4", "-1:00", "00:5x"} {
		if got, err := timeToSeconds(bad); err == nil {
			t.Errorf("timeToSeconds(%q) = %d, nil; want error", bad, got)
		}
	}
}

func TestBatchBounds(t *testing.T) {
	cases := []struct {
		n, size int
		want    [][2]int
	}{
		{0, 100, nil},
		{1, 100, [][2]int{{0, 1}}},
		{100, 100, [][2]int{{0, 100}}},
		// Regression: the previous loop (range n/size) dropped the final partial batch.
		{250, 100, [][2]int{{0, 100}, {100, 200}, {200, 250}}},
		{201, 100, [][2]int{{0, 100}, {100, 200}, {200, 201}}},
	}
	for _, c := range cases {
		got := batchBounds(c.n, c.size)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("batchBounds(%d, %d) = %v; want %v", c.n, c.size, got, c.want)
		}
		covered := 0
		for _, b := range got {
			covered += b[1] - b[0]
		}
		if covered != c.n {
			t.Errorf("batchBounds(%d, %d) covers %d items; want %d", c.n, c.size, covered, c.n)
		}
	}
}
