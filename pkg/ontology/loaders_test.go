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
	"time"

	"cloud.google.com/go/bigquery"
)

var fixedNow = time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)

func TestSKOSJSONLDLoader(t *testing.T) {
	input := `{
		"uri": "http://example.org/newscodes/topic/",
		"prefSchemeAlias": "top",
		"dateReleased": "2026-09-30T12:00:00+00:00",
		"hasTopConcept": [
			"http://example.org/newscodes/topic/100",
			"http://example.org/newscodes/topic/999"
		],
		"conceptSet": [
			{
				"uri": "http://example.org/newscodes/topic/100",
				"qcode": "top:100",
				"prefLabel": {"en-GB": "Arts", "en-US": "Arts"},
				"definition": {"en-US": "Creative works."}
			},
			{
				"uri": "http://example.org/newscodes/topic/200",
				"qcode": "top:200",
				"prefLabel": {"en-GB": "theatre", "en-US": "theater"},
				"definition": {"en-GB": "Stage performance. "},
				"broader": ["http://example.org/newscodes/topic/100"],
				"narrower": ["top:300"],
				"exactMatch": [
					"http://www.wikidata.org/entity/Q11635",
					"https://www.wikidata.org/wiki/Q42",
					"http://example.org/legacy/99"
				],
				"hasFacet": ["http://example.org/facets/stage"]
			},
			{
				"uri": "http://example.org/newscodes/topic/300",
				"qcode": "top:300",
				"prefLabel": {"en-GB": "pantomime"},
				"broader": ["https://example.org/newscodes/topic/200"]
			},
			{
				"uri": "http://example.org/newscodes/topic/999",
				"qcode": "top:999",
				"prefLabel": {"en-GB": "obsolete"},
				"retired": "2021-09-30T12:00:00+00:00",
				"exactMatch": ["http://www.wikidata.org/entity/Q999999"]
			}
		]
	}`

	manifest := SchemeManifest{
		Scheme: "sample_topic",
		Tier:   1,
		Loader: LoaderSKOSJSONLD,
		Options: map[string]string{
			"extract_wikidata_mappings": "true",
		},
	}

	res, err := Load(manifest, strings.NewReader(input), LoadOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if _, errs := Validate(manifest, res); len(errs) != 0 {
		t.Fatalf("Validate failed: %v", errs)
	}
	if len(res.Concepts) != 3 || res.Skipped != 1 {
		t.Fatalf("got %d concepts, skipped=%d; want 3, 1", len(res.Concepts), res.Skipped)
	}
	byID := map[string]Concept{}
	for _, c := range res.Concepts {
		byID[c.ConceptID] = c
	}
	c200 := byID["top:200"]
	if c200.SchemeVersion != "2026-09-30" {
		t.Errorf("version = %q, want 2026-09-30", c200.SchemeVersion)
	}
	if c200.PrefLabel != "theater" {
		t.Errorf("pref_label = %q, want theater", c200.PrefLabel)
	}
	if !reflect.DeepEqual(c200.AltLabels, []string{"theatre"}) {
		t.Errorf("alt_labels = %v, want [theatre]", c200.AltLabels)
	}
	if c200.Definition != "Stage performance." {
		t.Errorf("definition = %q, want trimmed fallback", c200.Definition)
	}
	if !reflect.DeepEqual(c200.Broader, []string{"top:100"}) {
		t.Errorf("broader = %v, want [top:100]", c200.Broader)
	}
	if !reflect.DeepEqual(c200.Path, []string{"Arts", "theater"}) || c200.Depth != 2 {
		t.Errorf("path=%v depth=%d, want [Arts theater] 2", c200.Path, c200.Depth)
	}
	if !reflect.DeepEqual(c200.Flags, []string{"has_facet"}) {
		t.Errorf("flags = %v, want [has_facet]", c200.Flags)
	}
	c300 := byID["top:300"]
	if c300.PrefLabel != "pantomime" || c300.Depth != 3 {
		t.Errorf("c300 = %+v", c300)
	}
	if len(res.Mappings) != 2 {
		t.Fatalf("got %d mappings, want 2: %+v", len(res.Mappings), res.Mappings)
	}
	if res.Mappings[0].ToID != "Q11635" || res.Mappings[1].ToID != "Q42" || res.Mappings[1].ToScheme != "wikidata" {
		t.Errorf("unexpected mappings: %+v", res.Mappings)
	}

	// Include retired.
	resAll, err := Load(manifest, strings.NewReader(input), LoadOptions{IncludeRetired: true, Now: fixedNow})
	if err != nil {
		t.Fatalf("Load(includeRetired) failed: %v", err)
	}
	if len(resAll.Concepts) != 4 || resAll.Skipped != 0 {
		t.Fatalf("includeRetired: got %d concepts, skipped=%d; want 4, 0", len(resAll.Concepts), resAll.Skipped)
	}
	if resAll.Concepts[3].Status != StatusDeprecated {
		t.Errorf("retired status = %q, want deprecated", resAll.Concepts[3].Status)
	}
	if _, errs := Validate(manifest, resAll); len(errs) != 0 {
		t.Fatalf("Validate(includeRetired) failed: %v", errs)
	}

	// File dateReleased differing from catalog version warns and stamps rows with the file's date.
	olderManifest := manifest
	olderManifest.Version = "2025-01-01"
	resNewer, err := Load(olderManifest, strings.NewReader(input), LoadOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("Load(newer snapshot) failed: %v", err)
	}
	if resNewer.DetectedVersion != "2026-09-30" {
		t.Errorf("DetectedVersion = %q, want 2026-09-30", resNewer.DetectedVersion)
	}
	if len(resNewer.Warnings) != 1 || !strings.Contains(resNewer.Warnings[0], "2026-09-30") || !strings.Contains(resNewer.Warnings[0], "2025-01-01") {
		t.Errorf("expected dateReleased mismatch warning, got %v", resNewer.Warnings)
	}
	for _, c := range resNewer.Concepts {
		if c.SchemeVersion != "2026-09-30" {
			t.Errorf("concept %q scheme_version = %q, want 2026-09-30", c.ConceptID, c.SchemeVersion)
		}
	}
	for _, mp := range resNewer.Mappings {
		if mp.FromVersion != "2026-09-30" {
			t.Errorf("mapping %q from_version = %q, want 2026-09-30", mp.FromID, mp.FromVersion)
		}
	}
	if _, errs := Validate(olderManifest, resNewer); len(errs) != 0 {
		t.Fatalf("Validate(newer snapshot) failed: %v", errs)
	}
}

func TestEBUXMLLoader(t *testing.T) {
	input := `<?xml version="1.0" encoding="UTF-8"?>
<ns:ClassificationScheme xmlns:ns="urn:example:cs" uri="urn:example:cs:Role" versionDate="2019-06-24">
  <ns:Alias>SampleRole</ns:Alias>
  <ns:Term termID="3.2.1.7">
    <ns:Name xml:lang="de">Laufen</ns:Name>
    <ns:Name xml:lang="en">  Running
      Events </ns:Name>
    <ns:Definition xml:lang="en">   </ns:Definition>
    <ns:Definition>Foot
      races.</ns:Definition>
    <ns:Keyword>track</ns:Keyword>
    <ns:Keyword>track</ns:Keyword>
    <ns:ChangeComment>Initial</ns:ChangeComment>
    <ns:changeComment>Updated</ns:changeComment>
    <ns:Term termID="3.2.1.8">
      <ns:Name xml:lang="en">Marathon</ns:Name>
    </ns:Term>
  </ns:Term>
  <ns:Term termID="20.21">
    <ns:Name xml:lang="en">Old Role</ns:Name>
    <ns:ValidityFlag>0</ns:ValidityFlag>
  </ns:Term>
  <ns:Term termID="20.21">
    <ns:Name xml:lang="en">Active Role</ns:Name>
    <ns:ValidityFlag>1</ns:ValidityFlag>
  </ns:Term>
  <ns:Term termID="38.2">
    <ns:Name xml:lang="en">Conflicting Term</ns:Name>
    <ns:ValidityFlag>1</ns:ValidityFlag>
    <ns:DeprecatedVersionDate></ns:DeprecatedVersionDate>
    <ns:DeprecatedVersionDate>2011-10-04</ns:DeprecatedVersionDate>
  </ns:Term>
</ns:ClassificationScheme>`

	manifest := SchemeManifest{
		Scheme: "sample_ebu",
		Tier:   1,
		Loader: LoaderEBUXML,
	}
	res, err := Load(manifest, strings.NewReader(input), LoadOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if _, errs := Validate(manifest, res); len(errs) != 0 {
		t.Fatalf("Validate failed: %v", errs)
	}
	if len(res.Concepts) != 4 || res.Skipped != 1 {
		t.Fatalf("got %d concepts, skipped=%d; want 4, 1", len(res.Concepts), res.Skipped)
	}
	byID := map[string]Concept{}
	for _, c := range res.Concepts {
		byID[c.ConceptID] = c
	}
	// Hierarchy comes from XML nesting, not dot-splitting termID.
	marathon := byID["3.2.1.8"]
	if !reflect.DeepEqual(marathon.Broader, []string{"3.2.1.7"}) {
		t.Errorf("marathon broader = %v, want [3.2.1.7]", marathon.Broader)
	}
	if !reflect.DeepEqual(marathon.Path, []string{"Running Events", "Marathon"}) || marathon.Depth != 2 {
		t.Errorf("marathon path=%v depth=%d", marathon.Path, marathon.Depth)
	}
	if marathon.Status != StatusActive {
		t.Errorf("missing ValidityFlag should be active, got %q", marathon.Status)
	}
	parent := byID["3.2.1.7"]
	if parent.Definition != "Foot races." || !reflect.DeepEqual(parent.AltLabels, []string{"track"}) {
		t.Errorf("parent def=%q alts=%v", parent.Definition, parent.AltLabels)
	}
	dup := byID["20.21"]
	if dup.PrefLabel != "Active Role" || dup.Status != StatusActive {
		t.Errorf("duplicate termID kept %+v, want Active Role", dup)
	}
	if len(res.Warnings) != 1 {
		t.Errorf("expected 1 duplicate warning, got %v", res.Warnings)
	}
	conflict := byID["38.2"]
	if conflict.Status != StatusDeprecated {
		t.Errorf("term with non-empty DeprecatedVersionDate should be deprecated, got %q", conflict.Status)
	}
	if !reflect.DeepEqual(conflict.Flags, []string{"conflicting_deprecation"}) {
		t.Errorf("conflict flags = %v", conflict.Flags)
	}
}

func TestMovieLabsCSVLoaderAndDirDedup(t *testing.T) {
	dir := t.TempDir()
	bom := "\xEF\xBB\xBF"
	csvA := bom + `,Preferred Label,In Scheme,Status,Alt. Label,Definition,Example,Editorial Note
Missing action,Label..., --- ,Status...,Alt Label...,Definition...,Example...,Editorial Note...
,Shared Term,"Camera, Asset",published,"Sound Editorial, Unit","A definition with` + "\u00a0" + `nbsp and` + "\u202f" + `nnbsp.",Ex 1,Note 1
,Draft Scale,Computer Graphics,review,Ratio; Size,Scale factor.,,
`
	csvB := bom + `,Preferred Label,In Scheme,Status,Alt. Label,Definition,Example,Editorial Note
Missing action,Label..., --- ,Status...,Alt Label...,Definition...,Example...,Editorial Note...
,Shared Term,"Asset, Utility",published,,"A definition with nbsp and nnbsp.",,
`
	if err := os.WriteFile(filepath.Join(dir, "a.csv"), []byte(csvA), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.csv"), []byte(csvB), 0o600); err != nil {
		t.Fatal(err)
	}

	manifest := SchemeManifest{
		Scheme:  "movielabs_omc_vocab",
		Version: "2026-12-19",
		Tier:    1,
		Loader:  LoaderMovieLabsOMCCSV,
	}
	res, err := LoadFromDir(manifest, dir, LoadOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("LoadFromDir failed: %v", err)
	}
	if _, errs := Validate(manifest, res); len(errs) != 0 {
		t.Fatalf("Validate failed: %v", errs)
	}
	if len(res.Concepts) != 2 {
		t.Fatalf("got %d concepts, want 2: %+v", len(res.Concepts), res.Concepts)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("unexpected warnings for identical definitions: %v", res.Warnings)
	}
	// 2 placeholder rows + 1 duplicate row.
	if res.Skipped != 3 {
		t.Errorf("skipped = %d, want 3", res.Skipped)
	}
	shared := res.Concepts[0]
	if shared.ConceptID != "shared-term" || shared.Status != StatusActive {
		t.Errorf("shared = %+v", shared)
	}
	if !reflect.DeepEqual(shared.AltLabels, []string{"Sound Editorial, Unit"}) {
		t.Errorf("comma in Alt. Label was split: %v", shared.AltLabels)
	}
	if shared.Definition != "A definition with nbsp and nnbsp." {
		t.Errorf("normalized definition = %q", shared.Definition)
	}
	var attrs map[string]any
	if err := json.Unmarshal([]byte(shared.Attributes.JSONVal), &attrs); err != nil {
		t.Fatalf("unmarshal attrs: %v", err)
	}
	gotSchemes := extractStringSlice(attrs["in_scheme"])
	sort.Strings(gotSchemes)
	if !reflect.DeepEqual(gotSchemes, []string{"Asset", "Camera", "Utility"}) {
		t.Errorf("merged in_scheme = %v", gotSchemes)
	}
	draft := res.Concepts[1]
	if draft.Status != StatusReview || !reflect.DeepEqual(draft.AltLabels, []string{"Ratio", "Size"}) {
		t.Errorf("draft = %+v", draft)
	}
}

func TestIABTSVLoaderSynthetic(t *testing.T) {
	// Synthetic hierarchical fixture with skip_rows=1, Extension header, blank
	// mid-file line, alphanumeric IDs, Name != Tier N, SCD flag, and sensitive root.
	contentTSV := "Meta\t\t\t\t\t\t\tExtension\r\n" +
		"Unique ID\tParent\tName\tTier 1\tTier 2\tTier 3\tTier 4\t\r\n" +
		"100\t\tAlpha Renamed\tAlpha Old\t\t\t\t\r\n" +
		"\r\n" +
		"101\t100\tBeta\tAlpha Old\tBeta Typo\t\t\tSCD\r\n" +
		"sens01\t\tGamma Root\tGamma Root\t\t\t\t\r\n" +
		"a1b2c3\tsens01\tGamma Child\tGamma Root\t\t\t\tSee ISO-000\r\n" +
		"\r\n"

	manifest := SchemeManifest{
		Scheme:    "synth_content",
		Version:   "1.0",
		Tier:      2,
		Loader:    LoaderIABTSV,
		SkipRows:  1,
		IDPattern: "^[A-Za-z0-9]+$",
		Options: map[string]string{
			"sensitive_root": "sens01",
		},
	}
	res, err := Load(manifest, strings.NewReader(contentTSV), LoadOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if _, errs := Validate(manifest, res); len(errs) != 0 {
		t.Fatalf("Validate failed: %v", errs)
	}
	if len(res.Concepts) != 4 {
		t.Fatalf("got %d concepts, want 4", len(res.Concepts))
	}
	byID := map[string]Concept{}
	for _, c := range res.Concepts {
		byID[c.ConceptID] = c
	}
	beta := byID["101"]
	if !reflect.DeepEqual(beta.Path, []string{"Alpha Renamed", "Beta"}) || beta.Depth != 2 {
		t.Errorf("beta path=%v depth=%d (must walk Parent, not Tier cols)", beta.Path, beta.Depth)
	}
	if !reflect.DeepEqual(beta.AltLabels, []string{"Beta Typo"}) {
		t.Errorf("beta alt_labels = %v, want [Beta Typo]", beta.AltLabels)
	}
	if !reflect.DeepEqual(beta.Flags, []string{"SCD"}) {
		t.Errorf("beta flags = %v, want [SCD]", beta.Flags)
	}
	child := byID["a1b2c3"]
	if child.Depth != 2 || !reflect.DeepEqual(child.Path, []string{"Gamma Root", "Gamma Child"}) {
		t.Errorf("blank Tier 2 child depth=%d path=%v", child.Depth, child.Path)
	}
	if !reflect.DeepEqual(child.Flags, []string{"is_sensitive_topic"}) {
		t.Errorf("child flags = %v, want [is_sensitive_topic]", child.Flags)
	}
	if !child.Attributes.Valid || !strings.Contains(child.Attributes.JSONVal, "See ISO-000") {
		t.Errorf("child attributes = %+v", child.Attributes)
	}

	// Leading empty column + Parent ID + no Name (uses deepest Tier N, not Condensed Name).
	audienceTSV := "\tUnique ID\tParent ID\tCondensed Name (1st, 2nd, Last Tier)\tTier 1\tTier 2\t*Extension Notes\n" +
		"\t1\t\tGroupA\tGroupA\t\t\n" +
		"\t2\t1\tGroupA | SubB |\tGroupA\tSubB\tNote X\n"
	audManifest := SchemeManifest{Scheme: "synth_aud", Version: "1.0", Tier: 2, Loader: LoaderIABTSV}
	audRes, err := Load(audManifest, strings.NewReader(audienceTSV), LoadOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("audience Load failed: %v", err)
	}
	if _, errs := Validate(audManifest, audRes); len(errs) != 0 {
		t.Fatalf("audience Validate failed: %v", errs)
	}
	if audRes.Concepts[1].PrefLabel != "SubB" {
		t.Errorf("audience pref_label = %q, want SubB (not Condensed Name)", audRes.Concepts[1].PrefLabel)
	}
	if !audRes.Concepts[1].Attributes.Valid || !strings.Contains(audRes.Concepts[1].Attributes.JSONVal, "Note X") {
		t.Errorf("audience attrs = %+v", audRes.Concepts[1].Attributes)
	}

	// Self-referencing parent is rejected by default in Validate, or dropped when drop_self_parent=true.
	selfTSV := "Unique ID\tParent ID\tName\tTier 1\n10\t10\tLoop\tLoop\n"
	selfManifest := SchemeManifest{Scheme: "synth_self", Version: "1.0", Tier: 2, Loader: LoaderIABTSV}
	selfRes, err := Load(selfManifest, strings.NewReader(selfTSV), LoadOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("self Load failed: %v", err)
	}
	if _, errs := Validate(selfManifest, selfRes); len(errs) == 0 {
		t.Fatal("expected Validate to reject self-referencing parent by default")
	}
	selfManifest.Options = map[string]string{"drop_self_parent": "true"}
	selfResDrop, err := Load(selfManifest, strings.NewReader(selfTSV), LoadOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("self drop Load failed: %v", err)
	}
	if _, errs := Validate(selfManifest, selfResDrop); len(errs) != 0 {
		t.Fatalf("expected drop_self_parent=true to validate cleanly, got %v", errs)
	}
	if len(selfResDrop.Warnings) != 1 || len(selfResDrop.Concepts[0].Broader) != 0 {
		t.Errorf("unexpected drop_self_parent result: %+v", selfResDrop)
	}
}

func TestCTVMappingTSVLoader(t *testing.T) {
	tsv := "\xEF\xBB\xBFSource Genre\tTarget ID\tTarget Label\r\n" +
		"Label One\t200\tDesc One\r\n" +
		"Label Alt\t999\tDesc Alt\r\n" +
		"\r\n\r\n"
	manifest := SchemeManifest{
		Scheme:  "synth_mapping",
		Version: "1.0",
		Tier:    2,
		Loader:  LoaderCTVMappingTSV,
		Options: map[string]string{
			"from_col":       "Source Genre",
			"to_id_col":      "Target ID",
			"from_scheme":    "synth_src",
			"to_scheme":      "synth_dst",
			"to_version":     "1.0",
			"alt_to_scheme":  "synth_alt",
			"alt_to_version": "2.0",
			"alt_to_ids":     "999",
		},
	}
	res, err := Load(manifest, strings.NewReader(tsv), LoadOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if _, errs := Validate(manifest, res); len(errs) != 0 {
		t.Fatalf("Validate failed: %v", errs)
	}
	if len(res.Mappings) != 2 {
		t.Fatalf("got %d mappings, want 2", len(res.Mappings))
	}
	if res.Mappings[0].FromScheme != "synth_src" || res.Mappings[0].FromID != "label-one" || res.Mappings[0].ToScheme != "synth_dst" {
		t.Errorf("mapping[0] = %+v", res.Mappings[0])
	}
	if res.Mappings[1].ToScheme != "synth_alt" || res.Mappings[1].ToVersion != "2.0" {
		t.Errorf("mapping[1] alt routing = %+v", res.Mappings[1])
	}
}

func TestJSONLLoaderAndValidateAndFormatEmbedText(t *testing.T) {
	input := `
// comment line
# another comment
{"concept_id":"c1","pref_label":"Item One","definition":"First item.","attributes":{"k":"v"}}
{"concept_id":"c2","pref_label":"Item Two","path":["Root","Item Two"],"attributes":"{\"n\":2}","broader":["missing_parent"]}
`
	manifest := SchemeManifest{Scheme: "custom", Version: "1.0", Tier: 1, Loader: LoaderJSONL}
	res, err := Load(manifest, strings.NewReader(input), LoadOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	warnings, errs := Validate(manifest, res)
	if len(errs) != 0 {
		t.Fatalf("Validate failed: %v", errs)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "missing_parent") {
		t.Errorf("expected dangling broader warning, got %v", warnings)
	}
	// Pure Validate must not mutate res.Warnings and must return identical results when called twice.
	if len(res.Warnings) != 0 {
		t.Errorf("Validate mutated res.Warnings: %v", res.Warnings)
	}
	warnings2, errs2 := Validate(manifest, res)
	if !reflect.DeepEqual(warnings, warnings2) || !reflect.DeepEqual(errs, errs2) || len(res.Warnings) != 0 {
		t.Errorf("second Validate diverged: (%v, %v, res.Warnings=%v)", warnings2, errs2, res.Warnings)
	}
	if res.Concepts[0].Depth != 1 || res.Concepts[0].Status != StatusActive || res.Concepts[0].Attributes.JSONVal != `{"k":"v"}` {
		t.Errorf("c1 = %+v", res.Concepts[0])
	}
	if res.Concepts[1].Depth != 2 || res.Concepts[1].Attributes.JSONVal != `{"n":2}` {
		t.Errorf("c2 = %+v", res.Concepts[1])
	}

	// Duplicate key must fail closed.
	dup := &LoadResult{Concepts: []Concept{res.Concepts[0], res.Concepts[0]}}
	if _, errs := Validate(manifest, dup); len(errs) == 0 {
		t.Fatal("expected duplicate concept key error")
	}

	// Invalid JSON in Attributes must fail closed.
	badAttr := &LoadResult{Concepts: []Concept{{
		Scheme: "custom", SchemeVersion: "1.0", ConceptID: "x", PrefLabel: "X", Depth: 1, Status: StatusActive,
		Attributes: bigquery.NullJSON{JSONVal: "{bad", Valid: true},
	}}}
	if _, errs := Validate(manifest, badAttr); len(errs) == 0 {
		t.Fatal("expected invalid JSON attributes error")
	}

	// FormatEmbedText omits empty parts and redundant single-element path.
	got := FormatEmbedText(Concept{
		PrefLabel:  "Close-Up Shot",
		Path:       []string{"Shot Size", "Close-Up Shot"},
		Definition: "Tight framing on the subject.",
		AltLabels:  []string{"CU", "Close-Up Shot", "tight shot"},
	})
	want := "Close-Up Shot — Shot Size > Close-Up Shot — Tight framing on the subject. (also: CU, tight shot)"
	if got != want {
		t.Errorf("FormatEmbedText = %q, want %q", got, want)
	}
	flat := FormatEmbedText(Concept{PrefLabel: "Solo", Path: []string{"Solo"}})
	if flat != "Solo" {
		t.Errorf("flat FormatEmbedText = %q, want Solo", flat)
	}
}

func TestValidateCyclesMismatchesAndEmpty(t *testing.T) {
	manifest := SchemeManifest{Scheme: "sample", Version: "1.0", Tier: 1, Loader: LoaderJSONL}

	t.Run("2-node cycle A->B->A reports path", func(t *testing.T) {
		res := &LoadResult{Concepts: []Concept{
			{Scheme: "sample", SchemeVersion: "1.0", ConceptID: "A", PrefLabel: "A", Broader: []string{"B"}, Depth: 1, Status: StatusActive},
			{Scheme: "sample", SchemeVersion: "1.0", ConceptID: "B", PrefLabel: "B", Broader: []string{"A"}, Depth: 1, Status: StatusActive},
		}}
		_, errs := Validate(manifest, res)
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "A -> B -> A") {
			t.Fatalf("Validate(A->B->A) errs = %v, want cycle path A -> B -> A", errs)
		}
	})

	t.Run("3-node cycle with tail and diamond DAG", func(t *testing.T) {
		cyc := &LoadResult{Concepts: []Concept{
			{Scheme: "sample", SchemeVersion: "1.0", ConceptID: "X", PrefLabel: "X", Broader: []string{"A"}, Depth: 1, Status: StatusActive},
			{Scheme: "sample", SchemeVersion: "1.0", ConceptID: "A", PrefLabel: "A", Broader: []string{"B"}, Depth: 1, Status: StatusActive},
			{Scheme: "sample", SchemeVersion: "1.0", ConceptID: "B", PrefLabel: "B", Broader: []string{"C"}, Depth: 1, Status: StatusActive},
			{Scheme: "sample", SchemeVersion: "1.0", ConceptID: "C", PrefLabel: "C", Broader: []string{"A"}, Depth: 1, Status: StatusActive},
		}}
		_, errs := Validate(manifest, cyc)
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "A -> B -> C -> A") {
			t.Fatalf("Validate(3-cycle) errs = %v, want A -> B -> C -> A", errs)
		}

		dag := &LoadResult{Concepts: []Concept{
			{Scheme: "sample", SchemeVersion: "1.0", ConceptID: "A", PrefLabel: "A", Broader: []string{"B", "C"}, Depth: 3, Status: StatusActive},
			{Scheme: "sample", SchemeVersion: "1.0", ConceptID: "B", PrefLabel: "B", Broader: []string{"D"}, Depth: 2, Status: StatusActive},
			{Scheme: "sample", SchemeVersion: "1.0", ConceptID: "C", PrefLabel: "C", Broader: []string{"D"}, Depth: 2, Status: StatusActive},
			{Scheme: "sample", SchemeVersion: "1.0", ConceptID: "D", PrefLabel: "D", Depth: 1, Status: StatusActive},
		}}
		if warns, errs := Validate(manifest, dag); len(errs) != 0 || len(warns) != 0 {
			t.Fatalf("Validate(diamond DAG) = (%v, %v), want clean", warns, errs)
		}
	})

	t.Run("rejects mismatched scheme or scheme_version", func(t *testing.T) {
		badScheme := &LoadResult{Concepts: []Concept{
			{Scheme: "other", SchemeVersion: "1.0", ConceptID: "c1", PrefLabel: "One", Depth: 1, Status: StatusActive},
		}}
		if _, errs := Validate(manifest, badScheme); len(errs) == 0 || !strings.Contains(errs[0].Error(), "does not match manifest scheme") {
			t.Errorf("bad concept scheme errs = %v", errs)
		}

		badVer := &LoadResult{Concepts: []Concept{
			{Scheme: "sample", SchemeVersion: "2.0", ConceptID: "c1", PrefLabel: "One", Depth: 1, Status: StatusActive},
		}}
		if _, errs := Validate(manifest, badVer); len(errs) == 0 || !strings.Contains(errs[0].Error(), "does not match expected version") {
			t.Errorf("bad concept version errs = %v", errs)
		}

		badMap := &LoadResult{Mappings: []Mapping{
			{FromScheme: "wrong", FromVersion: "2.0", FromID: "f1", Relation: RelationCloseMatch, ToScheme: "dst", ToID: "t1"},
		}}
		if _, errs := Validate(manifest, badMap); len(errs) < 2 {
			t.Errorf("bad mapping scheme/version errs = %v, want >= 2 errors", errs)
		}
	})

	t.Run("rejects empty load with 0 concepts and 0 mappings", func(t *testing.T) {
		if _, errs := Validate(manifest, &LoadResult{}); len(errs) == 0 || !strings.Contains(errs[0].Error(), "0 concepts and 0 mappings") {
			t.Errorf("empty load errs = %v, want 0 concepts and 0 mappings error", errs)
		}
	})
}
