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

// Shared shot-frame extraction, adaptive sampling timestamps, lightweight
// near-black detection, and bounded in-memory frame caching for shot
// descriptions (and downstream visual embedding reuse).

import (
	"bytes"
	"context"
	"fmt"
	"image/jpeg"
	"math"
	"os/exec"
	"sync"

	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
)

const (
	describeFramesAdaptive = "adaptive"
	describeFramesTri      = "tri"
	describeFramesMiddle   = "middle"

	defaultDescribeMaxFrames   = 6
	defaultShotFrameCacheBytes = 128 << 20 // 128 MiB

	shortShotSingleFrameMs = 350
	triFrameMaxDurationMs  = 8000
	adaptiveFrameStepMs    = 2500.0

	nearBlackGridSize    = 32
	nearBlackMeanLimit   = 12.0
	nearBlackStddevLimit = 8.0

	frameExtractArgs = "-v error -ss %s -i %s -frames:v 1 -vf scale=512:-2 -q:v 5 -f image2pipe -vcodec mjpeg pipe:1"
)

type frameExtractor func(ctx context.Context, mediaPath string, tsMs int64) ([]byte, error)

func normalizeDescribeFrames(mode string) (string, error) {
	if mode == "" {
		return describeFramesAdaptive, nil
	}
	switch mode {
	case describeFramesAdaptive, describeFramesTri, describeFramesMiddle:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid shots.describe_frames %q: must be %q, %q, or %q",
			mode, describeFramesAdaptive, describeFramesTri, describeFramesMiddle)
	}
}

// frameTimestampsMs returns the first, middle, and last frame sample timestamps
// (in ms) for a shot span [startMs, endMs], inset from the edges by
// min(150, (endMs-startMs)/6) ms to avoid cut/transition artifacts.
func frameTimestampsMs(startMs, endMs int64) (first, middle, last int64) {
	dur := endMs - startMs
	margin := min(int64(150), dur/6)
	return startMs + margin, startMs + dur/2, endMs - margin
}

// adaptiveFrameTimestampsMs returns deduplicated sample timestamps (in ms,
// preserving order) for a shot span [startMs, endMs] according to mode:
//   - "middle": single midpoint frame.
//   - "tri": [first, middle, last] from frameTimestampsMs.
//   - "adaptive" (default): midpoint only for dur < 350 ms; [first, middle,
//     last] for 350..8000 ms; evenly spaced frames from startMs+margin to
//     endMs-margin (n = min(maxFrames, max(3, round(dur/2500)))) for longer shots.
//
// Returns nil when endMs <= startMs. maxFrames <= 0 defaults to 6.
func adaptiveFrameTimestampsMs(startMs, endMs int64, mode string, maxFrames int) []int64 {
	if endMs <= startMs {
		return nil
	}
	if maxFrames <= 0 {
		maxFrames = defaultDescribeMaxFrames
	}
	dur := endMs - startMs
	mid := startMs + dur/2

	switch mode {
	case describeFramesMiddle:
		return []int64{mid}
	case describeFramesTri:
		first, middle, last := frameTimestampsMs(startMs, endMs)
		return dedupInt64([]int64{first, middle, last})
	default: // describeFramesAdaptive or ""
		if dur < shortShotSingleFrameMs {
			return []int64{mid}
		}
		first, middle, last := frameTimestampsMs(startMs, endMs)
		if dur <= triFrameMaxDurationMs {
			return dedupInt64([]int64{first, middle, last})
		}
		n := min(maxFrames, max(3, int(math.Round(float64(dur)/adaptiveFrameStepMs))))
		if n <= 1 {
			return []int64{mid}
		}
		span := float64(last - first)
		ts := make([]int64, n)
		for i := range n {
			ts[i] = first + int64(math.Round(span*float64(i)/float64(n-1)))
		}
		return dedupInt64(ts)
	}
}

func dedupInt64(in []int64) []int64 {
	if len(in) <= 1 {
		return in
	}
	out := make([]int64, 0, len(in))
	seen := make(map[int64]struct{}, len(in))
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func extractFrameJPEG(ctx context.Context, mediaPath string, tsMs int64) ([]byte, error) {
	if err := common.ValidateMediaPath(mediaPath); err != nil {
		return nil, err
	}
	if tsMs < 0 {
		tsMs = 0
	}
	args, err := common.BuildCommandArgs(frameExtractArgs, formatMicros(tsMs*1000), mediaPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, ffmpegPath(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("extract frame at %d ms: %w: %s", tsMs, err, tail(stderr.String(), maxStoredErrorBytes))
	}
	if stdout.Len() == 0 {
		return nil, fmt.Errorf("extract frame at %d ms produced empty JPEG: %s", tsMs, tail(stderr.String(), maxStoredErrorBytes))
	}
	return stdout.Bytes(), nil
}

// isNearBlackJPEG decodes jpegBytes, subsamples at most a 32x32 grid, and
// reports whether Rec.601 luma (0..255) has mean < 12.0 and stddev < 8.0.
// Returns false on empty input or decode errors.
func isNearBlackJPEG(jpegBytes []byte) bool {
	if len(jpegBytes) == 0 {
		return false
	}
	img, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		return false
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return false
	}
	stepX := (w + nearBlackGridSize - 1) / nearBlackGridSize
	stepY := (h + nearBlackGridSize - 1) / nearBlackGridSize

	var sum, sumSq float64
	var count float64
	for y := bounds.Min.Y; y < bounds.Max.Y; y += stepY {
		for x := bounds.Min.X; x < bounds.Max.X; x += stepX {
			r, g, b, _ := img.At(x, y).RGBA()
			luma := 0.299*float64(r>>8) + 0.587*float64(g>>8) + 0.114*float64(b>>8)
			sum += luma
			sumSq += luma * luma
			count++
		}
	}
	if count == 0 {
		return false
	}
	mean := sum / count
	variance := max(0, sumSq/count-mean*mean)
	return mean < nearBlackMeanLimit && math.Sqrt(variance) < nearBlackStddevLimit
}

type shotFrameKey struct {
	mediaPath string
	tsMs      int64
}

// shotFrameCache is a concurrency-safe, byte-bounded FIFO cache of extracted
// JPEG frames keyed by (mediaPath, tsMs).
type shotFrameCache struct {
	mu        sync.Mutex
	maxBytes  int64
	usedBytes int64
	entries   map[shotFrameKey][]byte
	order     []shotFrameKey
}

func newShotFrameCache(maxBytes int64) *shotFrameCache {
	if maxBytes <= 0 {
		maxBytes = defaultShotFrameCacheBytes
	}
	return &shotFrameCache{
		maxBytes: maxBytes,
		entries:  make(map[shotFrameKey][]byte),
	}
}

// GetOrExtract returns the cached JPEG for (mediaPath, tsMs), or calls extract
// without holding the cache lock and stores the result if it fits within
// maxBytes. A nil cache passes through directly to extract.
func (c *shotFrameCache) GetOrExtract(ctx context.Context, mediaPath string, tsMs int64, extract frameExtractor) ([]byte, error) {
	if c == nil {
		return extract(ctx, mediaPath, tsMs)
	}
	key := shotFrameKey{mediaPath: mediaPath, tsMs: tsMs}
	c.mu.Lock()
	if cached, ok := c.entries[key]; ok {
		out := bytes.Clone(cached)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	data, err := extract(ctx, mediaPath, tsMs)
	if err != nil {
		return nil, err
	}
	stored := bytes.Clone(data)
	size := int64(len(stored))
	if size <= c.maxBytes {
		c.mu.Lock()
		if existing, ok := c.entries[key]; ok {
			out := bytes.Clone(existing)
			c.mu.Unlock()
			return out, nil
		}
		for c.usedBytes+size > c.maxBytes && len(c.order) > 0 {
			oldest := c.order[0]
			c.order[0] = shotFrameKey{}
			c.order = c.order[1:]
			if old, ok := c.entries[oldest]; ok {
				c.usedBytes -= int64(len(old))
				delete(c.entries, oldest)
			}
		}
		if len(c.entries) == 0 {
			c.order = nil
		} else if cap(c.order) > 4*len(c.order) && len(c.order) > 64 {
			c.order = append([]shotFrameKey(nil), c.order...)
		}
		c.entries[key] = stored
		c.order = append(c.order, key)
		c.usedBytes += size
		c.mu.Unlock()
	}
	return bytes.Clone(stored), nil
}
