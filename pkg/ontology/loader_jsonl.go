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
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
)

type rawJSONLConcept struct {
	Scheme         string          `json:"scheme"`
	SchemeVersion  string          `json:"scheme_version"`
	ConceptID      string          `json:"concept_id"`
	PrefLabel      string          `json:"pref_label"`
	AltLabels      []string        `json:"alt_labels"`
	Definition     string          `json:"definition"`
	Broader        []string        `json:"broader"`
	Path           []string        `json:"path"`
	Depth          int             `json:"depth"`
	Status         string          `json:"status"`
	ReplacedBy     string          `json:"replaced_by"`
	Flags          []string        `json:"flags"`
	Attributes     json.RawMessage `json:"attributes"`
	Embedding      []float64       `json:"embedding"`
	EmbeddingModel string          `json:"embedding_model"`
	LoadedAt       *time.Time      `json:"loaded_at"`
}

func loadJSONL(manifest SchemeManifest, r io.Reader, opts LoadOptions) (*LoadResult, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("reading JSONL: %w", err)
	}
	scanner := bufio.NewScanner(bytes.NewReader(stripBOM(raw)))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	now := opts.timestamp()
	res := &LoadResult{}
	lineNum := 0

	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "#") {
			continue
		}
		var rc rawJSONLConcept
		if err := json.Unmarshal([]byte(line), &rc); err != nil {
			return nil, fmt.Errorf("JSONL line %d: %w", lineNum, err)
		}
		attrs, err := parseRawAttributes(rc.Attributes)
		if err != nil {
			return nil, fmt.Errorf("JSONL line %d attributes: %w", lineNum, err)
		}

		scheme := strings.TrimSpace(rc.Scheme)
		if scheme == "" {
			scheme = manifest.Scheme
		}
		version := strings.TrimSpace(rc.SchemeVersion)
		if version == "" {
			version = manifest.Version
		}
		status := strings.TrimSpace(rc.Status)
		if status == "" {
			status = StatusActive
		}
		depth := rc.Depth
		if depth == 0 {
			if len(rc.Path) > 0 {
				depth = len(rc.Path)
			} else {
				depth = 1
			}
		}
		loadedAt := now
		if rc.LoadedAt != nil && !rc.LoadedAt.IsZero() {
			loadedAt = rc.LoadedAt.UTC()
		}

		res.Concepts = append(res.Concepts, Concept{
			Scheme:         scheme,
			SchemeVersion:  version,
			ConceptID:      strings.TrimSpace(rc.ConceptID),
			PrefLabel:      cleanCell(rc.PrefLabel),
			AltLabels:      rc.AltLabels,
			Definition:     cleanCell(rc.Definition),
			Broader:        rc.Broader,
			Path:           rc.Path,
			Depth:          depth,
			Status:         status,
			ReplacedBy:     strings.TrimSpace(rc.ReplacedBy),
			Flags:          rc.Flags,
			Attributes:     attrs,
			Embedding:      rc.Embedding,
			EmbeddingModel: strings.TrimSpace(rc.EmbeddingModel),
			LoadedAt:       loadedAt,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scanning JSONL: %w", err)
	}
	return res, nil
}

func parseRawAttributes(raw json.RawMessage) (bigquery.NullJSON, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return bigquery.NullJSON{}, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return bigquery.NullJSON{}, err
		}
		if strings.TrimSpace(s) == "" {
			return bigquery.NullJSON{}, nil
		}
		if !json.Valid([]byte(s)) {
			return bigquery.NullJSON{}, fmt.Errorf("string value is not valid JSON")
		}
		return bigquery.NullJSON{JSONVal: s, Valid: true}, nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err != nil {
		return bigquery.NullJSON{}, err
	}
	return bigquery.NullJSON{JSONVal: buf.String(), Valid: true}, nil
}
