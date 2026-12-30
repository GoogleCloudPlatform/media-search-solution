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
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"cloud.google.com/go/bigquery"
)

var (
	utf8BOM     = []byte{0xEF, 0xBB, 0xBF}
	nonSlugRe   = regexp.MustCompile(`[^a-z0-9]+`)
	spaceRepl   = strings.NewReplacer("\u00a0", " ", "\u202f", " ")
	whitespaceR = regexp.MustCompile(`\s+`)
)

func stripBOM(b []byte) []byte {
	return bytes.TrimPrefix(b, utf8BOM)
}

func cleanCell(s string) string {
	return strings.TrimSpace(spaceRepl.Replace(s))
}

func collapseWhitespace(s string) string {
	return strings.TrimSpace(whitespaceR.ReplaceAllString(spaceRepl.Replace(s), " "))
}

func slugify(s string) string {
	s = strings.ToLower(cleanCell(s))
	// Strip ASCII apostrophes inside words before splitting on punctuation so
	// "Worm's Eye View" becomes "worms-eye-view".
	s = strings.ReplaceAll(s, "'", "")
	s = strings.ReplaceAll(s, "\u2019", "")
	s = nonSlugRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

func optionBool(m SchemeManifest, key string) bool {
	v, ok := m.Options[key]
	if !ok {
		return false
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	return err == nil && b
}

func optionString(m SchemeManifest, key, fallback string) string {
	if v := strings.TrimSpace(m.Options[key]); v != "" {
		return v
	}
	return fallback
}

func optionSet(m SchemeManifest, key string) map[string]bool {
	raw := strings.TrimSpace(m.Options[key])
	if raw == "" {
		return nil
	}
	out := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		if t := strings.TrimSpace(part); t != "" {
			out[t] = true
		}
	}
	return out
}

func marshalAttributes(attrs map[string]any) (bigquery.NullJSON, error) {
	if len(attrs) == 0 {
		return bigquery.NullJSON{}, nil
	}
	b, err := json.Marshal(attrs)
	if err != nil {
		return bigquery.NullJSON{}, fmt.Errorf("marshaling concept attributes: %w", err)
	}
	return bigquery.NullJSON{JSONVal: string(b), Valid: true}, nil
}

func appendUnique(dst []string, vals ...string) []string {
	for _, v := range vals {
		if v == "" {
			continue
		}
		found := false
		for _, existing := range dst {
			if existing == v {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, v)
		}
	}
	return dst
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func splitTSVLines(raw []byte) []string {
	s := string(stripBOM(raw))
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}

func isBlankLine(line string) bool {
	return strings.TrimFunc(line, unicode.IsSpace) == ""
}

func allCellsEmpty(cols []string) bool {
	for _, c := range cols {
		if cleanCell(c) != "" {
			return false
		}
	}
	return true
}

// buildLabelPaths walks broader links (using the first broader entry per
// concept) to populate root-to-self PrefLabel paths without risking infinite
// recursion on cycles or self-references. When multiple rows share an ID, the
// first row wins for indexing while every row stays in place so Validate still
// detects duplicates.
func buildLabelPaths(concepts []Concept) {
	byID := make(map[string]Concept, len(concepts))
	for _, c := range concepts {
		if _, exists := byID[c.ConceptID]; !exists {
			byID[c.ConceptID] = c
		}
	}
	memo := make(map[string][]string, len(concepts))
	var resolve func(id string, visiting map[string]bool) []string
	resolve = func(id string, visiting map[string]bool) []string {
		if p, ok := memo[id]; ok {
			return p
		}
		c, ok := byID[id]
		if !ok {
			return nil
		}
		visiting[id] = true
		var parentPath []string
		if len(c.Broader) > 0 {
			pid := c.Broader[0]
			if pid != "" && pid != id && !visiting[pid] {
				parentPath = resolve(pid, visiting)
			}
		}
		delete(visiting, id)
		path := make([]string, 0, len(parentPath)+1)
		path = append(path, parentPath...)
		if c.PrefLabel != "" {
			path = append(path, c.PrefLabel)
		}
		memo[id] = path
		return path
	}
	for i := range concepts {
		p := resolve(concepts[i].ConceptID, make(map[string]bool))
		if len(p) == 0 && concepts[i].PrefLabel != "" {
			p = []string{concepts[i].PrefLabel}
		}
		concepts[i].Path = append([]string(nil), p...)
		concepts[i].Depth = len(concepts[i].Path)
	}
}
