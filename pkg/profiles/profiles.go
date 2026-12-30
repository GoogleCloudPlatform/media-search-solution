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
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
)

// Supported axis grounding levels, candidate-sourcing methods, and limits.
const (
	LevelSegment = "segment"
	LevelAsset   = "asset" // Reserved for future asset-level grounding; rejected by Lint.

	MethodEnum           = "enum"
	MethodRetrieveVerify = "retrieve_verify"

	DefaultTopK          = 25
	DefaultMaxPicks      = 3
	DefaultMinConfidence = 0.5

	// MaxEnumConcepts is the maximum number of active concepts permitted on a
	// method = "enum" axis; larger schemes must use method = "retrieve_verify".
	MaxEnumConcepts = 500
)

// Float64Ptr returns a pointer to v for constructing AxisConfig.MinConfidence
// values in Go code and tests.
func Float64Ptr(v float64) *float64 {
	return &v
}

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
}

// AxisConfig binds one semantic grounding axis (for example "topic" or
// "suitability") to a pinned controlled-vocabulary scheme version.
//
// Zero values for Level, TopK, and MaxPicks, and a nil MinConfidence select
// their defaults ("segment", 25, 3, and 0.5) during Resolve. An explicit
// MinConfidence pointer to 0.0 is preserved as 0.0.
type AxisConfig struct {
	Axis          string   `toml:"axis" json:"axis"`
	Scheme        string   `toml:"scheme" json:"scheme"`
	SchemeVersion string   `toml:"scheme_version" json:"scheme_version"`
	Root          string   `toml:"root" json:"root,omitempty"`
	Level         string   `toml:"level" json:"level,omitempty"`
	Method        string   `toml:"method" json:"method"`
	TopK          int      `toml:"top_k" json:"top_k,omitempty"`
	MaxPicks      int      `toml:"max_picks" json:"max_picks,omitempty"`
	MinConfidence *float64 `toml:"min_confidence" json:"min_confidence,omitempty"`
}

// EffectiveMinConfidence returns *a.MinConfidence when set, or
// DefaultMinConfidence when MinConfidence is nil.
func (a AxisConfig) EffectiveMinConfidence() float64 {
	if a.MinConfidence == nil {
		return DefaultMinConfidence
	}
	return *a.MinConfidence
}

// ResolvedProfile is a flattened profile after walking its inheritance chain
// root-first and applying axis defaults.
type ResolvedProfile struct {
	ID               string       `json:"id"`
	Version          string       `json:"version"`
	Chain            []string     `json:"chain"`
	SegmentationUnit string       `json:"segmentation_unit,omitempty"`
	Axes             []AxisConfig `json:"axes"`
}

// LintOptions controls optional checks performed by Lint and LintAndResolve.
type LintOptions struct {
	// IncludeTier2 permits profiles referencing Tier 2 (restricted) schemes.
	IncludeTier2 bool
	// CatalogDir is the directory containing catalog.toml. When non-empty,
	// bundled default_source files are loaded to enforce MaxEnumConcepts on
	// method = "enum" axes.
	CatalogDir string
}

func normalizeAxis(a AxisConfig) AxisConfig {
	a.Axis = strings.TrimSpace(a.Axis)
	a.Scheme = strings.TrimSpace(a.Scheme)
	a.SchemeVersion = strings.TrimSpace(a.SchemeVersion)
	a.Root = strings.TrimSpace(a.Root)
	a.Level = strings.TrimSpace(a.Level)
	a.Method = strings.TrimSpace(a.Method)
	if a.MinConfidence != nil {
		v := *a.MinConfidence
		a.MinConfidence = &v
	}
	return a
}

func normalizeProfile(p Profile) Profile {
	p.ID = strings.TrimSpace(p.ID)
	p.Version = strings.TrimSpace(p.Version)
	p.Extends = strings.TrimSpace(p.Extends)
	p.SegmentationUnit = strings.TrimSpace(p.SegmentationUnit)
	if len(p.Axes) > 0 {
		axes := make([]AxisConfig, len(p.Axes))
		for i, a := range p.Axes {
			axes[i] = normalizeAxis(a)
		}
		p.Axes = axes
	}
	if len(p.AxesAdd) > 0 {
		axesAdd := make([]AxisConfig, len(p.AxesAdd))
		for i, a := range p.AxesAdd {
			axesAdd[i] = normalizeAxis(a)
		}
		p.AxesAdd = axesAdd
	}
	return p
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
	for i := range pf.Profiles {
		pf.Profiles[i] = normalizeProfile(pf.Profiles[i])
		id := pf.Profiles[i].ID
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

// Get returns the normalized profile with the given ID.
func (pf *ProfileFile) Get(id string) (Profile, bool) {
	if pf == nil {
		return Profile{}, false
	}
	want := strings.TrimSpace(id)
	if want == "" {
		return Profile{}, false
	}
	for _, p := range pf.Profiles {
		if strings.TrimSpace(p.ID) == want {
			return normalizeProfile(p), true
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
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("profile id must not be empty")
	}
	byID := make(map[string]Profile, len(pf.Profiles))
	for _, raw := range pf.Profiles {
		p := normalizeProfile(raw)
		if p.ID != "" {
			if _, exists := byID[p.ID]; !exists {
				byID[p.ID] = p
			}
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
		cur = p.Extends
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
		a = normalizeAxis(a)
		if idx, exists := idxByAxis[a.Axis]; exists {
			resolved.Axes[idx] = a
			return
		}
		idxByAxis[a.Axis] = len(resolved.Axes)
		resolved.Axes = append(resolved.Axes, a)
	}

	for i, p := range chain {
		resolved.Chain[i] = p.ID
		if p.SegmentationUnit != "" {
			resolved.SegmentationUnit = p.SegmentationUnit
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
	if a.MinConfidence == nil {
		a.MinConfidence = Float64Ptr(DefaultMinConfidence)
	}
}

// Lint validates every profile in pf against cat fail-closed, returning
// non-fatal warnings separately from fatal validation errors.
func Lint(pf *ProfileFile, cat *ontology.Catalog, opts LintOptions) ([]string, []error) {
	_, warnings, errs := LintAndResolve(pf, cat, opts)
	return warnings, errs
}

// LintAndResolve validates every profile in pf against cat fail-closed and
// returns the resolved profiles (in file order) so CLI callers resolve only
// once. Any reference to a Tier 2 (restricted) scheme fails unless
// opts.IncludeTier2 is true.
func LintAndResolve(pf *ProfileFile, cat *ontology.Catalog, opts LintOptions) ([]*ResolvedProfile, []string, []error) {
	var (
		resolvedList []*ResolvedProfile
		warnings     []string
		errs         []error
	)
	if pf == nil {
		return nil, nil, []error{fmt.Errorf("profile file must not be nil")}
	}
	if cat == nil {
		return nil, nil, []error{fmt.Errorf("ontology catalog must not be nil")}
	}
	if len(pf.Profiles) == 0 {
		return nil, nil, []error{fmt.Errorf("profiles file must define at least one profile")}
	}
	if !pf.Has("base") {
		errs = append(errs, fmt.Errorf("profiles file must define a \"base\" profile (routing falls back to it)"))
	}

	type countEntry struct {
		count int
		err   error
	}
	bundledCounts := make(map[string]countEntry)
	warnedExternal := make(map[string]bool)
	seenIDs := make(map[string]struct{}, len(pf.Profiles))

	for i, raw := range pf.Profiles {
		p := normalizeProfile(raw)
		if p.ID == "" {
			errs = append(errs, fmt.Errorf("profiles[%d]: id must not be empty", i))
			continue
		}
		if _, dup := seenIDs[p.ID]; dup {
			errs = append(errs, fmt.Errorf("profiles[%d]: duplicate profile id %q", i, p.ID))
			continue
		}
		seenIDs[p.ID] = struct{}{}

		seenAxes := make(map[string]struct{}, len(p.Axes)+len(p.AxesAdd))
		for _, a := range append(append([]AxisConfig(nil), p.Axes...), p.AxesAdd...) {
			if a.Axis == "" {
				errs = append(errs, fmt.Errorf("profile %q: axis name must not be empty", p.ID))
				continue
			}
			if _, dup := seenAxes[a.Axis]; dup {
				errs = append(errs, fmt.Errorf("profile %q: duplicate axis %q", p.ID, a.Axis))
			}
			seenAxes[a.Axis] = struct{}{}
		}

		resolved, err := pf.Resolve(p.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("profile %q: %w", p.ID, err))
			continue
		}
		resolvedList = append(resolvedList, resolved)

		for _, a := range resolved.Axes {
			if a.Axis == "" {
				continue
			}
			switch a.Method {
			case MethodEnum, MethodRetrieveVerify:
			default:
				errs = append(errs, fmt.Errorf("profile %q axis %q: invalid method %q (expected %q or %q)",
					p.ID, a.Axis, a.Method, MethodEnum, MethodRetrieveVerify))
			}
			switch a.Level {
			case LevelSegment:
			case LevelAsset:
				errs = append(errs, fmt.Errorf("profile %q axis %q: level %q is reserved and not yet supported (use %q)",
					p.ID, a.Axis, a.Level, LevelSegment))
			default:
				errs = append(errs, fmt.Errorf("profile %q axis %q: invalid level %q (expected %q)",
					p.ID, a.Axis, a.Level, LevelSegment))
			}
			if a.MaxPicks < 1 {
				errs = append(errs, fmt.Errorf("profile %q axis %q: max_picks must be >= 1, got %d",
					p.ID, a.Axis, a.MaxPicks))
			}
			if a.TopK < 0 || (a.Method == MethodRetrieveVerify && a.TopK < 1) {
				errs = append(errs, fmt.Errorf("profile %q axis %q: top_k must be >= 1, got %d",
					p.ID, a.Axis, a.TopK))
			}
			mc := a.EffectiveMinConfidence()
			if math.IsNaN(mc) || math.IsInf(mc, 0) || mc < 0 || mc > 1 {
				errs = append(errs, fmt.Errorf("profile %q axis %q: min_confidence must be in [0, 1], got %v",
					p.ID, a.Axis, mc))
			}
			if a.Scheme == "" || a.SchemeVersion == "" {
				errs = append(errs, fmt.Errorf("profile %q axis %q: scheme and scheme_version must both be set",
					p.ID, a.Axis))
				continue
			}
			manifest, err := cat.Find(a.Scheme + "@" + a.SchemeVersion)
			if err != nil {
				errs = append(errs, fmt.Errorf("profile %q axis %q: %w", p.ID, a.Axis, err))
				continue
			}
			switch manifest.Tier {
			case 1:
			case 2:
				if !opts.IncludeTier2 {
					errs = append(errs, fmt.Errorf("profile %q axis %q: references tier 2 (restricted) scheme %s; enable include_restricted or pass -include-tier2",
						p.ID, a.Axis, manifest.Key()))
				}
			default:
				errs = append(errs, fmt.Errorf("profile %q axis %q: scheme %s has unsupported tier %d",
					p.ID, a.Axis, manifest.Key(), manifest.Tier))
			}

			defSrc := strings.TrimSpace(manifest.DefaultSource)
			if defSrc == "" {
				if !warnedExternal[manifest.Key()] {
					warnedExternal[manifest.Key()] = true
					warnings = append(warnings, fmt.Sprintf(
						"scheme %s has no bundled default_source (fetch with scripts/fetch_taxonomies.sh and load with msctl ontology load before enabling grounding)",
						manifest.Key(),
					))
				}
				continue
			}

			if a.Method == MethodEnum && strings.TrimSpace(opts.CatalogDir) != "" {
				entry, cached := bundledCounts[manifest.Key()]
				if !cached {
					srcPath := defSrc
					if !filepath.IsAbs(srcPath) {
						srcPath = filepath.Join(opts.CatalogDir, srcPath)
					}
					res, _, lerr := ontology.LoadFromPath(manifest, srcPath, ontology.LoadOptions{})
					if lerr != nil {
						entry = countEntry{err: lerr}
					} else {
						active := 0
						for _, c := range res.Concepts {
							if c.Status == ontology.StatusActive {
								active++
							}
						}
						entry = countEntry{count: active}
					}
					bundledCounts[manifest.Key()] = entry
				}
				if entry.err != nil {
					errs = append(errs, fmt.Errorf("profile %q axis %q: loading bundled scheme %s for enum size check: %w",
						p.ID, a.Axis, manifest.Key(), entry.err))
				} else if entry.count > MaxEnumConcepts {
					errs = append(errs, fmt.Errorf("profile %q axis %q: method %q is not allowed on scheme %s with %d active concepts (max %d; use %q)",
						p.ID, a.Axis, MethodEnum, manifest.Key(), entry.count, MaxEnumConcepts, MethodRetrieveVerify))
				}
			}
		}
	}
	return resolvedList, warnings, errs
}
