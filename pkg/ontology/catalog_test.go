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

package ontology

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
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

func TestBundledCatalogAndStarterVocabularies(t *testing.T) {
	root := findRepoRoot(t)
	catalogPath := filepath.Join(root, "configs", "ontologies", "catalog.toml")
	cat, err := LoadCatalog(catalogPath)
	if err != nil {
		t.Fatalf("LoadCatalog failed: %v", err)
	}

	wantCounts := map[string]int{
		"brand_safety_matrix":           48,
		"km_trailer":                    5,
		"km_episodic":                   5,
		"movielabs_creative_vocabulary": 46,
	}

	bundled := 0
	for _, m := range cat.Schemes {
		if m.Tier != 1 && m.Tier != 2 {
			t.Errorf("scheme %s has invalid tier %d", m.Key(), m.Tier)
		}
		if m.DefaultSource == "" {
			continue
		}
		bundled++
		if m.Tier != 1 || !m.Redistributable {
			t.Errorf("bundled scheme %s must be tier 1 and redistributable", m.Key())
		}
		srcPath := filepath.Join(filepath.Dir(catalogPath), m.DefaultSource)
		res, digest, err := LoadFromPath(m, srcPath, LoadOptions{})
		if err != nil {
			t.Fatalf("LoadFromPath(%s) failed: %v", m.Key(), err)
		}
		if len(digest) != 64 {
			t.Errorf("scheme %s sha256 length = %d, want 64", m.Key(), len(digest))
		}
		valWarnings, errs := Validate(m, res)
		if len(errs) != 0 {
			t.Errorf("Validate(%s) failed: %v", m.Key(), errs)
		}
		if len(res.Warnings) != 0 || len(valWarnings) != 0 {
			t.Errorf("Validate(%s) unexpected warnings: load=%v validate=%v", m.Key(), res.Warnings, valWarnings)
		}
		if want, ok := wantCounts[m.Scheme]; ok && len(res.Concepts) != want {
			t.Errorf("scheme %s count = %d, want %d", m.Scheme, len(res.Concepts), want)
		}
	}
	if bundled != len(wantCounts) {
		t.Errorf("found %d bundled schemes, want %d", bundled, len(wantCounts))
	}

	// Draft specifications are omitted from the default catalog; only stable
	// iab_content@3.1 is registered, and every IAB Tier 2 entry notes upstream
	// license verification.
	if _, err := cat.Find("iab_content@3.2-draft"); err == nil {
		t.Error("Find(iab_content@3.2-draft) succeeded, want draft omitted from default catalog")
	}
	if m, err := cat.Find("iab_content"); err != nil || m.Key() != "iab_content@3.1" || m.Tier != 2 {
		t.Errorf("Find(iab_content) = (%+v, %v), want iab_content@3.1 tier 2", m, err)
	}
	if m, err := cat.Find("iab_content@3.1"); err != nil || m.Tier != 2 {
		t.Errorf("Find(iab_content@3.1) = (%+v, %v)", m, err)
	}
	const wantIABLicense = "Verify upstream (no LICENSE file in repo; README references CC-BY-3.0 for OpenRTB)"
	for _, m := range cat.Schemes {
		if m.Tier == 2 && strings.HasPrefix(m.Scheme, "iab_") && m.License != wantIABLicense {
			t.Errorf("scheme %s license = %q, want %q", m.Key(), m.License, wantIABLicense)
		}
	}
}

func TestCatalogFindAmbiguous(t *testing.T) {
	cat, err := LoadCatalogReader(strings.NewReader(`
[[schemes]]
scheme = "example_scheme"
version = "1.0"
tier = 1
loader = "jsonl"

[[schemes]]
scheme = "example_scheme"
version = "2.0"
tier = 1
loader = "jsonl"
`))
	if err != nil {
		t.Fatalf("LoadCatalogReader failed: %v", err)
	}
	if _, err := cat.Find("example_scheme"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("Find(example_scheme) = %v, want ambiguous error", err)
	}
	if m, err := cat.Find("example_scheme@2.0"); err != nil || m.Version != "2.0" {
		t.Errorf("Find(example_scheme@2.0) = (%+v, %v)", m, err)
	}
}

func TestMovieLabsCreativeVocabularyMatchesModel(t *testing.T) {
	root := findRepoRoot(t)
	catalogPath := filepath.Join(root, "configs", "ontologies", "catalog.toml")
	cat, err := LoadCatalog(catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	m, err := cat.Find("movielabs_creative_vocabulary")
	if err != nil {
		t.Fatal(err)
	}
	res, _, err := LoadFromPath(m, filepath.Join(filepath.Dir(catalogPath), m.DefaultSource), LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}

	byAxis := map[string][]string{}
	for _, c := range res.Concepts {
		if !c.Attributes.Valid {
			t.Fatalf("concept %s missing attributes", c.ConceptID)
		}
		var attrs struct {
			Axis string `json:"axis"`
		}
		if err := json.Unmarshal([]byte(c.Attributes.JSONVal), &attrs); err != nil {
			t.Fatalf("concept %s bad attributes: %v", c.ConceptID, err)
		}
		byAxis[attrs.Axis] = append(byAxis[attrs.Axis], c.PrefLabel)
	}

	check := func(axis string, want []string) {
		t.Helper()
		got := append([]string(nil), byAxis[axis]...)
		w := append([]string(nil), want...)
		sort.Strings(got)
		sort.Strings(w)
		if !reflect.DeepEqual(got, w) {
			t.Errorf("axis %s mismatch:\n got: %v\nwant: %v", axis, got, w)
		}
	}
	check("shot_size", model.ShotSizeValues())
	check("camera_angle", model.CameraAngleValues())
	check("camera_movement", model.CameraMovementValues())
	if len(byAxis) != 3 {
		t.Errorf("unexpected extra axes: %v", sortedKeys(byAxis))
	}
}
