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

// Package batch splits work into fixed-size batches, for example to respect
// the row limit of BigQuery streaming inserts.
package batch

// Bounds splits n items into consecutive [start, end) index ranges of at most
// size items each. Every item is covered exactly once, including a final
// partial batch. It returns nil when n <= 0 and panics if size <= 0.
func Bounds(n, size int) [][2]int {
	if size <= 0 {
		panic("batch.Bounds: size must be positive")
	}
	var out [][2]int
	for start := 0; start < n; start += size {
		out = append(out, [2]int{start, min(start+size, n)})
	}
	return out
}
