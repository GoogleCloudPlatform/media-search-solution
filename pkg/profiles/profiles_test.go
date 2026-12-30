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

package profiles

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
)

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "configs", "ontologies", "catalog.toml")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate configs/ontologies/catalog.toml")
		}
		dir = parent
	}
}

func TestResolveInheritanceDefaultsTrimmingAndExplicitZeroConfidence(t *testing.T) {
	raw := `
[[profiles]]
id = " base "
version = " 1.0 "
axes = [
  { axis = " topic ", scheme = " pub_topic ", scheme_version = " 1.0 ", method = " retrieve_verify " },
  { axis = "suitability", scheme = "pub_safety", scheme_version = "1.0", method = "enum", max_picks = 4, min_confidence = 0.0 },
]

[[profiles]]
id = "film"
version = "1.1"
extends = " base "
segmentation_unit = " scene "

[[profiles]]
id = "trailer_promo"
version = "1.0"
extends = "film"
segmentation_unit = "beat"
axes_add = [
  { axis = "topic", scheme = "pub_topic", scheme_version = "2.0", method = "retrieve_verify", top_k = 15, max_picks = 2, min_confidence = 0.7 },
  { axis = "key_moments", scheme = "km_trailer", scheme_version = "1.0", method = "enum", level = "segment", max_picks = 5 },
]
`
	pf, err := LoadReader(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("LoadReader failed: %v", err)
	}

	if !pf.Has("base") || !pf.Has(" base ") {
		t.Fatal("expected trimmed lookup for base")
	}

	base, err := pf.Resolve(" base ")
	if err != nil {
		t.Fatalf("Resolve(base) failed: %v", err)
	}
	if base.ID != "base" || base.Version != "1.0" || !reflect.DeepEqual(base.Chain, []string{"base"}) {
		t.Errorf("unexpected base metadata: %+v", base)
	}
	if len(base.Axes) != 2 {
		t.Fatalf("len(base.Axes) = %d, want 2", len(base.Axes))
	}
	gotTopic := base.Axes[0]
	if gotTopic.Axis != "topic" || gotTopic.Scheme != "pub_topic" || gotTopic.SchemeVersion != "1.0" ||
		gotTopic.Level != LevelSegment || gotTopic.TopK != DefaultTopK || gotTopic.MaxPicks != DefaultMaxPicks ||
		gotTopic.EffectiveMinConfidence() != DefaultMinConfidence {
		t.Errorf("unexpected defaults/trimming on base topic axis: %+v", gotTopic)
	}
	// Explicit min_confidence = 0.0 must stay 0.0 rather than falling back to 0.5.
	gotSuit := base.Axes[1]
	if gotSuit.MinConfidence == nil || *gotSuit.MinConfidence != 0.0 || gotSuit.EffectiveMinConfidence() != 0.0 {
		t.Errorf("explicit min_confidence=0.0 was not preserved: %+v", gotSuit)
	}

	trailer, err := pf.Resolve("trailer_promo")
	if err != nil {
		t.Fatalf("Resolve(trailer_promo) failed: %v", err)
	}
	if !reflect.DeepEqual(trailer.Chain, []string{"base", "film", "trailer_promo"}) {
		t.Errorf("trailer.Chain = %v", trailer.Chain)
	}
	if trailer.SegmentationUnit != "beat" {
		t.Errorf("SegmentationUnit = %q, want beat", trailer.SegmentationUnit)
	}
	if trailer.Version != "1.0" {
		t.Errorf("Version = %q, want 1.0", trailer.Version)
	}
	// topic overridden in place, suitability preserved, key_moments appended.
	if len(trailer.Axes) != 3 {
		t.Fatalf("len(trailer.Axes) = %d, want 3", len(trailer.Axes))
	}
	if trailer.Axes[0].Axis != "topic" || trailer.Axes[0].SchemeVersion != "2.0" || trailer.Axes[0].TopK != 15 ||
		trailer.Axes[0].MaxPicks != 2 || trailer.Axes[0].EffectiveMinConfidence() != 0.7 {
		t.Errorf("unexpected overridden topic axis: %+v", trailer.Axes[0])
	}
	if trailer.Axes[1].Axis != "suitability" || trailer.Axes[1].MaxPicks != 4 || trailer.Axes[1].EffectiveMinConfidence() != 0.0 {
		t.Errorf("unexpected inherited suitability axis: %+v", trailer.Axes[1])
	}
	if trailer.Axes[2].Axis != "key_moments" || trailer.Axes[2].EffectiveMinConfidence() != DefaultMinConfidence {
		t.Errorf("unexpected appended key_moments axis: %+v", trailer.Axes[2])
	}

	// Struct-literal ProfileFile with untrimmed IDs and axes also resolves cleanly.
	structPF := &ProfileFile{
		Profiles: []Profile{{
			ID:      " base ",
			Version: " 1.0 ",
			Axes: []AxisConfig{{
				Axis: " topic ", Scheme: " pub_topic ", SchemeVersion: " 1.0 ", Method: " enum ",
			}},
		}},
	}
	sr, err := structPF.Resolve("base")
	if err != nil {
		t.Fatalf("structPF.Resolve(base): %v", err)
	}
	if sr.ID != "base" || sr.Axes[0].Axis != "topic" || sr.Axes[0].Method != MethodEnum {
		t.Errorf("structPF.Resolve did not trim fields: %+v", sr)
	}
}

func TestResolveErrors(t *testing.T) {
	pf := &ProfileFile{
		Profiles: []Profile{
			{ID: "a", Extends: "b"},
			{ID: "b", Extends: "a"},
			{ID: "self", Extends: "self"},
			{ID: "orphan", Extends: "missing"},
		},
	}
	for _, tc := range []struct {
		id      string
		wantSub string
	}{
		{"a", "cycle"},
		{"self", "cycle"},
		{"orphan", "unknown parent"},
		{"nope", "unknown profile"},
		{"", "must not be empty"},
	} {
		_, err := pf.Resolve(tc.id)
		if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("Resolve(%q) = %v, want substring %q", tc.id, err, tc.wantSub)
		}
	}
}

func TestLoadReaderRejectsUnknownKeysPromptsAndDuplicates(t *testing.T) {
	if _, err := LoadReader(strings.NewReader("[[profiles]]\nid = \"a\"\nbogus = 1\n")); err == nil || !strings.Contains(err.Error(), "unknown profile keys") {
		t.Errorf("expected unknown key error, got %v", err)
	}
	if _, err := LoadReader(strings.NewReader("[[profiles]]\nid = \"base\"\nprompts = \"legacy\"\n")); err == nil || !strings.Contains(err.Error(), "unknown profile keys") {
		t.Errorf("expected removed prompts key to be rejected, got %v", err)
	}
	if _, err := LoadReader(strings.NewReader("[[profiles]]\nid = \"a\"\n[[profiles]]\nid = \"a\"\n")); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("expected duplicate error, got %v", err)
	}
	if _, err := LoadReader(strings.NewReader("[[profiles]]\nversion = \"1.0\"\n")); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Errorf("expected empty id error, got %v", err)
	}
}

func TestLintValidationTier2WarningsAndEnumCap(t *testing.T) {
	cat := &ontology.Catalog{
		Schemes: []ontology.SchemeManifest{
			{Scheme: "pub", Version: "1.0", Tier: 1, DefaultSource: "data/pub.jsonl"},
			{Scheme: "ext", Version: "1.0", Tier: 1, DefaultSource: ""},
			{Scheme: "restricted", Version: "3.1", Tier: 2, DefaultSource: ""},
		},
	}

	t.Run("empty profile file fails", func(t *testing.T) {
		_, errs := Lint(&ProfileFile{}, cat, LintOptions{})
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "at least one profile") {
			t.Fatalf("Lint(empty) = %v, want non-empty error", errs)
		}
	})

	t.Run("missing base profile fails", func(t *testing.T) {
		pf := &ProfileFile{
			Profiles: []Profile{{
				ID:      "film",
				Version: "1.0",
				Axes: []AxisConfig{{
					Axis: "topic", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum,
				}},
			}},
		}
		_, errs := Lint(pf, cat, LintOptions{})
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), `"base"`) {
			t.Fatalf("Lint(no base) = %v, want missing base error", errs)
		}
	})

	t.Run("tier 2 fails closed without IncludeTier2", func(t *testing.T) {
		pf := &ProfileFile{
			Profiles: []Profile{{
				ID:      "base",
				Version: "1.0",
				Axes: []AxisConfig{{
					Axis: "topic", Scheme: "restricted", SchemeVersion: "3.1", Method: MethodRetrieveVerify,
				}},
			}},
		}
		_, errs := Lint(pf, cat, LintOptions{IncludeTier2: false})
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "tier 2") {
			t.Fatalf("Lint(IncludeTier2=false) = %v, want 1 tier 2 error", errs)
		}
		warnings, errs := Lint(pf, cat, LintOptions{IncludeTier2: true})
		if len(errs) != 0 {
			t.Fatalf("Lint(IncludeTier2=true) errs = %v, want none", errs)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "restricted@3.1") {
			t.Errorf("Lint(IncludeTier2=true) warnings = %v, want external scheme warning", warnings)
		}
	})

	t.Run("invalid axis fields, reserved asset level, and unknown scheme", func(t *testing.T) {
		pf := &ProfileFile{
			Profiles: []Profile{
				{
					ID: "base",
					Axes: []AxisConfig{
						{Axis: "a", Scheme: "pub", SchemeVersion: "1.0", Method: "bogus"},
						{Axis: "b", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum, Level: "frame"},
						{Axis: "b_asset", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum, Level: LevelAsset},
						{Axis: "c", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum, MaxPicks: -1},
						{Axis: "d", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum, MinConfidence: Float64Ptr(1.5)},
						{Axis: "e", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum, MinConfidence: Float64Ptr(math.NaN())},
						{Axis: "f", Scheme: "pub", SchemeVersion: "1.0", Method: MethodRetrieveVerify, TopK: -2},
						{Axis: "g", Scheme: "missing", SchemeVersion: "1.0", Method: MethodEnum},
						{Axis: "h", Scheme: "pub", Method: MethodEnum},
						{Axis: "dup", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum},
					},
					AxesAdd: []AxisConfig{
						{Axis: "dup", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum},
					},
				},
			},
		}
		_, errs := Lint(pf, cat, LintOptions{})
		joined := make([]string, len(errs))
		for i, e := range errs {
			joined[i] = e.Error()
		}
		all := strings.Join(joined, "\n")
		for _, want := range []string{
			"duplicate axis",
			"invalid method",
			"invalid level",
			`level "asset" is reserved`,
			"max_picks",
			"min_confidence",
			"top_k",
			"unknown scheme",
			"scheme and scheme_version must both be set",
		} {
			if !strings.Contains(all, want) {
				t.Errorf("missing expected lint error %q in:\n%s", want, all)
			}
		}
	})

	t.Run("enum rejected on bundled scheme with more than 500 active concepts", func(t *testing.T) {
		dir := t.TempDir()
		var buf strings.Builder
		for i := range MaxEnumConcepts + 1 {
			fmt.Fprintf(&buf, "{\"concept_id\":\"c%04d\",\"pref_label\":\"Concept %d\"}\n", i, i)
		}
		if err := os.WriteFile(filepath.Join(dir, "big.jsonl"), []byte(buf.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		bigCat := &ontology.Catalog{
			Schemes: []ontology.SchemeManifest{{
				Scheme: "big", Version: "1.0", Tier: 1, Loader: ontology.LoaderJSONL, DefaultSource: "big.jsonl",
			}},
		}
		enumPF := &ProfileFile{
			Profiles: []Profile{{
				ID: "base",
				Axes: []AxisConfig{{
					Axis: "topic", Scheme: "big", SchemeVersion: "1.0", Method: MethodEnum,
				}},
			}},
		}
		_, errs := Lint(enumPF, bigCat, LintOptions{CatalogDir: dir})
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "501 active concepts") {
			t.Fatalf("Lint(enum > 500) = %v, want >500 active concepts error", errs)
		}

		// retrieve_verify on the same big scheme is allowed.
		rvPF := &ProfileFile{
			Profiles: []Profile{{
				ID: "base",
				Axes: []AxisConfig{{
					Axis: "topic", Scheme: "big", SchemeVersion: "1.0", Method: MethodRetrieveVerify,
				}},
			}},
		}
		if warnings, errs := Lint(rvPF, bigCat, LintOptions{CatalogDir: dir}); len(errs) != 0 || len(warnings) != 0 {
			t.Fatalf("Lint(retrieve_verify on big) = (warnings=%v, errs=%v), want empty", warnings, errs)
		}
	})

	t.Run("bundled-only profile emits zero warnings", func(t *testing.T) {
		pf := &ProfileFile{
			Profiles: []Profile{{
				ID: "base",
				Axes: []AxisConfig{{
					Axis: "suitability", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum, MinConfidence: Float64Ptr(0.0),
				}},
			}},
		}
		warnings, errs := Lint(pf, cat, LintOptions{})
		if len(errs) != 0 || len(warnings) != 0 {
			t.Fatalf("Lint(bundled-only) = (warnings=%v, errs=%v), want empty", warnings, errs)
		}
	})
}

func TestStarterProfilesLintClean(t *testing.T) {
	root := findRepoRoot(t)
	catDir := filepath.Join(root, "configs", "ontologies")
	cat, err := ontology.LoadCatalog(filepath.Join(catDir, "catalog.toml"))
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	pf, err := Load(filepath.Join(catDir, "profiles.toml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	warnings, errs := Lint(pf, cat, LintOptions{CatalogDir: catDir})
	if len(errs) != 0 {
		t.Fatalf("starter profiles failed lint: %v", errs)
	}
	// base references iptc_mediatopic and iptc_genre, which are external (not bundled).
	joinedWarn := strings.Join(warnings, "\n")
	for _, want := range []string{"iptc_mediatopic@2026-09-30", "iptc_genre@2024-02-13"} {
		if !strings.Contains(joinedWarn, want) {
			t.Errorf("expected external-scheme lint warning for %s, got: %v", want, warnings)
		}
	}
	for _, want := range []struct {
		id      string
		unit    string
		numAxes int
	}{
		{"base", "", 3},
		{"film", "scene", 3},
		{"trailer_promo", "beat", 4},
		{"bundled_only", "", 3},
	} {
		r, err := pf.Resolve(want.id)
		if err != nil {
			t.Fatalf("Resolve(%s): %v", want.id, err)
		}
		if r.SegmentationUnit != want.unit || len(r.Axes) != want.numAxes {
			t.Errorf("Resolve(%s) = unit=%q axes=%d, want unit=%q axes=%d",
				want.id, r.SegmentationUnit, len(r.Axes), want.unit, want.numAxes)
		}
	}

	// Verify bundled_only references only bundled schemes (0 warnings if used as base).
	bo, ok := pf.Get("bundled_only")
	if !ok {
		t.Fatal("missing bundled_only profile")
	}
	bo.ID = "base"
	boWarnings, boErrs := Lint(&ProfileFile{Profiles: []Profile{bo}}, cat, LintOptions{CatalogDir: catDir})
	if len(boErrs) != 0 || len(boWarnings) != 0 {
		t.Fatalf("bundled_only lint = (warnings=%v, errs=%v), want 0 warnings and 0 errors", boWarnings, boErrs)
	}
}
