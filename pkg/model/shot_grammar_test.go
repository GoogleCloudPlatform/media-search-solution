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

package model

import (
	"slices"
	"testing"
)

func TestShotGrammarVocabularies(t *testing.T) {
	if ShotGrammarVocabVersion != "movielabs-creative-vocabulary-1.0" {
		t.Fatalf("ShotGrammarVocabVersion = %q, want movielabs-creative-vocabulary-1.0", ShotGrammarVocabVersion)
	}

	cases := []struct {
		name  string
		list  func() []string
		valid func(string) bool
		wantN int
	}{
		{"shot_size", ShotSizeValues, IsValidShotSize, 11},
		{"camera_angle", CameraAngleValues, IsValidCameraAngle, 10},
		{"camera_movement", CameraMovementValues, IsValidCameraMovement, 25},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vals := tc.list()
			if len(vals) != tc.wantN {
				t.Fatalf("len(%s) = %d, want %d", tc.name, len(vals), tc.wantN)
			}
			seen := make(map[string]bool, len(vals))
			for _, v := range vals {
				if v == "" {
					t.Errorf("%s contains empty term", tc.name)
				}
				if seen[v] {
					t.Errorf("%s contains duplicate term %q", tc.name, v)
				}
				seen[v] = true
				if !tc.valid(v) {
					t.Errorf("valid(%q) = false, want true", v)
				}
			}
			for _, bad := range []string{"", "Other", "OTHER", "Insert", "unknown"} {
				if tc.valid(bad) {
					t.Errorf("valid(%q) = true, want false", bad)
				}
			}
			// Mutating the returned slice must not affect subsequent calls or validation.
			origFirst := vals[0]
			vals[0] = "MUTATED"
			if tc.valid("MUTATED") {
				t.Errorf("mutating returned slice affected validator")
			}
			again := tc.list()
			if again[0] != origFirst {
				t.Errorf("mutating returned slice affected next call: got %q, want %q", again[0], origFirst)
			}
		})
	}
}

func TestNewSegmentExtractorWithShotsSchema(t *testing.T) {
	base := NewSegmentExtractorSchema()
	if _, hasShots := base.Properties["shots"]; hasShots {
		t.Fatalf("NewSegmentExtractorSchema() unexpectedly contains shots")
	}
	if !slices.Equal(base.Required, []string{"sequence", "start", "end", "script"}) {
		t.Errorf("NewSegmentExtractorSchema().Required = %v", base.Required)
	}

	s := NewSegmentExtractorWithShotsSchema()
	if s.Type != "object" {
		t.Fatalf("Type = %q, want object", s.Type)
	}
	wantReq := []string{"sequence", "start", "end", "script", "shots"}
	if !slices.Equal(s.Required, wantReq) {
		t.Errorf("Required = %v, want %v", s.Required, wantReq)
	}
	for _, k := range wantReq {
		if _, ok := s.Properties[k]; !ok {
			t.Errorf("missing top-level property %q", k)
		}
	}

	shots := s.Properties["shots"]
	if shots.Type != "array" || shots.Items == nil || shots.Items.Type != "object" {
		t.Fatalf("shots schema = %#v, want array of object", shots)
	}
	props := shots.Items.Properties
	grammarChecks := []struct {
		field string
		want  []string
	}{
		{"shot_size", ShotSizeValues()},
		{"camera_angle", CameraAngleValues()},
		{"camera_movement", CameraMovementValues()},
	}
	for _, gc := range grammarChecks {
		p, ok := props[gc.field]
		if !ok {
			t.Fatalf("missing shot property %q", gc.field)
		}
		if p.Type != "string" {
			t.Errorf("%s.Type = %q, want string", gc.field, p.Type)
		}
		if p.Nullable == nil || !*p.Nullable {
			t.Errorf("%s.Nullable = %v, want true", gc.field, p.Nullable)
		}
		if !slices.Equal(p.Enum, gc.want) {
			t.Errorf("%s.Enum mismatch: got %d entries, want %d", gc.field, len(p.Enum), len(gc.want))
		}
		if slices.Contains(p.Enum, "Other") || slices.Contains(p.Enum, "OTHER") {
			t.Errorf("%s.Enum should not contain a non-MovieLabs Other entry", gc.field)
		}
		// Mutating the schema's Enum must not affect vocabulary helpers.
		p.Enum[0] = "MUTATED"
		if !slices.Equal(gc.want, func() []string {
			switch gc.field {
			case "shot_size":
				return ShotSizeValues()
			case "camera_angle":
				return CameraAngleValues()
			default:
				return CameraMovementValues()
			}
		}()) {
			t.Errorf("mutating %s.Enum affected vocabulary helper", gc.field)
		}
	}

	if props["index"].Type != "integer" || props["description"].Type != "string" || props["on_screen_text"].Type != "string" || props["same_shot_as_previous"].Type != "boolean" {
		t.Errorf("unexpected scalar shot property types: %+v", props)
	}
	for _, arr := range []string{"people", "inferred_names"} {
		if props[arr].Type != "array" || props[arr].Items == nil || props[arr].Items.Type != "string" {
			t.Errorf("%s = %#v, want array of string", arr, props[arr])
		}
	}
	mt := props["missed_transitions"]
	if mt.Type != "array" || mt.Items == nil || mt.Items.Type != "object" {
		t.Fatalf("missed_transitions = %#v, want array of object", mt)
	}
	mtProps := mt.Items.Properties
	if mtProps["offset_s"].Type != "number" {
		t.Errorf("missed_transitions.offset_s.Type = %q, want number", mtProps["offset_s"].Type)
	}
	wantTypes := []string{"CUT", "DISSOLVE", "FADE", "WIPE", "OTHER"}
	if mtProps["type"].Type != "string" || !slices.Equal(mtProps["type"].Enum, wantTypes) {
		t.Errorf("missed_transitions.type = %#v, want enum %v", mtProps["type"], wantTypes)
	}
	if mtProps["note"].Type != "string" || mtProps["note"].Nullable == nil || !*mtProps["note"].Nullable {
		t.Errorf("missed_transitions.note = %#v, want nullable string", mtProps["note"])
	}
	if !slices.Equal(mt.Items.Required, []string{"offset_s", "type"}) {
		t.Errorf("missed_transitions.Items.Required = %v, want [offset_s type]", mt.Items.Required)
	}
	if ncl, ok := props["needs_closer_look"]; !ok || ncl.Type != "boolean" {
		t.Errorf("needs_closer_look = %#v, want optional boolean property", ncl)
	}
	if slices.Contains(shots.Items.Required, "needs_closer_look") {
		t.Errorf("needs_closer_look should be optional, not in Required: %v", shots.Items.Required)
	}
	if _, hasNearBlack := props["near_black"]; hasNearBlack {
		t.Errorf("near_black should be set deterministically by Go, not present in model schema")
	}
}

func TestNewShotDescriptionsChunkSchema(t *testing.T) {
	s := NewShotDescriptionsChunkSchema()
	if s.Type != "object" {
		t.Fatalf("Type = %q, want object", s.Type)
	}
	if !slices.Equal(s.Required, []string{"shots"}) {
		t.Errorf("Required = %v, want [shots]", s.Required)
	}
	for _, forbidden := range []string{"sequence", "start", "end", "script"} {
		if _, ok := s.Properties[forbidden]; ok {
			t.Errorf("chunk schema unexpectedly contains segment field %q", forbidden)
		}
	}
	shots := s.Properties["shots"]
	if shots == nil || shots.Type != "array" || shots.Items == nil {
		t.Fatalf("shots = %#v, want array of shot items", shots)
	}
	if ncl := shots.Items.Properties["needs_closer_look"]; ncl == nil || ncl.Type != "boolean" {
		t.Errorf("needs_closer_look = %#v, want boolean", ncl)
	}
	if slices.Contains(shots.Items.Required, "needs_closer_look") {
		t.Errorf("needs_closer_look should be optional")
	}
	if _, hasNearBlack := shots.Items.Properties["near_black"]; hasNearBlack {
		t.Errorf("near_black should not be in chunk schema")
	}
}

func TestNewSingleShotDescriptionSchema(t *testing.T) {
	s := NewSingleShotDescriptionSchema()
	if s.Type != "object" {
		t.Fatalf("Type = %q, want object", s.Type)
	}
	if _, hasShots := s.Properties["shots"]; hasShots {
		t.Errorf("single shot schema should not wrap in shots array")
	}
	for _, req := range []string{"index", "description", "shot_size", "camera_angle", "camera_movement"} {
		if !slices.Contains(s.Required, req) {
			t.Errorf("single shot schema missing required field %q", req)
		}
	}
	if ncl := s.Properties["needs_closer_look"]; ncl == nil || ncl.Type != "boolean" || slices.Contains(s.Required, "needs_closer_look") {
		t.Errorf("needs_closer_look should be optional boolean, got %#v", ncl)
	}
}
