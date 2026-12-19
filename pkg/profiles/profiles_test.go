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

func TestResolveInheritanceAndDefaults(t *testing.T) {
	raw := `
[[profiles]]
id = "base"
version = "1.0"
prompts = "base_prompts"
axes = [
  { axis = "topic", scheme = "pub_topic", scheme_version = "1.0", method = "retrieve_verify" },
  { axis = "suitability", scheme = "pub_safety", scheme_version = "1.0", method = "enum", max_picks = 4, min_confidence = 0.6 },
]

[[profiles]]
id = "film"
version = "1.1"
extends = "base"
segmentation_unit = "scene"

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

	base, err := pf.Resolve("base")
	if err != nil {
		t.Fatalf("Resolve(base) failed: %v", err)
	}
	if !reflect.DeepEqual(base.Chain, []string{"base"}) {
		t.Errorf("base.Chain = %v, want [base]", base.Chain)
	}
	if len(base.Axes) != 2 {
		t.Fatalf("len(base.Axes) = %d, want 2", len(base.Axes))
	}
	gotTopic := base.Axes[0]
	if gotTopic.Level != LevelSegment || gotTopic.TopK != DefaultTopK || gotTopic.MaxPicks != DefaultMaxPicks || gotTopic.MinConfidence != DefaultMinConfidence {
		t.Errorf("unexpected defaults on base topic axis: %+v", gotTopic)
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
	if trailer.Prompts != "base_prompts" {
		t.Errorf("Prompts = %q, want inherited base_prompts", trailer.Prompts)
	}
	if trailer.Version != "1.0" {
		t.Errorf("Version = %q, want 1.0", trailer.Version)
	}
	// topic overridden in place, suitability preserved, key_moments appended.
	if len(trailer.Axes) != 3 {
		t.Fatalf("len(trailer.Axes) = %d, want 3", len(trailer.Axes))
	}
	if trailer.Axes[0].Axis != "topic" || trailer.Axes[0].SchemeVersion != "2.0" || trailer.Axes[0].TopK != 15 || trailer.Axes[0].MaxPicks != 2 || trailer.Axes[0].MinConfidence != 0.7 {
		t.Errorf("unexpected overridden topic axis: %+v", trailer.Axes[0])
	}
	if trailer.Axes[1].Axis != "suitability" || trailer.Axes[1].MaxPicks != 4 {
		t.Errorf("unexpected inherited suitability axis: %+v", trailer.Axes[1])
	}
	if trailer.Axes[2].Axis != "key_moments" || trailer.Axes[2].MinConfidence != DefaultMinConfidence {
		t.Errorf("unexpected appended key_moments axis: %+v", trailer.Axes[2])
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

func TestLoadReaderRejectsUnknownKeysAndDuplicates(t *testing.T) {
	if _, err := LoadReader(strings.NewReader("[[profiles]]\nid = \"a\"\nbogus = 1\n")); err == nil || !strings.Contains(err.Error(), "unknown profile keys") {
		t.Errorf("expected unknown key error, got %v", err)
	}
	if _, err := LoadReader(strings.NewReader("[[profiles]]\nid = \"a\"\n[[profiles]]\nid = \"a\"\n")); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("expected duplicate error, got %v", err)
	}
	if _, err := LoadReader(strings.NewReader("[[profiles]]\nversion = \"1.0\"\n")); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Errorf("expected empty id error, got %v", err)
	}
}

func TestLintValidationAndTier2Guard(t *testing.T) {
	cat := &ontology.Catalog{
		Schemes: []ontology.SchemeManifest{
			{Scheme: "pub", Version: "1.0", Tier: 1},
			{Scheme: "restricted", Version: "3.1", Tier: 2},
		},
	}

	t.Run("tier 2 fails closed without includeTier2", func(t *testing.T) {
		pf := &ProfileFile{
			Profiles: []Profile{{
				ID:      "p",
				Version: "1.0",
				Axes: []AxisConfig{{
					Axis: "topic", Scheme: "restricted", SchemeVersion: "3.1", Method: MethodRetrieveVerify,
				}},
			}},
		}
		errs := Lint(pf, cat, false)
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "tier 2") {
			t.Fatalf("Lint(includeTier2=false) = %v, want 1 tier 2 error", errs)
		}
		if errs := Lint(pf, cat, true); len(errs) != 0 {
			t.Fatalf("Lint(includeTier2=true) = %v, want none", errs)
		}
	})

	t.Run("invalid axis fields and unknown scheme", func(t *testing.T) {
		pf := &ProfileFile{
			Profiles: []Profile{
				{
					ID: "bad",
					Axes: []AxisConfig{
						{Axis: "a", Scheme: "pub", SchemeVersion: "1.0", Method: "bogus"},
						{Axis: "b", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum, Level: "frame"},
						{Axis: "c", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum, MaxPicks: -1},
						{Axis: "d", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum, MinConfidence: 1.5},
						{Axis: "e", Scheme: "pub", SchemeVersion: "1.0", Method: MethodEnum, MinConfidence: math.NaN()},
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
		errs := Lint(pf, cat, false)
		joined := make([]string, len(errs))
		for i, e := range errs {
			joined[i] = e.Error()
		}
		all := strings.Join(joined, "\n")
		for _, want := range []string{
			"duplicate axis",
			"invalid method",
			"invalid level",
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

	t.Run("asset level is accepted", func(t *testing.T) {
		pf := &ProfileFile{
			Profiles: []Profile{{
				ID: "ok",
				Axes: []AxisConfig{{
					Axis: "sport", Scheme: "pub", SchemeVersion: "1.0", Level: LevelAsset, Method: MethodEnum,
				}},
			}},
		}
		if errs := Lint(pf, cat, false); len(errs) != 0 {
			t.Fatalf("unexpected lint errors: %v", errs)
		}
	})
}

func TestStarterProfilesLintClean(t *testing.T) {
	root := findRepoRoot(t)
	cat, err := ontology.LoadCatalog(filepath.Join(root, "configs", "ontologies", "catalog.toml"))
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	pf, err := Load(filepath.Join(root, "configs", "ontologies", "profiles.toml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if errs := Lint(pf, cat, false); len(errs) != 0 {
		t.Fatalf("starter profiles failed lint: %v", errs)
	}
	for _, want := range []struct {
		id      string
		unit    string
		numAxes int
	}{
		{"base", "", 3},
		{"film", "scene", 3},
		{"trailer_promo", "beat", 4},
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
}
