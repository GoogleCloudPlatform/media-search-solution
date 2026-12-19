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
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

type langText struct {
	lang string
	text string
}

type ebuTermNode struct {
	termID          string
	names           []langText
	definitions     []langText
	keywords        []string
	validityFlag    string
	hasValidityFlag bool
	deprecatedDates []string
	children        []*ebuTermNode
}

func loadEBUXML(manifest SchemeManifest, r io.Reader, opts LoadOptions) (*LoadResult, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("reading EBU XML: %w", err)
	}
	dec := xml.NewDecoder(bytes.NewReader(stripBOM(raw)))

	var (
		rootVersion string
		roots       []*ebuTermNode
		sawRoot     bool
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parsing EBU XML: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if strings.EqualFold(se.Name.Local, "ClassificationScheme") {
			sawRoot = true
			for _, a := range se.Attr {
				if strings.EqualFold(a.Name.Local, "versionDate") {
					rootVersion = strings.TrimSpace(a.Value)
				}
			}
			roots, err = decodeEBUChildren(dec)
			if err != nil {
				return nil, err
			}
			break
		}
	}
	if !sawRoot {
		return nil, errors.New("parsing EBU XML: missing ClassificationScheme root element")
	}

	version := strings.TrimSpace(manifest.Version)
	if version == "" {
		version = rootVersion
	}
	now := opts.timestamp()
	skipDeprecated := optionBool(manifest, "skip_deprecated")

	res := &LoadResult{}
	seen := make(map[string]int)

	var walk func(node *ebuTermNode, parentID string, parentPath []string) error
	walk = func(node *ebuTermNode, parentID string, parentPath []string) error {
		prefLabel := pickXMLLangText(node.names)
		def := pickXMLLangText(node.definitions)

		var altLabels []string
		for _, kw := range node.keywords {
			if kw != "" && kw != prefLabel {
				altLabels = appendUnique(altLabels, kw)
			}
		}

		// Missing ValidityFlag defaults to active unless a non-empty
		// DeprecatedVersionDate is present.
		isDeprecated := (node.hasValidityFlag && node.validityFlag == "0") || len(node.deprecatedDates) > 0
		status := StatusActive
		if isDeprecated {
			status = StatusDeprecated
		}

		var flags []string
		attrs := make(map[string]any)
		if node.hasValidityFlag && node.validityFlag == "1" && len(node.deprecatedDates) > 0 {
			flags = appendUnique(flags, "conflicting_deprecation")
			attrs["validity_flag"] = node.validityFlag
			attrs["deprecated_version_dates"] = node.deprecatedDates
		} else if len(node.deprecatedDates) > 0 {
			attrs["deprecated_version_dates"] = node.deprecatedDates
		}
		attrJSON, err := marshalAttributes(attrs)
		if err != nil {
			return fmt.Errorf("term %q: %w", node.termID, err)
		}

		path := make([]string, 0, len(parentPath)+1)
		path = append(path, parentPath...)
		if prefLabel != "" {
			path = append(path, prefLabel)
		}
		var broader []string
		if parentID != "" {
			broader = []string{parentID}
		}

		concept := Concept{
			Scheme:        manifest.Scheme,
			SchemeVersion: version,
			ConceptID:     node.termID,
			PrefLabel:     prefLabel,
			AltLabels:     altLabels,
			Definition:    def,
			Broader:       broader,
			Path:          path,
			Tier:          len(path),
			Status:        status,
			Flags:         flags,
			Attributes:    attrJSON,
			LoadedAt:      now,
		}

		if idx, dup := seen[node.termID]; dup && node.termID != "" {
			existing := res.Concepts[idx]
			if existing.Status == StatusDeprecated && concept.Status == StatusActive {
				res.Warnings = append(res.Warnings, fmt.Sprintf("duplicate termID %q: kept active %q over deprecated %q", node.termID, concept.PrefLabel, existing.PrefLabel))
				res.Concepts[idx] = concept
			} else if existing.Status == StatusActive && concept.Status == StatusDeprecated {
				res.Warnings = append(res.Warnings, fmt.Sprintf("duplicate termID %q: kept active %q over deprecated %q", node.termID, existing.PrefLabel, concept.PrefLabel))
			} else {
				res.Warnings = append(res.Warnings, fmt.Sprintf("duplicate termID %q with status %q: kept %q, skipped %q", node.termID, existing.Status, existing.PrefLabel, concept.PrefLabel))
			}
			res.Skipped++
		} else {
			if node.termID != "" {
				seen[node.termID] = len(res.Concepts)
			}
			res.Concepts = append(res.Concepts, concept)
		}

		for _, child := range node.children {
			if err := walk(child, node.termID, path); err != nil {
				return err
			}
		}
		return nil
	}

	for _, root := range roots {
		if err := walk(root, "", nil); err != nil {
			return nil, err
		}
	}

	if skipDeprecated {
		filtered := res.Concepts[:0]
		for _, c := range res.Concepts {
			if c.Status == StatusDeprecated {
				res.Skipped++
				continue
			}
			filtered = append(filtered, c)
		}
		res.Concepts = filtered
	}

	return res, nil
}

func decodeEBUChildren(dec *xml.Decoder) ([]*ebuTermNode, error) {
	var terms []*ebuTermNode
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("parsing EBU ClassificationScheme: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if strings.EqualFold(t.Name.Local, "Term") {
				node, err := decodeEBUTerm(dec, t)
				if err != nil {
					return nil, err
				}
				terms = append(terms, node)
			} else {
				if err := dec.Skip(); err != nil {
					return nil, err
				}
			}
		case xml.EndElement:
			return terms, nil
		}
	}
}

func decodeEBUTerm(dec *xml.Decoder, start xml.StartElement) (*ebuTermNode, error) {
	node := &ebuTermNode{}
	for _, a := range start.Attr {
		if strings.EqualFold(a.Name.Local, "termID") {
			node.termID = strings.TrimSpace(a.Value)
		}
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("parsing EBU Term %q: %w", node.termID, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch strings.ToLower(t.Name.Local) {
			case "term":
				child, err := decodeEBUTerm(dec, t)
				if err != nil {
					return nil, err
				}
				node.children = append(node.children, child)
			case "name":
				txt, err := readElementText(dec)
				if err != nil {
					return nil, err
				}
				if txt != "" {
					node.names = append(node.names, langText{lang: xmlLangAttr(t.Attr), text: txt})
				}
			case "definition":
				txt, err := readElementText(dec)
				if err != nil {
					return nil, err
				}
				if txt != "" {
					node.definitions = append(node.definitions, langText{lang: xmlLangAttr(t.Attr), text: txt})
				}
			case "keyword":
				txt, err := readElementText(dec)
				if err != nil {
					return nil, err
				}
				if txt != "" {
					node.keywords = append(node.keywords, txt)
				}
			case "validityflag":
				txt, err := readElementText(dec)
				if err != nil {
					return nil, err
				}
				if txt != "" {
					node.validityFlag = txt
					node.hasValidityFlag = true
				}
			case "deprecatedversiondate":
				txt, err := readElementText(dec)
				if err != nil {
					return nil, err
				}
				if txt != "" {
					node.deprecatedDates = append(node.deprecatedDates, txt)
				}
			default:
				// Covers ChangeComment / changeComment (mixed case) and auxiliary tags.
				if err := dec.Skip(); err != nil {
					return nil, err
				}
			}
		case xml.EndElement:
			return node, nil
		}
	}
}

func readElementText(dec *xml.Decoder) (string, error) {
	var buf strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			buf.Write(t)
		}
	}
	return collapseWhitespace(buf.String()), nil
}

func xmlLangAttr(attrs []xml.Attr) string {
	for _, a := range attrs {
		if a.Name.Local == "lang" && (a.Name.Space == "" || a.Name.Space == "xml" || a.Name.Space == "http://www.w3.org/XML/1998/namespace") {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

func pickXMLLangText(items []langText) string {
	for _, it := range items {
		l := strings.ToLower(it.lang)
		if (l == "en" || strings.HasPrefix(l, "en-")) && it.text != "" {
			return it.text
		}
	}
	for _, it := range items {
		if it.lang == "" && it.text != "" {
			return it.text
		}
	}
	for _, it := range items {
		if it.text != "" {
			return it.text
		}
	}
	return ""
}
