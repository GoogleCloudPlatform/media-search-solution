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
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/BurntSushi/toml"
)

// Catalog is the TOML registry of available ontology scheme manifests.
type Catalog struct {
	Schemes []SchemeManifest `toml:"schemes" json:"schemes"`
}

// LoadCatalog reads and decodes a TOML ontology catalog from path.
func LoadCatalog(path string) (*Catalog, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening ontology catalog %s: %w", path, err)
	}
	defer f.Close()
	return LoadCatalogReader(f)
}

// LoadCatalogReader decodes a TOML ontology catalog from r and verifies that
// every (scheme, version) entry is unique.
func LoadCatalogReader(r io.Reader) (*Catalog, error) {
	var cat Catalog
	md, err := toml.NewDecoder(r).Decode(&cat)
	if err != nil {
		return nil, fmt.Errorf("decoding ontology catalog: %w", err)
	}
	if undec := md.Undecoded(); len(undec) > 0 {
		var keys []string
		for _, k := range undec {
			keys = append(keys, k.String())
		}
		return nil, fmt.Errorf("unknown ontology catalog keys: %s", strings.Join(keys, ", "))
	}
	seen := make(map[string]struct{}, len(cat.Schemes))
	for i, s := range cat.Schemes {
		if strings.TrimSpace(s.Scheme) == "" {
			return nil, fmt.Errorf("catalog schemes[%d]: scheme must not be empty", i)
		}
		key := s.Key()
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("duplicate catalog scheme %q", key)
		}
		seen[key] = struct{}{}
	}
	return &cat, nil
}

// Find looks up a single manifest by "scheme@version" or by bare "scheme" when
// only one version of that scheme is registered.
func (c *Catalog) Find(selector string) (SchemeManifest, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return SchemeManifest{}, fmt.Errorf("scheme selector must not be empty")
	}
	if strings.Contains(selector, "@") {
		for _, s := range c.Schemes {
			if s.Key() == selector {
				return s, nil
			}
		}
		return SchemeManifest{}, fmt.Errorf("unknown scheme %q", selector)
	}
	var matches []SchemeManifest
	for _, s := range c.Schemes {
		if s.Scheme == selector {
			matches = append(matches, s)
		}
	}
	switch len(matches) {
	case 0:
		return SchemeManifest{}, fmt.Errorf("unknown scheme %q", selector)
	case 1:
		return matches[0], nil
	default:
		keys := make([]string, len(matches))
		for i, m := range matches {
			keys[i] = m.Key()
		}
		return SchemeManifest{}, fmt.Errorf("ambiguous scheme %q; specify one of: %s", selector, strings.Join(keys, ", "))
	}
}
