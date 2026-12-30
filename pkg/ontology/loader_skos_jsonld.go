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
	"io"
	"regexp"
	"strings"
)

var wikidataURLRe = regexp.MustCompile(`(?i)^https?://(?:www\.)?wikidata\.org/(?:entity|wiki)/(Q[0-9]+)/?$`)

type stringOrSlice []string

func (s *stringOrSlice) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = nil
		return nil
	}
	if trimmed[0] == '[' {
		var list []string
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return err
		}
		*s = list
		return nil
	}
	var single string
	if err := json.Unmarshal(trimmed, &single); err != nil {
		return err
	}
	if single != "" {
		*s = []string{single}
	}
	return nil
}

type ikosEnvelope struct {
	URI             string        `json:"uri"`
	PrefSchemeAlias string        `json:"prefSchemeAlias"`
	DateReleased    string        `json:"dateReleased"`
	HasTopConcept   stringOrSlice `json:"hasTopConcept"`
	ConceptSet      []ikosConcept `json:"conceptSet"`
}

type ikosConcept struct {
	URI        string                     `json:"uri"`
	QCode      string                     `json:"qcode"`
	PrefLabel  map[string]string          `json:"prefLabel"`
	AltLabel   map[string]stringOrSlice   `json:"altLabel"`
	Definition map[string]string          `json:"definition"`
	Broader    stringOrSlice              `json:"broader"`
	Narrower   stringOrSlice              `json:"narrower"`
	ExactMatch stringOrSlice              `json:"exactMatch"`
	HasFacet   stringOrSlice              `json:"hasFacet"`
	Retired    string                     `json:"retired"`
	ChangeNote map[string]json.RawMessage `json:"changeNote"`
}

func loadSKOSJSONLD(manifest SchemeManifest, r io.Reader, opts LoadOptions) (*LoadResult, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("reading SKOS JSON-LD: %w", err)
	}
	var env ikosEnvelope
	if err := json.Unmarshal(stripBOM(raw), &env); err != nil {
		return nil, fmt.Errorf("parsing SKOS JSON-LD: %w", err)
	}

	res := &LoadResult{}
	version := strings.TrimSpace(manifest.Version)
	fileDate := ""
	if d := strings.TrimSpace(env.DateReleased); len(d) >= 10 {
		fileDate = d[:10]
	}
	if fileDate != "" {
		if version != "" && fileDate != version {
			res.Warnings = append(res.Warnings, fmt.Sprintf("SKOS JSON-LD dateReleased %q differs from catalog version %q; stamping rows with %q", fileDate, version, fileDate))
		}
		version = fileDate
		res.DetectedVersion = fileDate
	}
	baseURI := normalizeSchemeBaseURI(env.URI)
	alias := strings.TrimSpace(env.PrefSchemeAlias)
	if alias == "" {
		alias = strings.TrimSpace(manifest.Options["pref_scheme_alias"])
	}

	uriToID := make(map[string]string, len(env.ConceptSet)*2)
	for _, rc := range env.ConceptSet {
		id := resolveIKOSID(rc, baseURI, alias)
		if id == "" {
			continue
		}
		if u := strings.TrimSpace(rc.URI); u != "" {
			uriToID[u] = id
			uriToID[swapHTTPHTTPS(u)] = id
		}
	}

	normalizeRef := func(ref string) string {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return ""
		}
		if id, ok := uriToID[ref]; ok {
			return id
		}
		if baseURI != "" {
			norm := strings.TrimPrefix(ref, baseURI)
			if norm == ref {
				norm = strings.TrimPrefix(swapHTTPHTTPS(ref), baseURI)
			}
			if norm != ref && norm != "" {
				if alias != "" {
					return alias + ":" + norm
				}
				return norm
			}
		}
		return ref
	}

	includeRetired := opts.includeRetired(manifest)
	extractWikidata := optionBool(manifest, "extract_wikidata_mappings")
	now := opts.timestamp()
	fromScheme := manifest.MappingFromScheme()

	for _, rc := range env.ConceptSet {
		retiredAt := strings.TrimSpace(rc.Retired)
		isRetired := retiredAt != ""
		if isRetired && !includeRetired {
			res.Skipped++
			continue
		}

		id := resolveIKOSID(rc, baseURI, alias)
		prefLabel, chosenLang := pickPreferredLang(rc.PrefLabel)
		var altLabels []string
		if chosenLang == "en-US" {
			if gb := cleanCell(rc.PrefLabel["en-GB"]); gb != "" && gb != prefLabel {
				altLabels = appendUnique(altLabels, gb)
			}
		} else if chosenLang == "en-GB" {
			if us := cleanCell(rc.PrefLabel["en-US"]); us != "" && us != prefLabel {
				altLabels = appendUnique(altLabels, us)
			}
		}
		for _, lang := range sortedKeys(rc.AltLabel) {
			if lang == "en" || strings.HasPrefix(strings.ToLower(lang), "en-") {
				for _, v := range rc.AltLabel[lang] {
					if cv := cleanCell(v); cv != "" && cv != prefLabel {
						altLabels = appendUnique(altLabels, cv)
					}
				}
			}
		}

		def, _ := pickPreferredLang(rc.Definition)

		var broader []string
		for _, b := range rc.Broader {
			if nid := normalizeRef(b); nid != "" {
				broader = appendUnique(broader, nid)
			}
		}

		var flags []string
		attrs := make(map[string]any)
		if u := strings.TrimSpace(rc.URI); u != "" {
			attrs["uri"] = u
		}
		if isRetired {
			attrs["retired"] = retiredAt
		}
		if len(rc.HasFacet) > 0 {
			var facets []string
			for _, f := range rc.HasFacet {
				if cf := strings.TrimSpace(f); cf != "" {
					facets = appendUnique(facets, cf)
				}
			}
			if len(facets) > 0 {
				flags = appendUnique(flags, "has_facet")
				attrs["has_facet"] = facets
			}
		}
		if len(rc.Narrower) > 0 {
			var narrower []string
			for _, n := range rc.Narrower {
				if nid := normalizeRef(n); nid != "" {
					narrower = appendUnique(narrower, nid)
				}
			}
			if len(narrower) > 0 {
				attrs["narrower"] = narrower
			}
		}
		attrJSON, err := marshalAttributes(attrs)
		if err != nil {
			return nil, fmt.Errorf("concept %q: %w", id, err)
		}

		status := StatusActive
		if isRetired {
			status = StatusDeprecated
		}

		res.Concepts = append(res.Concepts, Concept{
			Scheme:        manifest.Scheme,
			SchemeVersion: version,
			ConceptID:     id,
			PrefLabel:     prefLabel,
			AltLabels:     altLabels,
			Definition:    def,
			Broader:       broader,
			Status:        status,
			Flags:         flags,
			Attributes:    attrJSON,
			LoadedAt:      now,
		})

		if extractWikidata && id != "" {
			seenQ := make(map[string]struct{})
			for _, em := range rc.ExactMatch {
				m := wikidataURLRe.FindStringSubmatch(strings.TrimSpace(em))
				if m == nil {
					continue
				}
				qid := strings.ToUpper(m[1])
				if _, dup := seenQ[qid]; dup {
					continue
				}
				seenQ[qid] = struct{}{}
				res.Mappings = append(res.Mappings, Mapping{
					FromScheme:  fromScheme,
					FromVersion: version,
					FromID:      id,
					Relation:    RelationExactMatch,
					ToScheme:    "wikidata",
					ToVersion:   "unversioned",
					ToID:        qid,
					Provenance:  "official",
				})
			}
		}
	}

	buildLabelPaths(res.Concepts)
	return res, nil
}

func resolveIKOSID(rc ikosConcept, baseURI, alias string) string {
	if q := strings.TrimSpace(rc.QCode); q != "" {
		return q
	}
	u := strings.TrimSpace(rc.URI)
	if u == "" {
		return ""
	}
	if baseURI != "" {
		if trimmed := strings.TrimPrefix(u, baseURI); trimmed != u && trimmed != "" {
			if alias != "" {
				return alias + ":" + trimmed
			}
			return trimmed
		}
	}
	u = strings.TrimRight(u, "/")
	if idx := strings.LastIndexAny(u, "/#"); idx >= 0 && idx+1 < len(u) {
		return u[idx+1:]
	}
	return u
}

func normalizeSchemeBaseURI(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return ""
	}
	if !strings.HasSuffix(u, "/") && !strings.HasSuffix(u, "#") {
		u += "/"
	}
	return u
}

func swapHTTPHTTPS(u string) string {
	if strings.HasPrefix(u, "https://") {
		return "http://" + strings.TrimPrefix(u, "https://")
	}
	if strings.HasPrefix(u, "http://") {
		return "https://" + strings.TrimPrefix(u, "http://")
	}
	return u
}

// pickPreferredLang chooses en-US, then en-GB, then the first sorted en* tag,
// then the first sorted non-empty language value.
func pickPreferredLang(m map[string]string) (string, string) {
	if len(m) == 0 {
		return "", ""
	}
	if v := cleanCell(m["en-US"]); v != "" {
		return v, "en-US"
	}
	if v := cleanCell(m["en-GB"]); v != "" {
		return v, "en-GB"
	}
	keys := sortedKeys(m)
	for _, k := range keys {
		lk := strings.ToLower(k)
		if lk == "en" || strings.HasPrefix(lk, "en-") {
			if v := cleanCell(m[k]); v != "" {
				return v, k
			}
		}
	}
	for _, k := range keys {
		if v := cleanCell(m[k]); v != "" {
			return v, k
		}
	}
	return "", ""
}
