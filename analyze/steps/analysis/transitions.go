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

// Pure-Go visual transition detectors running on the single 32x24 grayscale
// thumbnail stream emitted by the cut pass:
//   - detectFades: contiguous black/white runs whose two sides differ.
//   - detectGradualTransitions: 3-scale monotonic linear blend fit (dissolves,
//     fades, dips and missed step cuts), run on the 4 fps subsampled grid.

import (
	"math"
	"sort"
)

const (
	thumbWidth        = 32
	thumbHeight       = 24
	thumbPixels       = thumbWidth * thumbHeight        // 768 bytes per frame
	thumbFPS          = 8                               // 125 ms ticks; 2x multiple of the 4 fps blend grid
	thumbStepMs       = 1000 / thumbFPS                 // 125 ms
	dissolveSubsample = thumbFPS / 4                    // take every even frame -> 4 fps
	dissolveStepMs    = thumbStepMs * dissolveSubsample // 250 ms

	fadeBlackMax     = 25   // round(0.10 * 255), matches blackdetect pix_th=0.10
	fadeWhiteMin     = 230  // round(0.90 * 255), matches negate + pix_th=0.10
	fadePicThreshold = 0.98 // matches blackdetect pic_th=0.98
	fadeAcrossMin    = 10.0 // endpoint MAD (0-255) to reject dark continuous shots
	fadeSideOffsetMs = 500  // offset outside [StartMs, EndMs] for endpoint MAD
	defaultFadeMinMs = 200

	// Loose storage floors for gradual transitions so offline retuning (e.g.
	// raising dissolve_residual_max to 0.30) does not require re-decoding.
	storeResidualFloor = 0.35
	storeAcrossFloor   = 15.0
	blendMonoSlack     = 0.15 // allowed upward alpha jitter between consecutive inner frames
	blendNMSMs         = 1500 // minimum separation between kept crossings
	blendExcludeMs     = 500  // drop crossings within 500 ms of a guarded cut or fade interval
	blendCutAlphaDrop  = 0.8  // alpha drop within 1-2 steps (0.25-0.5 s) classifies as "cut"
)

var (
	blendHalfWidths = [...]int{3, 4, 6} // 0.75, 1.0, 1.5 s at 4 fps
	fadeMinPixels   = int(math.Ceil(fadePicThreshold * thumbPixels))
)

// Fade colors stored in CandidateData.Fades.
const (
	FadeBlack = "black"
	FadeWhite = "white"
)

// GradualTransition kinds stored in CandidateData.Transitions.
const (
	GradualDissolve = "dissolve"
	GradualFade     = "fade"
	GradualDip      = "dip"
	GradualCut      = "cut"
)

// Fade is a contiguous black or white stretch whose two sides differ.
type Fade struct {
	StartMs int64   `json:"start_ms"`
	EndMs   int64   `json:"end_ms"`
	MidMs   int64   `json:"mid_ms"`
	Color   string  `json:"color"`  // "black" or "white"
	Across  float64 `json:"across"` // endpoint MAD (0-255), 500 ms outside [StartMs, EndMs]
}

// GradualTransition is a monotonic linear blend fit across thumbnails.
type GradualTransition struct {
	Ms       int64   `json:"ms"`       // alpha = 0.5 crossing
	HalfMs   int64   `json:"half_ms"`  // 750, 1000 or 1500
	Residual float64 `json:"residual"` // worst relative L1 residual (stored <= 0.35)
	Across   float64 `json:"across"`   // endpoint MAD (0-255, stored >= 15)
	Kind     string  `json:"kind"`     // "dissolve", "fade", "dip", "cut"
}

func thumbAt(thumbs []byte, i int) []byte {
	off := i * thumbPixels
	return thumbs[off : off+thumbPixels]
}

// thumbMAD returns the mean absolute difference (0-255) between two thumbnails.
func thumbMAD(a, b []byte) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var sum int
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		sum += d
	}
	return float64(sum) / float64(len(a))
}

func isBlackFrame(frame []byte) bool {
	count := 0
	for _, v := range frame {
		if v <= fadeBlackMax {
			count++
		}
	}
	return count >= fadeMinPixels
}

func isWhiteFrame(frame []byte) bool {
	count := 0
	for _, v := range frame {
		if v >= fadeWhiteMin {
			count++
		}
	}
	return count >= fadeMinPixels
}

func isExtremeFrame(frame []byte) bool {
	if len(frame) == 0 {
		return false
	}
	var black, white, sum int
	for _, v := range frame {
		if v <= fadeBlackMax {
			black++
		}
		if v >= fadeWhiteMin {
			white++
		}
		sum += int(v)
	}
	mean := float64(sum) / float64(len(frame))
	return black >= fadeMinPixels || white >= fadeMinPixels || mean <= fadeBlackMax || mean >= fadeWhiteMin
}

// detectFades scans the packed 8 fps 32x24 grayscale stream for contiguous
// black and white stretches of at least fadeMinMs (rounded up to whole ticks).
// Runs touching the start or end of the stream, or whose frames 500 ms outside
// the run are out of bounds or differ by less than fadeAcrossMin, are dropped.
// Always returns a non-nil slice so callers can distinguish measured-empty from
// not-measured in JSON.
func detectFades(thumbs []byte, fadeMinMs int) []Fade {
	out := []Fade{}
	n := len(thumbs) / thumbPixels
	if n == 0 {
		return out
	}
	if fadeMinMs <= 0 {
		fadeMinMs = defaultFadeMinMs
	}
	minFrames := (fadeMinMs + thumbStepMs - 1) / thumbStepMs
	sideOffset := fadeSideOffsetMs / thumbStepMs

	scan := func(color string, match func([]byte) bool) {
		start := -1
		for i := 0; i <= n; i++ {
			ok := i < n && match(thumbAt(thumbs, i))
			if ok && start < 0 {
				start = i
				continue
			}
			if ok || start < 0 {
				continue
			}
			end := i
			runStart := start
			start = -1
			if end-runStart < minFrames || runStart == 0 || end == n {
				continue
			}
			before, after := runStart-sideOffset, end+sideOffset
			if before < 0 || after >= n {
				continue
			}
			across := thumbMAD(thumbAt(thumbs, before), thumbAt(thumbs, after))
			if across < fadeAcrossMin {
				continue
			}
			startMs := int64(runStart) * thumbStepMs
			endMs := int64(end) * thumbStepMs
			out = append(out, Fade{
				StartMs: startMs,
				EndMs:   endMs,
				MidMs:   (startMs + endMs) / 2,
				Color:   color,
				Across:  across,
			})
		}
	}
	scan(FadeBlack, isBlackFrame)
	scan(FadeWhite, isWhiteFrame)
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartMs != out[j].StartMs {
			return out[i].StartMs < out[j].StartMs
		}
		return out[i].Color < out[j].Color
	})
	return out
}

// detectGradualTransitions fits each 4 fps subsampled thumbnail position as a
// monotonic linear blend between endpoints half-width hk in {3, 4, 6} steps
// (0.75, 1.0, 1.5 s) away. It keeps the best residual per position under the
// storage floors (residual <= 0.35, across >= 15), records the alpha = 0.5
// crossing, runs 1500 ms non-maximum suppression (lowest residual wins), drops
// crossings within 500 ms of any cut in cutsMs or any kept fade interval, and
// classifies each kept hit as "fade", "dip", "cut" or "dissolve".
func detectGradualTransitions(thumbs []byte, cutsMs []int64, fades []Fade) []GradualTransition {
	out := []GradualTransition{}
	n8 := len(thumbs) / thumbPixels
	n4 := (n8 + dissolveSubsample - 1) / dissolveSubsample
	if n4 < 2*blendHalfWidths[0]+1 {
		return out
	}
	extreme := make([]bool, n4)
	for i := range n4 {
		extreme[i] = isExtremeFrame(thumbAt(thumbs, i*dissolveSubsample))
	}

	var ab [thumbPixels]int
	var full [2*6 + 1]float64 // sized for max(blendHalfWidths) == 6
	var candidates []GradualTransition

	for i := blendHalfWidths[0]; i < n4-blendHalfWidths[0]; i++ {
		bestValid := false
		var best GradualTransition
		for _, hk := range blendHalfWidths {
			if i-hk < 0 || i+hk >= n4 {
				continue
			}
			a := thumbAt(thumbs, (i-hk)*dissolveSubsample)
			b := thumbAt(thumbs, (i+hk)*dissolveSubsample)
			var sumAbs, den int
			for p := range thumbPixels {
				d := int(a[p]) - int(b[p])
				ab[p] = d
				if d < 0 {
					sumAbs -= d
				} else {
					sumAbs += d
				}
				den += d * d
			}
			across := float64(sumAbs) / thumbPixels
			if across < storeAcrossFloor || den == 0 {
				continue
			}
			invDen := 1.0 / float64(den)
			invSumAbs := 1.0 / float64(sumAbs)
			nInner := 2*hk - 1
			full[0] = 1.0
			worstRel := 0.0
			ok := true
			for k := 1; k <= nInner; k++ {
				m := thumbAt(thumbs, (i-hk+k)*dissolveSubsample)
				var num int
				for p := range thumbPixels {
					num += (int(m[p]) - int(b[p])) * ab[p]
				}
				al := float64(num) * invDen
				if al < 0 {
					al = 0
				} else if al > 1 {
					al = 1
				}
				if k > 1 && al > full[k-1]+blendMonoSlack {
					ok = false
					break
				}
				full[k] = al
				var errSum float64
				for p := range thumbPixels {
					pred := float64(b[p]) + al*float64(ab[p])
					errSum += math.Abs(float64(m[p]) - pred)
				}
				rel := errSum * invSumAbs
				if rel > storeResidualFloor {
					ok = false
					break
				}
				if rel > worstRel {
					worstRel = rel
				}
			}
			if !ok {
				continue
			}
			halfMs := int64(hk) * dissolveStepMs
			if bestValid && (worstRel > best.Residual ||
				(worstRel == best.Residual && (across < best.Across || (across == best.Across && halfMs <= best.HalfMs)))) {
				continue
			}
			full[2*hk] = 0.0
			seq := full[:2*hk+1]
			crossOffset := 0.0
			for j := range 2 * hk {
				if seq[j] >= 0.5 && seq[j+1] < 0.5 {
					crossOffset = (float64(j) + (seq[j]-0.5)/(seq[j]-seq[j+1]) - float64(hk)) * dissolveStepMs
					break
				}
			}
			best = GradualTransition{
				Ms:       int64(i)*dissolveStepMs + int64(math.Round(crossOffset)),
				HalfMs:   int64(hk) * dissolveStepMs,
				Residual: worstRel,
				Across:   across,
				Kind:     classifyGradual(extreme[i-hk:i+hk+1], seq),
			}
			bestValid = true
		}
		if bestValid {
			candidates = append(candidates, best)
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Residual != candidates[j].Residual {
			return candidates[i].Residual < candidates[j].Residual
		}
		if candidates[i].Across != candidates[j].Across {
			return candidates[i].Across > candidates[j].Across
		}
		if candidates[i].HalfMs != candidates[j].HalfMs {
			return candidates[i].HalfMs > candidates[j].HalfMs
		}
		return candidates[i].Ms < candidates[j].Ms
	})
	var kept []GradualTransition
	for _, c := range candidates {
		far := true
		for _, k := range kept {
			if abs64(c.Ms-k.Ms) < blendNMSMs {
				far = false
				break
			}
		}
		if far {
			kept = append(kept, c)
		}
	}
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].Ms != kept[j].Ms {
			return kept[i].Ms < kept[j].Ms
		}
		return kept[i].Residual < kept[j].Residual
	})

	sortedCuts := append([]int64(nil), cutsMs...)
	sort.Slice(sortedCuts, func(i, j int) bool { return sortedCuts[i] < sortedCuts[j] })
	for _, c := range kept {
		if nearAnyCut(c.Ms, sortedCuts, blendExcludeMs) || nearAnyFade(c.Ms, fades, blendExcludeMs) {
			continue
		}
		out = append(out, c)
	}
	return out
}

func classifyGradual(extreme []bool, alphas []float64) string {
	if extreme[0] || extreme[len(extreme)-1] {
		return GradualFade
	}
	for _, ex := range extreme[1 : len(extreme)-1] {
		if ex {
			return GradualDip
		}
	}
	for j := range alphas {
		if j+1 < len(alphas) && alphas[j]-alphas[j+1] >= blendCutAlphaDrop {
			return GradualCut
		}
		if j+2 < len(alphas) && alphas[j]-alphas[j+2] >= blendCutAlphaDrop {
			return GradualCut
		}
	}
	return GradualDissolve
}

func nearAnyCut(ms int64, sortedCuts []int64, tol int64) bool {
	i := sort.Search(len(sortedCuts), func(i int) bool { return sortedCuts[i] >= ms-tol })
	return i < len(sortedCuts) && sortedCuts[i] <= ms+tol
}

func nearAnyFade(ms int64, fades []Fade, tol int64) bool {
	for _, f := range fades {
		if ms >= f.StartMs-tol && ms <= f.EndMs+tol {
			return true
		}
	}
	return false
}
