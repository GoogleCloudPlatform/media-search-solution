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
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

func loadMovieLabsCSV(manifest SchemeManifest, r io.Reader, opts LoadOptions) (*LoadResult, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("reading MovieLabs OMC CSV: %w", err)
	}
	cr := csv.NewReader(bytes.NewReader(stripBOM(raw)))
	cr.FieldsPerRecord = -1

	var header []string
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("reading MovieLabs OMC CSV: empty file")
		}
		if err != nil {
			return nil, fmt.Errorf("reading MovieLabs OMC CSV header: %w", err)
		}
		if allCellsEmpty(rec) {
			continue
		}
		header = rec
		break
	}

	colIdx := make(map[string]int, len(header))
	for i, h := range header {
		key := strings.ToLower(collapseWhitespace(h))
		if key == "" {
			continue // Ignore empty leading column 0.
		}
		if _, exists := colIdx[key]; !exists {
			colIdx[key] = i
		}
	}

	prefCol, ok := colIdx[strings.ToLower(optionString(manifest, "name_col", "Preferred Label"))]
	if !ok {
		return nil, errors.New("MovieLabs OMC CSV missing Preferred Label column")
	}
	get := func(rec []string, name string) string {
		idx, ok := colIdx[strings.ToLower(name)]
		if !ok || idx >= len(rec) {
			return ""
		}
		return collapseWhitespace(rec[idx])
	}

	idPrefix := strings.TrimSpace(manifest.Options["id_prefix"])
	now := opts.timestamp()
	res := &LoadResult{}
	seen := make(map[string]int)

	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading MovieLabs OMC CSV row: %w", err)
		}
		if allCellsEmpty(rec) {
			continue
		}

		col0 := ""
		if len(rec) > 0 {
			col0 = collapseWhitespace(rec[0])
		}
		prefLabel := ""
		if prefCol < len(rec) {
			prefLabel = collapseWhitespace(rec[prefCol])
		}
		inSchemeRaw := get(rec, "In Scheme")
		statusRaw := get(rec, "Status")

		if isOMCPlaceholderRow(col0, prefLabel, inSchemeRaw, statusRaw) {
			res.Skipped++
			continue
		}
		if prefLabel == "" {
			res.Skipped++
			continue
		}

		conceptID := slugify(prefLabel)
		if idPrefix != "" && conceptID != "" {
			conceptID = idPrefix + conceptID
		}

		status := mapOMCStatus(statusRaw)

		var inSchemes []string
		for _, part := range strings.Split(inSchemeRaw, ",") {
			if t := collapseWhitespace(part); t != "" && t != "---" {
				inSchemes = appendUnique(inSchemes, t)
			}
		}
		sort.Strings(inSchemes)

		// Split Alt. Label on semicolons only so comma-containing labels such as
		// "Sound Editorial, Unit" are preserved intact.
		var altLabels []string
		if altRaw := get(rec, "Alt. Label"); altRaw != "" {
			for _, part := range strings.Split(altRaw, ";") {
				if t := collapseWhitespace(part); t != "" && t != prefLabel {
					altLabels = appendUnique(altLabels, t)
				}
			}
		}

		def := get(rec, "Definition")
		attrs := make(map[string]any)
		if len(inSchemes) > 0 {
			attrs["in_scheme"] = inSchemes
		}
		if ex := get(rec, "Example"); ex != "" {
			attrs["example"] = ex
		}
		if note := get(rec, "Editorial Note"); note != "" {
			attrs["editorial_note"] = note
		}
		attrJSON, err := marshalAttributes(attrs)
		if err != nil {
			return nil, fmt.Errorf("concept %q: %w", conceptID, err)
		}

		concept := Concept{
			Scheme:        manifest.Scheme,
			SchemeVersion: manifest.Version,
			ConceptID:     conceptID,
			PrefLabel:     prefLabel,
			AltLabels:     altLabels,
			Definition:    def,
			Path:          []string{prefLabel},
			Tier:          1,
			Status:        status,
			Attributes:    attrJSON,
			LoadedAt:      now,
		}
		mergeOMCConcepts(res, seen, []Concept{concept})
	}

	return res, nil
}

func isOMCPlaceholderRow(col0, prefLabel, inScheme, status string) bool {
	if strings.EqualFold(col0, "Missing action") {
		return true
	}
	if strings.EqualFold(prefLabel, "Label...") {
		return true
	}
	if inScheme == "---" && strings.EqualFold(status, "Status...") {
		return true
	}
	return false
}

func mapOMCStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "published", "active":
		return StatusActive
	case "review", "in review":
		return StatusReview
	case "deprecated", "retired":
		return StatusDeprecated
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func mergeOMCConcepts(dst *LoadResult, seen map[string]int, incoming []Concept) {
	for _, c := range incoming {
		idx, dup := seen[c.ConceptID]
		if !dup {
			seen[c.ConceptID] = len(dst.Concepts)
			dst.Concepts = append(dst.Concepts, c)
			continue
		}
		dst.Skipped++
		existing := &dst.Concepts[idx]
		if existing.Definition != c.Definition {
			dst.Warnings = append(dst.Warnings, fmt.Sprintf("duplicate OMC concept %q (%s) has differing definitions; keeping first", c.ConceptID, c.PrefLabel))
		}
		mergedAttrs := mergeOMCInScheme(existing.Attributes.JSONVal, c.Attributes.JSONVal)
		if mergedAttrs != "" {
			existing.Attributes.JSONVal = mergedAttrs
			existing.Attributes.Valid = true
		}
		existing.AltLabels = appendUnique(existing.AltLabels, c.AltLabels...)
	}
}

func mergeOMCInScheme(a, b string) string {
	var ma, mb map[string]any
	if a != "" {
		_ = json.Unmarshal([]byte(a), &ma)
	}
	if b != "" {
		_ = json.Unmarshal([]byte(b), &mb)
	}
	if ma == nil {
		ma = make(map[string]any)
	}
	schemes := extractStringSlice(ma["in_scheme"])
	schemes = appendUnique(schemes, extractStringSlice(mb["in_scheme"])...)
	sort.Strings(schemes)
	if len(schemes) > 0 {
		ma["in_scheme"] = schemes
	}
	if _, ok := ma["example"]; !ok && mb != nil {
		if ex, ok := mb["example"]; ok {
			ma["example"] = ex
		}
	}
	if _, ok := ma["editorial_note"]; !ok && mb != nil {
		if note, ok := mb["editorial_note"]; ok {
			ma["editorial_note"] = note
		}
	}
	if len(ma) == 0 {
		return ""
	}
	out, err := json.Marshal(ma)
	if err != nil {
		return a
	}
	return string(out)
}

func extractStringSlice(v any) []string {
	items, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, it := range items {
		if s, ok := it.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}
