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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Load parses a single taxonomy source stream using the loader selected by
// manifest.Loader. Callers should run Validate before persisting the result.
func Load(manifest SchemeManifest, r io.Reader, opts LoadOptions) (*LoadResult, error) {
	switch manifest.Loader {
	case LoaderSKOSJSONLD:
		return loadSKOSJSONLD(manifest, r, opts)
	case LoaderEBUXML:
		return loadEBUXML(manifest, r, opts)
	case LoaderMovieLabsOMCCSV:
		return loadMovieLabsCSV(manifest, r, opts)
	case LoaderIABTSV:
		return loadIABTSV(manifest, r, opts)
	case LoaderJSONL:
		return loadJSONL(manifest, r, opts)
	case LoaderCTVMappingTSV:
		return loadCTVMappingTSV(manifest, r, opts)
	default:
		return nil, fmt.Errorf("unsupported ontology loader %q for scheme %q", manifest.Loader, manifest.Scheme)
	}
}

// LoadFromDir loads every matching file in dir in sorted filename order and
// merges the results, deduplicating concepts by ConceptID for multi-file
// schemes such as movielabs_omc_csv. The returned error is non-nil if dir
// contains no matching files.
func LoadFromDir(manifest SchemeManifest, dir string, opts LoadOptions) (*LoadResult, error) {
	res, _, err := loadDirWithHash(manifest, dir, opts)
	return res, err
}

// LoadFromPath loads a single file or a directory of files for manifest and
// returns the load result along with the lowercase hex SHA-256 digest of the
// raw input bytes. If manifest.SHA256 is set and does not match, an error is
// returned.
func LoadFromPath(manifest SchemeManifest, path string, opts LoadOptions) (*LoadResult, string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, "", fmt.Errorf("stat %s: %w", path, err)
	}
	var (
		res    *LoadResult
		digest string
	)
	if info.IsDir() {
		if manifest.Loader == LoaderMovieLabsOMCCSV {
			res, digest, err = loadDirWithHash(manifest, path, opts)
		} else if defName := strings.TrimSpace(manifest.Options["default_filename"]); defName != "" {
			res, digest, err = loadFileWithHash(manifest, filepath.Join(path, defName), opts)
		} else {
			res, digest, err = loadDirWithHash(manifest, path, opts)
		}
	} else {
		res, digest, err = loadFileWithHash(manifest, path, opts)
	}
	if err != nil {
		return nil, "", err
	}
	if want := strings.ToLower(strings.TrimSpace(manifest.SHA256)); want != "" && digest != want {
		return nil, "", fmt.Errorf("sha256 mismatch for %s: got %s, want %s", manifest.Key(), digest, want)
	}
	return res, digest, nil
}

// DirGlob returns the filename glob pattern used when reading manifest from a
// directory or object prefix.
func DirGlob(manifest SchemeManifest) string {
	if g := strings.TrimSpace(manifest.Options["glob"]); g != "" {
		return g
	}
	switch manifest.Loader {
	case LoaderMovieLabsOMCCSV:
		return "*.csv"
	case LoaderEBUXML:
		return "*.xml"
	case LoaderSKOSJSONLD:
		return "*.jsonld"
	case LoaderIABTSV, LoaderCTVMappingTSV:
		return "*.tsv"
	case LoaderJSONL:
		return "*.jsonl"
	default:
		return "*"
	}
}

func loadFileWithHash(manifest SchemeManifest, path string, opts LoadOptions) (*LoadResult, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("reading %s: %w", path, err)
	}
	sum := sha256.Sum256(raw)
	res, err := Load(manifest, strings.NewReader(string(raw)), opts)
	if err != nil {
		return nil, "", fmt.Errorf("loading %s: %w", path, err)
	}
	return res, hex.EncodeToString(sum[:]), nil
}

func loadDirWithHash(manifest SchemeManifest, dir string, opts LoadOptions) (*LoadResult, string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, "", fmt.Errorf("reading directory %s: %w", dir, err)
	}
	pattern := DirGlob(manifest)
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ok, err := filepath.Match(pattern, e.Name())
		if err != nil {
			return nil, "", fmt.Errorf("invalid glob %q: %w", pattern, err)
		}
		if ok {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, "", fmt.Errorf("no files matching %q found in %s", pattern, dir)
	}
	var named []NamedSource
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, "", fmt.Errorf("reading %s: %w", filepath.Join(dir, name), err)
		}
		named = append(named, NamedSource{Name: name, Data: raw})
	}
	return LoadNamedSources(manifest, named, opts)
}

// NamedSource pairs a relative file/object name with its raw bytes for
// deterministic multi-file loading (used for both local directories and GCS
// prefixes).
type NamedSource struct {
	Name string
	Data []byte
}

// LoadNamedSources loads multiple sources in sorted Name order, returning the
// merged LoadResult and a deterministic SHA-256 over the sorted names and raw
// payloads.
func LoadNamedSources(manifest SchemeManifest, sources []NamedSource, opts LoadOptions) (*LoadResult, string, error) {
	if len(sources) == 0 {
		return nil, "", fmt.Errorf("no input sources provided for %s", manifest.Key())
	}
	sorted := append([]NamedSource(nil), sources...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	hasher := sha256.New()
	merged := &LoadResult{}
	seenOMC := make(map[string]int)

	for _, src := range sorted {
		_, _ = io.WriteString(hasher, src.Name)
		_, _ = hasher.Write([]byte{0})
		_, _ = hasher.Write(src.Data)
		_, _ = hasher.Write([]byte{0})

		part, err := Load(manifest, strings.NewReader(string(src.Data)), opts)
		if err != nil {
			return nil, "", fmt.Errorf("loading %s: %w", src.Name, err)
		}
		merged.Skipped += part.Skipped
		merged.Warnings = append(merged.Warnings, part.Warnings...)
		merged.Mappings = append(merged.Mappings, part.Mappings...)
		if part.DetectedVersion != "" && merged.DetectedVersion == "" {
			merged.DetectedVersion = part.DetectedVersion
		}
		if manifest.Loader == LoaderMovieLabsOMCCSV {
			mergeOMCConcepts(merged, seenOMC, part.Concepts)
		} else {
			merged.Concepts = append(merged.Concepts, part.Concepts...)
		}
	}
	return merged, hex.EncodeToString(hasher.Sum(nil)), nil
}

// Validate checks manifest and loaded rows fail-closed without mutating res.
// Fatal integrity violations are returned as errs; non-fatal issues (such as
// dangling broader references) are returned as warnings.
func Validate(manifest SchemeManifest, res *LoadResult) ([]string, []error) {
	var (
		warnings []string
		errs     []error
	)
	manifestScheme := strings.TrimSpace(manifest.Scheme)
	if manifestScheme == "" {
		errs = append(errs, fmt.Errorf("manifest scheme must not be empty"))
	}
	if manifest.Tier != 1 && manifest.Tier != 2 {
		errs = append(errs, fmt.Errorf("manifest tier must be 1 or 2, got %d", manifest.Tier))
	}
	if res == nil {
		return nil, append(errs, fmt.Errorf("load result must not be nil"))
	}
	if len(res.Concepts) == 0 && len(res.Mappings) == 0 {
		errs = append(errs, fmt.Errorf("load result for %s contains 0 concepts and 0 mappings", manifest.Key()))
	}
	var idRe *regexp.Regexp
	if pat := strings.TrimSpace(manifest.IDPattern); pat != "" {
		var err error
		idRe, err = regexp.Compile(pat)
		if err != nil {
			errs = append(errs, fmt.Errorf("invalid manifest id_pattern %q: %w", pat, err))
		}
	}

	expectedVersion := strings.TrimSpace(manifest.Version)
	if v := strings.TrimSpace(res.DetectedVersion); v != "" {
		expectedVersion = v
	}

	type conceptKey struct {
		scheme  string
		version string
		id      string
	}
	seen := make(map[conceptKey]struct{}, len(res.Concepts))
	byID := make(map[string]struct{}, len(res.Concepts))
	adj := make(map[string][]string, len(res.Concepts))
	for i, c := range res.Concepts {
		cs := strings.TrimSpace(c.Scheme)
		if cs == "" {
			errs = append(errs, fmt.Errorf("concept[%d] (%q): empty scheme", i, c.ConceptID))
		} else if manifestScheme != "" && cs != manifestScheme {
			errs = append(errs, fmt.Errorf("concept[%d] (%q): scheme %q does not match manifest scheme %q", i, c.ConceptID, c.Scheme, manifestScheme))
		}
		cv := strings.TrimSpace(c.SchemeVersion)
		if cv == "" {
			errs = append(errs, fmt.Errorf("concept[%d] (%q): empty scheme_version", i, c.ConceptID))
		} else if expectedVersion != "" && cv != expectedVersion {
			errs = append(errs, fmt.Errorf("concept[%d] (%q): scheme_version %q does not match expected version %q", i, c.ConceptID, c.SchemeVersion, expectedVersion))
		}
		if strings.TrimSpace(c.ConceptID) == "" {
			errs = append(errs, fmt.Errorf("concept[%d]: empty concept_id", i))
		}
		if strings.TrimSpace(c.PrefLabel) == "" {
			errs = append(errs, fmt.Errorf("concept[%d] (%q): empty pref_label", i, c.ConceptID))
		}
		if c.Depth < 1 {
			errs = append(errs, fmt.Errorf("concept[%d] (%q): depth must be >= 1, got %d", i, c.ConceptID, c.Depth))
		}
		switch c.Status {
		case StatusActive, StatusDeprecated, StatusReview:
		default:
			errs = append(errs, fmt.Errorf("concept[%d] (%q): invalid status %q", i, c.ConceptID, c.Status))
		}
		if idRe != nil && c.ConceptID != "" && !idRe.MatchString(c.ConceptID) {
			errs = append(errs, fmt.Errorf("concept[%d] (%q): does not match id_pattern %q", i, c.ConceptID, manifest.IDPattern))
		}
		if c.Attributes.Valid && !json.Valid([]byte(c.Attributes.JSONVal)) {
			errs = append(errs, fmt.Errorf("concept[%d] (%q): attributes is not valid JSON", i, c.ConceptID))
		}
		key := conceptKey{scheme: c.Scheme, version: c.SchemeVersion, id: c.ConceptID}
		if _, dup := seen[key]; dup {
			errs = append(errs, fmt.Errorf("duplicate concept key (%s, %s, %s)", c.Scheme, c.SchemeVersion, c.ConceptID))
		}
		seen[key] = struct{}{}
		if c.ConceptID != "" {
			byID[c.ConceptID] = struct{}{}
			adj[c.ConceptID] = appendUnique(adj[c.ConceptID], c.Broader...)
		}
	}

	for _, c := range res.Concepts {
		for _, b := range c.Broader {
			if b == "" || b == c.ConceptID {
				continue
			}
			if _, ok := byID[b]; !ok {
				warnings = append(warnings, fmt.Sprintf("concept %q references dangling broader ID %q", c.ConceptID, b))
			}
		}
	}

	errs = append(errs, detectBroaderCycles(byID, adj)...)

	expectedFromScheme := strings.TrimSpace(manifest.MappingFromScheme())
	type mappingKey struct {
		fromScheme, fromVersion, fromID, relation, toScheme, toVersion, toID string
	}
	seenMappings := make(map[mappingKey]struct{}, len(res.Mappings))
	for i, m := range res.Mappings {
		if strings.TrimSpace(m.FromScheme) == "" || strings.TrimSpace(m.FromID) == "" {
			errs = append(errs, fmt.Errorf("mapping[%d]: empty from_scheme or from_id", i))
		} else if expectedFromScheme != "" && strings.TrimSpace(m.FromScheme) != expectedFromScheme {
			errs = append(errs, fmt.Errorf("mapping[%d] (%s -> %s): from_scheme %q does not match manifest from_scheme %q", i, m.FromID, m.ToID, m.FromScheme, expectedFromScheme))
		}
		if expectedVersion != "" && strings.TrimSpace(m.FromVersion) != "" && strings.TrimSpace(m.FromVersion) != expectedVersion {
			errs = append(errs, fmt.Errorf("mapping[%d] (%s -> %s): from_version %q does not match expected version %q", i, m.FromID, m.ToID, m.FromVersion, expectedVersion))
		}
		if strings.TrimSpace(m.ToScheme) == "" || strings.TrimSpace(m.ToID) == "" {
			errs = append(errs, fmt.Errorf("mapping[%d]: empty to_scheme or to_id", i))
		}
		switch m.Relation {
		case RelationExactMatch, RelationCloseMatch, RelationBroadMatch, RelationNarrowMatch:
		default:
			errs = append(errs, fmt.Errorf("mapping[%d] (%s -> %s): invalid relation %q", i, m.FromID, m.ToID, m.Relation))
		}
		mk := mappingKey{m.FromScheme, m.FromVersion, m.FromID, m.Relation, m.ToScheme, m.ToVersion, m.ToID}
		if _, dup := seenMappings[mk]; dup {
			errs = append(errs, fmt.Errorf("duplicate mapping (%s:%s -%s-> %s:%s)", m.FromScheme, m.FromID, m.Relation, m.ToScheme, m.ToID))
		}
		seenMappings[mk] = struct{}{}
	}
	return warnings, errs
}

func detectBroaderCycles(byID map[string]struct{}, adj map[string][]string) []error {
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	const (
		unvisited uint8 = 0
		visiting  uint8 = 1
		done      uint8 = 2
	)
	state := make(map[string]uint8, len(ids))
	stackIdx := make(map[string]int, len(ids))
	var stack []string
	var errs []error

	var dfs func(id string)
	dfs = func(id string) {
		state[id] = visiting
		stackIdx[id] = len(stack)
		stack = append(stack, id)
		for _, parent := range adj[id] {
			if _, ok := byID[parent]; !ok {
				continue
			}
			switch state[parent] {
			case visiting:
				cycle := append(append([]string(nil), stack[stackIdx[parent]:]...), parent)
				errs = append(errs, fmt.Errorf("broader cycle detected: %s", strings.Join(cycle, " -> ")))
			case unvisited:
				dfs(parent)
			}
		}
		stack = stack[:len(stack)-1]
		delete(stackIdx, id)
		state[id] = done
	}

	for _, id := range ids {
		if state[id] == unvisited {
			dfs(id)
		}
	}
	return errs
}

// FormatEmbedText formats a concept as
// "<PrefLabel> — <Path> — <Definition> (also: <AltLabels>)", omitting empty
// parts. A single-element Path identical to PrefLabel is omitted to avoid
// duplicating the label on flat vocabularies.
func FormatEmbedText(c Concept) string {
	var parts []string
	label := collapseWhitespace(c.PrefLabel)
	if label != "" {
		parts = append(parts, label)
	}
	var pathParts []string
	for _, p := range c.Path {
		if t := collapseWhitespace(p); t != "" {
			pathParts = append(pathParts, t)
		}
	}
	if len(pathParts) > 0 && !(len(pathParts) == 1 && pathParts[0] == label) {
		parts = append(parts, strings.Join(pathParts, " > "))
	}
	if def := collapseWhitespace(c.Definition); def != "" {
		parts = append(parts, def)
	}
	out := strings.Join(parts, " — ")
	var alts []string
	for _, a := range c.AltLabels {
		if t := collapseWhitespace(a); t != "" && t != label {
			alts = appendUnique(alts, t)
		}
	}
	if len(alts) > 0 {
		also := "(also: " + strings.Join(alts, ", ") + ")"
		if out == "" {
			return also
		}
		out += " " + also
	}
	return out
}
