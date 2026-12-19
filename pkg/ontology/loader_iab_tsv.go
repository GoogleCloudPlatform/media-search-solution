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
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var tierColRe = regexp.MustCompile(`(?i)^tier\s*(\d+)$`)

type tierColumn struct {
	level int
	index int
}

func loadIABTSV(manifest SchemeManifest, r io.Reader, opts LoadOptions) (*LoadResult, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("reading IAB TSV: %w", err)
	}
	lines := splitTSVLines(raw)
	if manifest.SkipRows < 0 {
		return nil, fmt.Errorf("invalid skip_rows %d", manifest.SkipRows)
	}

	preHeaderExtCols := make(map[int]bool)
	lineIdx := 0
	for skipped := 0; skipped < manifest.SkipRows && lineIdx < len(lines); skipped++ {
		cols := strings.Split(lines[lineIdx], "\t")
		for i, c := range cols {
			if strings.Contains(strings.ToLower(cleanCell(c)), "extension") {
				preHeaderExtCols[i] = true
			}
		}
		lineIdx++
	}

	var header []string
	for lineIdx < len(lines) {
		line := lines[lineIdx]
		lineIdx++
		if isBlankLine(line) {
			continue
		}
		cols := strings.Split(line, "\t")
		if allCellsEmpty(cols) {
			continue
		}
		header = cols
		break
	}
	if len(header) == 0 {
		return nil, errors.New("reading IAB TSV: missing header row")
	}

	// Keep original column indices so preHeaderExtCols stay aligned even when
	// column 0 is an empty leading placeholder column.
	startCol := 0
	if cleanCell(header[0]) == "" {
		startCol = 1
	}

	wantID := strings.ToLower(optionString(manifest, "id_col", "Unique ID"))
	wantParent := strings.ToLower(strings.TrimSpace(manifest.Options["parent_col"]))
	wantName := strings.ToLower(optionString(manifest, "name_col", "Name"))
	wantExt := strings.ToLower(strings.TrimSpace(manifest.Options["extension_col"]))

	idCol, parentCol, nameCol, extCol := -1, -1, -1, -1
	var tierCols []tierColumn

	for i := startCol; i < len(header); i++ {
		h := strings.ToLower(collapseWhitespace(header[i]))
		if h == "" {
			if extCol == -1 && preHeaderExtCols[i] {
				extCol = i
			}
			continue
		}
		if idCol == -1 && h == wantID {
			idCol = i
			continue
		}
		if parentCol == -1 {
			if wantParent != "" {
				if h == wantParent {
					parentCol = i
					continue
				}
			} else if h == "parent" || h == "parent id" {
				parentCol = i
				continue
			}
		}
		if nameCol == -1 && h == wantName {
			nameCol = i
			continue
		}
		if m := tierColRe.FindStringSubmatch(h); m != nil {
			lvl, _ := strconv.Atoi(m[1])
			tierCols = append(tierCols, tierColumn{level: lvl, index: i})
			continue
		}
		if extCol == -1 {
			trimmedStar := strings.TrimLeft(h, "* ")
			if wantExt != "" {
				if h == wantExt || trimmedStar == wantExt {
					extCol = i
					continue
				}
			} else if trimmedStar == "extension" || trimmedStar == "extension notes" {
				extCol = i
				continue
			}
		}
	}
	if extCol == -1 && len(preHeaderExtCols) > 0 {
		for i := range preHeaderExtCols {
			if extCol == -1 || i < extCol {
				extCol = i
			}
		}
	}
	if idCol == -1 {
		return nil, fmt.Errorf("IAB TSV missing ID column %q", optionString(manifest, "id_col", "Unique ID"))
	}
	sort.Slice(tierCols, func(i, j int) bool { return tierCols[i].level < tierCols[j].level })

	cell := func(cols []string, idx int) string {
		if idx < 0 || idx >= len(cols) {
			return ""
		}
		return collapseWhitespace(cols[idx])
	}

	dropSelfParent := optionBool(manifest, "drop_self_parent")
	sensitiveRoot := strings.TrimSpace(manifest.Options["sensitive_root"])
	now := opts.timestamp()
	res := &LoadResult{}

	for ; lineIdx < len(lines); lineIdx++ {
		line := lines[lineIdx]
		if isBlankLine(line) {
			continue
		}
		cols := strings.Split(line, "\t")
		if allCellsEmpty(cols) {
			continue
		}

		conceptID := cell(cols, idCol)
		if conceptID == "" {
			res.Warnings = append(res.Warnings, fmt.Sprintf("line %d: skipping row with empty ID", lineIdx+1))
			res.Skipped++
			continue
		}
		parentID := cell(cols, parentCol)
		nameVal := cell(cols, nameCol)

		deepestTier := ""
		for _, tc := range tierCols {
			if v := cell(cols, tc.index); v != "" {
				deepestTier = v
			}
		}

		prefLabel := nameVal
		var altLabels []string
		if prefLabel != "" {
			if deepestTier != "" && deepestTier != prefLabel {
				altLabels = appendUnique(altLabels, deepestTier)
			}
		} else {
			prefLabel = deepestTier
		}

		var broader []string
		if parentID != "" {
			if parentID == conceptID {
				if dropSelfParent {
					res.Warnings = append(res.Warnings, fmt.Sprintf("concept %q references itself as parent; dropping self-parent", conceptID))
				} else {
					broader = []string{parentID}
				}
			} else {
				broader = []string{parentID}
			}
		}

		var flags []string
		attrs := make(map[string]any)
		if extVal := cell(cols, extCol); extVal != "" {
			if strings.EqualFold(extVal, "SCD") {
				flags = appendUnique(flags, "SCD")
			} else {
				attrs["extension_notes"] = extVal
			}
		}
		attrJSON, err := marshalAttributes(attrs)
		if err != nil {
			return nil, fmt.Errorf("concept %q: %w", conceptID, err)
		}

		res.Concepts = append(res.Concepts, Concept{
			Scheme:        manifest.Scheme,
			SchemeVersion: manifest.Version,
			ConceptID:     conceptID,
			PrefLabel:     prefLabel,
			AltLabels:     altLabels,
			Broader:       broader,
			Status:        StatusActive,
			Flags:         flags,
			Attributes:    attrJSON,
			LoadedAt:      now,
		})
	}

	buildLabelPaths(res.Concepts)

	if sensitiveRoot != "" {
		tagDescendants(res.Concepts, sensitiveRoot, "is_sensitive_topic")
	}

	return res, nil
}

func tagDescendants(concepts []Concept, rootID, flag string) {
	parentOf := make(map[string]string, len(concepts))
	for _, c := range concepts {
		if len(c.Broader) > 0 {
			if _, exists := parentOf[c.ConceptID]; !exists {
				parentOf[c.ConceptID] = c.Broader[0]
			}
		}
	}
	isUnderRoot := func(id string) bool {
		visited := make(map[string]bool)
		cur := id
		for cur != "" && !visited[cur] {
			if cur == rootID {
				return true
			}
			visited[cur] = true
			cur = parentOf[cur]
		}
		return false
	}
	for i := range concepts {
		if isUnderRoot(concepts[i].ConceptID) {
			concepts[i].Flags = appendUnique(concepts[i].Flags, flag)
		}
	}
}
