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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileLintStarterProfiles(t *testing.T) {
	catPath := findCatalogPath(t)
	profilesPath := filepath.Join(filepath.Dir(catPath), "profiles.toml")

	var out, errBuf bytes.Buffer
	err := runCLI(context.Background(), []string{
		"profile", "lint", "-profiles=" + profilesPath, "-catalog=" + catPath,
	}, &out, &errBuf, defaultDeps())
	if err != nil {
		t.Fatalf("profile lint failed: %v\nstderr: %s", err, errBuf.String())
	}
	got := out.String()
	for _, want := range []string{
		"PROFILE base@1.0",
		"PROFILE film@1.0 (chain=base -> film, unit=scene, axes=3)",
		"PROFILE trailer_promo@1.0 (chain=base -> trailer_promo, unit=beat, axes=4)",
		"PROFILE bundled_only@1.0 (chain=bundled_only, axes=3)",
		"key_moments: km_trailer@1.0",
		"shot_grammar: movielabs_creative_vocabulary@1.0",
		"WARN: scheme iptc_mediatopic@2026-09-30 has no bundled default_source",
		"WARN: scheme iptc_genre@2024-02-13 has no bundled default_source",
		"OK: linted 4 profile(s)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("stdout missing %q:\n%s", want, got)
		}
	}
}

func TestProfileLintFailsClosedWithNoStdoutOutput(t *testing.T) {
	dir := t.TempDir()
	catFile := filepath.Join(dir, "catalog.toml")
	if err := os.WriteFile(catFile, []byte(`
[[schemes]]
scheme = "pub"
version = "1.0"
tier = 1
loader = "jsonl"

[[schemes]]
scheme = "res"
version = "3.1"
tier = 2
loader = "iab_tsv"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	t2Profiles := filepath.Join(dir, "tier2.toml")
	if err := os.WriteFile(t2Profiles, []byte(`
[[profiles]]
id = "base"
version = "1.0"
axes = [
  { axis = "topic", scheme = "res", scheme_version = "3.1", method = "retrieve_verify" },
]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	err := runCLI(context.Background(), []string{
		"profile", "lint", "-profiles=" + t2Profiles, "-catalog=" + catFile,
	}, &out, &errBuf, defaultDeps())
	if err == nil || !strings.Contains(err.Error(), "tier 2") {
		t.Fatalf("expected tier 2 lint error, got %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("expected empty stdout on lint failure, got:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	err = runCLI(context.Background(), []string{
		"profile", "lint", "-profiles=" + t2Profiles, "-catalog=" + catFile, "-include-tier2",
	}, &out, &errBuf, defaultDeps())
	if err != nil {
		t.Fatalf("expected -include-tier2 to pass, got %v", err)
	}
	if !strings.Contains(out.String(), "OK: linted 1 profile(s)") || !strings.Contains(out.String(), "WARN: scheme res@3.1") {
		t.Errorf("unexpected stdout:\n%s", out.String())
	}

	badProfiles := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(badProfiles, []byte(`
[[profiles]]
id = "base"
version = "1.0"

[[profiles]]
id = "child"
version = "1.0"
extends = "missing_parent"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	err = runCLI(context.Background(), []string{
		"profile", "lint", "-profiles=" + badProfiles, "-catalog=" + catFile,
	}, &out, &errBuf, defaultDeps())
	if err == nil || !strings.Contains(err.Error(), "unknown parent") {
		t.Fatalf("expected unknown parent error, got %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("expected empty stdout on bad profile failure, got:\n%s", out.String())
	}
}
