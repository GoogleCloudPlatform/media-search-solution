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

package batch

import (
	"reflect"
	"testing"
)

func TestBounds(t *testing.T) {
	tests := []struct {
		name    string
		n, size int
		want    [][2]int
	}{
		{name: "empty", n: 0, size: 100, want: nil},
		{name: "single_item", n: 1, size: 100, want: [][2]int{{0, 1}}},
		{name: "exact_batch", n: 100, size: 100, want: [][2]int{{0, 100}}},
		// Regression: the previous insert loop (range n/size) dropped the final partial batch.
		{name: "partial_last_batch", n: 250, size: 100, want: [][2]int{{0, 100}, {100, 200}, {200, 250}}},
		{name: "one_extra_item", n: 201, size: 100, want: [][2]int{{0, 100}, {100, 200}, {200, 201}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Bounds(tc.n, tc.size)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Bounds(%d, %d) = %v, want %v", tc.n, tc.size, got, tc.want)
			}
		})
	}
}

func TestBoundsPanicsOnNonPositiveSize(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Errorf("Bounds(10, 0) did not panic, want panic")
		}
	}()
	Bounds(10, 0)
}
