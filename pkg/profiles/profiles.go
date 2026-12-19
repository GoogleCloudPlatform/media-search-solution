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

// Package profiles parses, resolves, and lints TOML-backed ontology grounding
// profiles with single-parent inheritance.
package profiles

import (
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
)

// Supported axis grounding levels and candidate-sourcing methods.
const (
	LevelSegment = "segment"
	LevelAsset   = "asset"

	MethodEnum           = "enum"
	MethodRetrieveVerify = "retrieve_verify"

	DefaultTopK          = 25
	DefaultMaxPicks      = 3
	DefaultMinConfidence = 0.5
)

// ProfileFile is the top-level TOML document defining ontology profiles.
type ProfileFile struct {
	Profiles []Profile `toml:"profiles" json:"profiles"`
}

// Profile defines one ontology profile, optionally inheriting from a parent
// profile via Extends.
type Profile struct {
	ID               string       `toml:"id" json:"id"`
	Version          string       `toml:"version" json:"version"`
	Extends          string       `toml:"extends" json:"extends,omitempty"`
	SegmentationUnit string       `toml:"segmentation_unit" json:"segmentation_unit,omitempty"`
	Axes             []AxisConfig `toml:"axes" json:"axes,omitempty"`
	AxesAdd          []AxisConfig `toml:"axes_add" json:"axes_add,omitempty"`
	Prompts          string       `toml:"prompts" json:"prompts,omitempty"`
}

// AxisConfig binds one semantic grounding axis (for example "topic" or
// "suitability") to a pinned controlled-vocabulary scheme version.
//
// Zero values for Level, TopK, MaxPicks, and MinConfidence select their
// defaults ("segment", 25, 3, and 0.5) during Resolve.
type AxisConfig struct {
	Axis          string  `toml:"axis" json:"axis"`
	Scheme        string  `toml:"scheme" json:"scheme"`
	SchemeVersion string  `toml:"scheme_version" json:"scheme_version"`
	Root          string  `toml:"root" json:"root,omitempty"`
	Level         string  `toml:"level" json:"level,omitempty"`
	Method        string  `toml:"method" json:"method"`
	TopK          int     `toml:"top_k" json:"top_k,omitempty"`
	MaxPicks      int     `toml:"max_picks" json:"max_picks,omitempty"`
	MinConfidence float64 `toml:"min_confidence" json:"min_confidence,omitempty"`
}

// ResolvedProfile is a flattened profile after walking its inheritance chain
// root-first and applying axis defaults.
type ResolvedProfile struct {
	ID               string       `json:"id"`
	Version          string       `json:"version"`
	Chain            []string     `json:"chain"`
	SegmentationUnit string       `json:"segmentation_unit,omitempty"`
	Axes             []AxisConfig `json:"axes"`
	Prompts          string       `json:"prompts,omitempty"`
}

// Load reads and decodes a TOML profile file from path.
func Load(path string) (*ProfileFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening profiles file %s: %w", path, err)
	}
	defer f.Close()
	return LoadReader(f)
}

// LoadReader decodes a TOML profile file from r, rejecting unknown keys,
// empty profile IDs, and duplicate profile IDs.
func LoadReader(r io.Reader) (*ProfileFile, error) {
	var pf ProfileFile
	md, err := toml.NewDecoder(r).Decode(&pf)
	if err != nil {
		return nil, fmt.Errorf("decoding profiles file: %w", err)
	}
	if undec := md.Undecoded(); len(undec) > 0 {
		keys := make([]string, len(undec))
		for i, k := range undec {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("unknown profile keys: %s", strings.Join(keys, ", "))
	}
	seen := make(map[string]struct{}, len(pf.Profiles))
	for i, p := range pf.Profiles {
		id := strings.TrimSpace(p.ID)
		if id == "" {
			return nil, fmt.Errorf("profiles[%d]: id must not be empty", i)
		}
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("duplicate profile id %q", id)
		}
		seen[id] = struct{}{}
	}
	return &pf, nil
}

// Get returns the raw profile with the given ID.
func (pf *ProfileFile) Get(id string) (Profile, bool) {
	if pf == nil {
		return Profile{}, false
	}
	for _, p := range pf.Profiles {
		if p.ID == id {
			return p, true
		}
	}
	return Profile{}, false
}

// Has reports whether pf defines a profile with the given ID.
func (pf *ProfileFile) Has(id string) bool {
	_, ok := pf.Get(id)
	return ok
}

// Resolve walks the Extends chain for id root-first, detects cycles or unknown
// parents, merges Axes and AxesAdd (child entries with the same Axis override
// the parent's entry in place; new axes are appended in stable order), and
// applies axis defaults.
func (pf *ProfileFile) Resolve(id string) (*ResolvedProfile, error) {
	if pf == nil {
		return nil, fmt.Errorf("profile file must not be nil")
	}
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("profile id must not be empty")
	}
	byID := make(map[string]Profile, len(pf.Profiles))
	for _, p := range pf.Profiles {
		if _, exists := byID[p.ID]; !exists && strings.TrimSpace(p.ID) != "" {
			byID[p.ID] = p
		}
	}
	if _, ok := byID[id]; !ok {
		return nil, fmt.Errorf("unknown profile %q", id)
	}

	var chain []Profile
	var trail []string
	visiting := make(map[string]int)
	cur := id
	for cur != "" {
		if start, seen := visiting[cur]; seen {
			cycle := append(append([]string(nil), trail[start:]...), cur)
			return nil, fmt.Errorf("profile inheritance cycle: %s", strings.Join(cycle, " -> "))
		}
		p, ok := byID[cur]
		if !ok {
			parentOf := trail[len(trail)-1]
			return nil, fmt.Errorf("profile %q extends unknown parent %q", parentOf, cur)
		}
		visiting[cur] = len(trail)
		trail = append(trail, cur)
		chain = append(chain, p)
		cur = strings.TrimSpace(p.Extends)
	}

	// Reverse chain so we apply root-first.
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}

	leaf := chain[len(chain)-1]
	resolved := &ResolvedProfile{
		ID:      leaf.ID,
		Version: leaf.Version,
		Chain:   make([]string, len(chain)),
	}
	idxByAxis := make(map[string]int)
	mergeAxis := func(a AxisConfig) {
		if idx, exists := idxByAxis[a.Axis]; exists {
			resolved.Axes[idx] = a
			return
		}
		idxByAxis[a.Axis] = len(resolved.Axes)
		resolved.Axes = append(resolved.Axes, a)
	}

	for i, p := range chain {
		resolved.Chain[i] = p.ID
		if strings.TrimSpace(p.SegmentationUnit) != "" {
			resolved.SegmentationUnit = p.SegmentationUnit
		}
		if strings.TrimSpace(p.Prompts) != "" {
			resolved.Prompts = p.Prompts
		}
		for _, a := range p.Axes {
			mergeAxis(a)
		}
		for _, a := range p.AxesAdd {
			mergeAxis(a)
		}
	}

	for i := range resolved.Axes {
		applyAxisDefaults(&resolved.Axes[i])
	}
	return resolved, nil
}

func applyAxisDefaults(a *AxisConfig) {
	if a.Level == "" {
		a.Level = LevelSegment
	}
	if a.TopK == 0 {
		a.TopK = DefaultTopK
	}
	if a.MaxPicks == 0 {
		a.MaxPicks = DefaultMaxPicks
	}
	if a.MinConfidence == 0 {
		a.MinConfidence = DefaultMinConfidence
	}
}

// Lint validates every profile in pf against cat fail-closed. Any reference to
// a Tier 2 (restricted) scheme fails unless includeTier2 is true.
func Lint(pf *ProfileFile, cat *ontology.Catalog, includeTier2 bool) []error {
	var errs []error
	if pf == nil {
		return []error{fmt.Errorf("profile file must not be nil")}
	}
	if cat == nil {
		return []error{fmt.Errorf("ontology catalog must not be nil")}
	}

	seenIDs := make(map[string]struct{}, len(pf.Profiles))
	for i, p := range pf.Profiles {
		id := strings.TrimSpace(p.ID)
		if id == "" {
			errs = append(errs, fmt.Errorf("profiles[%d]: id must not be empty", i))
			continue
		}
		if _, dup := seenIDs[id]; dup {
			errs = append(errs, fmt.Errorf("profiles[%d]: duplicate profile id %q", i, id))
			continue
		}
		seenIDs[id] = struct{}{}

		seenAxes := make(map[string]struct{}, len(p.Axes)+len(p.AxesAdd))
		for _, a := range append(append([]AxisConfig(nil), p.Axes...), p.AxesAdd...) {
			axName := strings.TrimSpace(a.Axis)
			if axName == "" {
				errs = append(errs, fmt.Errorf("profile %q: axis name must not be empty", p.ID))
				continue
			}
			if _, dup := seenAxes[axName]; dup {
				errs = append(errs, fmt.Errorf("profile %q: duplicate axis %q", p.ID, axName))
			}
			seenAxes[axName] = struct{}{}
		}

		resolved, err := pf.Resolve(p.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("profile %q: %w", p.ID, err))
			continue
		}

		for _, a := range resolved.Axes {
			axName := strings.TrimSpace(a.Axis)
			if axName == "" {
				continue
			}
			switch a.Method {
			case MethodEnum, MethodRetrieveVerify:
			default:
				errs = append(errs, fmt.Errorf("profile %q axis %q: invalid method %q (expected %q or %q)",
					p.ID, a.Axis, a.Method, MethodEnum, MethodRetrieveVerify))
			}
			switch a.Level {
			case LevelSegment, LevelAsset:
			default:
				errs = append(errs, fmt.Errorf("profile %q axis %q: invalid level %q (expected %q or %q)",
					p.ID, a.Axis, a.Level, LevelSegment, LevelAsset))
			}
			if a.MaxPicks < 1 {
				errs = append(errs, fmt.Errorf("profile %q axis %q: max_picks must be >= 1, got %d",
					p.ID, a.Axis, a.MaxPicks))
			}
			if a.TopK < 0 || (a.Method == MethodRetrieveVerify && a.TopK < 1) {
				errs = append(errs, fmt.Errorf("profile %q axis %q: top_k must be >= 1, got %d",
					p.ID, a.Axis, a.TopK))
			}
			if math.IsNaN(a.MinConfidence) || math.IsInf(a.MinConfidence, 0) || a.MinConfidence < 0 || a.MinConfidence > 1 {
				errs = append(errs, fmt.Errorf("profile %q axis %q: min_confidence must be in [0, 1], got %v",
					p.ID, a.Axis, a.MinConfidence))
			}
			scheme := strings.TrimSpace(a.Scheme)
			version := strings.TrimSpace(a.SchemeVersion)
			if scheme == "" || version == "" {
				errs = append(errs, fmt.Errorf("profile %q axis %q: scheme and scheme_version must both be set",
					p.ID, a.Axis))
				continue
			}
			manifest, err := cat.Find(scheme + "@" + version)
			if err != nil {
				errs = append(errs, fmt.Errorf("profile %q axis %q: %w", p.ID, a.Axis, err))
				continue
			}
			switch manifest.Tier {
			case 1:
			case 2:
				if !includeTier2 {
					errs = append(errs, fmt.Errorf("profile %q axis %q: references tier 2 (restricted) scheme %s; enable include_restricted or pass -include-tier2",
						p.ID, a.Axis, manifest.Key()))
				}
			default:
				errs = append(errs, fmt.Errorf("profile %q axis %q: scheme %s has unsupported tier %d",
					p.ID, a.Axis, manifest.Key(), manifest.Tier))
			}
		}
	}
	return errs
}
