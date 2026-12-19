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
	"strings"
)

func loadCTVMappingTSV(manifest SchemeManifest, r io.Reader, _ LoadOptions) (*LoadResult, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("reading CTV mapping TSV: %w", err)
	}
	lines := splitTSVLines(raw)
	if manifest.SkipRows < 0 {
		return nil, fmt.Errorf("invalid skip_rows %d", manifest.SkipRows)
	}

	lineIdx := min(manifest.SkipRows, len(lines))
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
		return nil, errors.New("reading CTV mapping TSV: missing header row")
	}

	wantFrom := strings.ToLower(optionString(manifest, "from_col", "CTV Genres"))
	wantToID := strings.ToLower(optionString(manifest, "to_id_col", "Content 3.1 Unique ID"))
	fromCol, toIDCol := -1, -1
	for i, h := range header {
		key := strings.ToLower(collapseWhitespace(h))
		if fromCol == -1 && key == wantFrom {
			fromCol = i
		}
		if toIDCol == -1 && key == wantToID {
			toIDCol = i
		}
	}
	if fromCol == -1 {
		return nil, fmt.Errorf("CTV mapping TSV missing source column %q", optionString(manifest, "from_col", "CTV Genres"))
	}
	if toIDCol == -1 {
		return nil, fmt.Errorf("CTV mapping TSV missing target ID column %q", optionString(manifest, "to_id_col", "Content 3.1 Unique ID"))
	}

	fromScheme := manifest.MappingFromScheme()
	toScheme := strings.TrimSpace(manifest.Options["to_scheme"])
	toVersion := strings.TrimSpace(manifest.Options["to_version"])
	altToScheme := strings.TrimSpace(manifest.Options["alt_to_scheme"])
	altToVersion := strings.TrimSpace(manifest.Options["alt_to_version"])
	altToIDs := optionSet(manifest, "alt_to_ids")
	relation := optionString(manifest, "relation", RelationCloseMatch)
	provenance := optionString(manifest, "provenance", "official")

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
		fromVal := ""
		if fromCol < len(cols) {
			fromVal = collapseWhitespace(cols[fromCol])
		}
		toID := ""
		if toIDCol < len(cols) {
			toID = collapseWhitespace(cols[toIDCol])
		}
		if fromVal == "" || toID == "" {
			res.Warnings = append(res.Warnings, fmt.Sprintf("line %d: skipping incomplete mapping row", lineIdx+1))
			res.Skipped++
			continue
		}
		targetScheme, targetVersion := toScheme, toVersion
		if altToScheme != "" && altToIDs[toID] {
			targetScheme = altToScheme
			targetVersion = altToVersion
		}
		res.Mappings = append(res.Mappings, Mapping{
			FromScheme:  fromScheme,
			FromVersion: manifest.Version,
			FromID:      slugify(fromVal),
			Relation:    relation,
			ToScheme:    targetScheme,
			ToVersion:   targetVersion,
			ToID:        toID,
			Provenance:  provenance,
		})
	}
	return res, nil
}
