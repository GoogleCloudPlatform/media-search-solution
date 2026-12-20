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
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

func encodeSolidJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func encodeGradientJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			v := uint8((x * 255) / max(1, w-1))
			img.SetRGBA(x, y, color.RGBA{R: v, G: v, B: v, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestNormalizeDescribeFrames(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "adaptive", false},
		{"adaptive", "adaptive", false},
		{"tri", "tri", false},
		{"middle", "middle", false},
		{"single", "", true},
		{"ADAPTIVE", "", true},
	}
	for _, tc := range cases {
		got, err := normalizeDescribeFrames(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("normalizeDescribeFrames(%q) = (%q, %v), want (%q, err=%v)", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestFrameTimestampsMs(t *testing.T) {
	tests := []struct {
		name                string
		startMs, endMs      int64
		wantF, wantM, wantL int64
	}{
		{"long shot capped 150ms margin", 1000, 5000, 1150, 3000, 4850},
		{"short shot proportional margin", 1000, 1600, 1100, 1300, 1500},
		{"exact 900ms hits 150ms margin", 0, 900, 150, 450, 750},
		{"tiny shot 2ms", 100, 102, 100, 101, 102},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, m, l := frameTimestampsMs(tc.startMs, tc.endMs)
			if f != tc.wantF || m != tc.wantM || l != tc.wantL {
				t.Errorf("frameTimestampsMs(%d, %d) = (%d, %d, %d), want (%d, %d, %d)",
					tc.startMs, tc.endMs, f, m, l, tc.wantF, tc.wantM, tc.wantL)
			}
		})
	}
}

func TestAdaptiveFrameTimestampsMs(t *testing.T) {
	tests := []struct {
		name      string
		startMs   int64
		endMs     int64
		mode      string
		maxFrames int
		want      []int64
	}{
		{"equal start and end", 1000, 1000, "adaptive", 6, nil},
		{"inverted span", 2000, 1000, "adaptive", 6, nil},
		{"adaptive < 350ms returns mid only", 1000, 1349, "adaptive", 6, []int64{1174}},
		{"adaptive empty mode defaults to adaptive", 1000, 1300, "", 0, []int64{1150}},
		{"adaptive 350ms returns tri", 1000, 1350, "adaptive", 6, []int64{1058, 1175, 1292}},
		{"adaptive 8000ms returns tri", 1000, 9000, "adaptive", 6, []int64{1150, 5000, 8850}},
		{"adaptive 10000ms returns 4 evenly spaced", 0, 10000, "adaptive", 6, []int64{150, 3383, 6617, 9850}},
		{"adaptive >8s capped at maxFrames", 0, 30000, "adaptive", 6, []int64{150, 6090, 12030, 17970, 23910, 29850}},
		{"adaptive maxFrames default when <= 0", 0, 30000, "adaptive", 0, []int64{150, 6090, 12030, 17970, 23910, 29850}},
		{"adaptive maxFrames=1 returns mid without divide-by-zero", 0, 20000, "adaptive", 1, []int64{10000}},
		{"adaptive maxFrames=2 returns endpoints", 0, 20000, "adaptive", 2, []int64{150, 19850}},
		{"adaptive maxFrames=4 caps 20s", 0, 20000, "adaptive", 4, []int64{150, 6717, 13283, 19850}},
		{"middle mode always single mid", 0, 20000, "middle", 6, []int64{10000}},
		{"tri mode deduplicates 1ms span", 1000, 1001, "tri", 6, []int64{1000, 1001}},
		{"tri mode long shot", 0, 20000, "tri", 6, []int64{150, 10000, 19850}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := adaptiveFrameTimestampsMs(tc.startMs, tc.endMs, tc.mode, tc.maxFrames)
			if !slices.Equal(got, tc.want) {
				t.Errorf("adaptiveFrameTimestampsMs(%d, %d, %q, %d) = %v, want %v",
					tc.startMs, tc.endMs, tc.mode, tc.maxFrames, got, tc.want)
			}
		})
	}
}

func TestIsNearBlackJPEG(t *testing.T) {
	black := encodeSolidJPEG(t, 64, 36, color.RGBA{R: 0, G: 0, B: 0, A: 255})
	veryDark := encodeSolidJPEG(t, 64, 36, color.RGBA{R: 6, G: 6, B: 6, A: 255})
	bright := encodeSolidJPEG(t, 64, 36, color.RGBA{R: 200, G: 200, B: 200, A: 255})
	gradient := encodeGradientJPEG(t, 64, 36)

	// Dark background with a bright stripe (high stddev, should not be near-black).
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))
	for y := 16; y < 20; y++ {
		for x := range 64 {
			img.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	var stripeBuf bytes.Buffer
	if err := jpeg.Encode(&stripeBuf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}

	if !isNearBlackJPEG(black) {
		t.Error("expected pure black JPEG to be near-black")
	}
	if !isNearBlackJPEG(veryDark) {
		t.Error("expected very dark JPEG to be near-black")
	}
	if isNearBlackJPEG(bright) {
		t.Error("expected bright JPEG not to be near-black")
	}
	if isNearBlackJPEG(gradient) {
		t.Error("expected gradient JPEG not to be near-black")
	}
	if isNearBlackJPEG(stripeBuf.Bytes()) {
		t.Error("expected dark JPEG with bright stripe not to be near-black")
	}
	if isNearBlackJPEG(nil) || isNearBlackJPEG([]byte("not-a-jpeg")) {
		t.Error("expected empty/invalid bytes not to be near-black")
	}
}

func TestShotFrameCache(t *testing.T) {
	ctx := context.Background()

	t.Run("hit avoids duplicate extraction and isolates mutations", func(t *testing.T) {
		cache := newShotFrameCache(1024)
		calls := 0
		extract := func(context.Context, string, int64) ([]byte, error) {
			calls++
			return []byte{1, 2, 3, 4}, nil
		}
		b1, err := cache.GetOrExtract(ctx, "/mnt/b/v.mp4", 1000, extract)
		if err != nil {
			t.Fatal(err)
		}
		b1[0] = 99
		b2, err := cache.GetOrExtract(ctx, "/mnt/b/v.mp4", 1000, extract)
		if err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1", calls)
		}
		if !bytes.Equal(b2, []byte{1, 2, 3, 4}) {
			t.Errorf("cached bytes mutated: got %v, want [1 2 3 4]", b2)
		}
	})

	t.Run("FIFO eviction when exceeding maxBytes", func(t *testing.T) {
		cache := newShotFrameCache(10)
		var calls atomic.Int64
		extract := func(_ context.Context, _ string, ts int64) ([]byte, error) {
			calls.Add(1)
			return []byte{byte(ts), 0, 0, 0, 0}, nil // 5 bytes each
		}
		for _, ts := range []int64{1, 2, 3} {
			if _, err := cache.GetOrExtract(ctx, "/mnt/b/v.mp4", ts, extract); err != nil {
				t.Fatal(err)
			}
		}
		// 1 should be evicted; 2 and 3 remain.
		if _, err := cache.GetOrExtract(ctx, "/mnt/b/v.mp4", 2, extract); err != nil {
			t.Fatal(err)
		}
		if _, err := cache.GetOrExtract(ctx, "/mnt/b/v.mp4", 3, extract); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 3 {
			t.Errorf("expected 2 and 3 to hit cache, calls = %d", calls.Load())
		}
		if _, err := cache.GetOrExtract(ctx, "/mnt/b/v.mp4", 1, extract); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 4 {
			t.Errorf("expected evicted key 1 to re-extract, calls = %d", calls.Load())
		}
	})

	t.Run("oversized entry and errors are not cached", func(t *testing.T) {
		cache := newShotFrameCache(4)
		calls := 0
		extract := func(_ context.Context, _ string, ts int64) ([]byte, error) {
			calls++
			if ts == 1 {
				return nil, errors.New("eof")
			}
			return []byte{1, 2, 3, 4, 5}, nil
		}
		if _, err := cache.GetOrExtract(ctx, "/mnt/b/v.mp4", 1, extract); err == nil {
			t.Fatal("expected error")
		}
		if _, err := cache.GetOrExtract(ctx, "/mnt/b/v.mp4", 1, extract); err == nil {
			t.Fatal("expected error on retry")
		}
		if _, err := cache.GetOrExtract(ctx, "/mnt/b/v.mp4", 2, extract); err != nil {
			t.Fatal(err)
		}
		if _, err := cache.GetOrExtract(ctx, "/mnt/b/v.mp4", 2, extract); err != nil {
			t.Fatal(err)
		}
		if calls != 4 {
			t.Errorf("calls = %d, want 4", calls)
		}
	})

	t.Run("nil cache passes through and concurrent access is race-free", func(t *testing.T) {
		var nilCache *shotFrameCache
		out, err := nilCache.GetOrExtract(ctx, "/mnt/b/v.mp4", 10, func(context.Context, string, int64) ([]byte, error) {
			return []byte{7}, nil
		})
		if err != nil || !bytes.Equal(out, []byte{7}) {
			t.Fatalf("nil cache = (%v, %v), want ([7], nil)", out, err)
		}

		cache := newShotFrameCache(64)
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := range 20 {
					ts := int64((id + i) % 10)
					_, _ = cache.GetOrExtract(ctx, "/mnt/b/v.mp4", ts, func(context.Context, string, int64) ([]byte, error) {
						return make([]byte, 10), nil
					})
				}
			}(g)
		}
		wg.Wait()
	})
}

func TestExtractFrameJPEGValidation(t *testing.T) {
	if _, err := extractFrameJPEG(context.Background(), "relative/path.mp4", 100); err == nil {
		t.Error("expected error for relative media path")
	}
	if _, err := extractFrameJPEG(context.Background(), "/mnt/b/bad\nname.mp4", 100); err == nil {
		t.Error("expected error for control character in media path")
	}
}
