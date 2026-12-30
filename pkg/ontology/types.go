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

// Package ontology defines the config-driven controlled-vocabulary registry,
// format loaders, schema models, and fail-closed validators for grounding.
package ontology

import (
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
)

// Supported concept lifecycle statuses stored in ontology.concepts.status.
const (
	StatusActive     = "active"
	StatusDeprecated = "deprecated"
	StatusReview     = "review"
)

// Supported SKOS mapping relations stored in ontology.mappings.relation.
const (
	RelationExactMatch  = "exactMatch"
	RelationCloseMatch  = "closeMatch"
	RelationBroadMatch  = "broadMatch"
	RelationNarrowMatch = "narrowMatch"
)

// Supported loader identifiers referenced by SchemeManifest.Loader.
const (
	LoaderSKOSJSONLD      = "skos_jsonld"
	LoaderEBUXML          = "ebu_xml"
	LoaderMovieLabsOMCCSV = "movielabs_omc_csv"
	LoaderIABTSV          = "iab_tsv"
	LoaderJSONL           = "jsonl"
	LoaderCTVMappingTSV   = "ctv_mapping_tsv"
)

// Concept represents one row in ontology.concepts (and ontology_restricted.concepts).
//
// Attributes uses bigquery.NullJSON because cloud.google.com/go/bigquery v1.86.4
// does not allow the ",json" struct tag on plain string fields: NullJSON infers
// BigQuery's nullable JSON column type directly and serializes unset values as
// NULL via StructSaver.
type Concept struct {
	Scheme         string            `json:"scheme" bigquery:"scheme"`
	SchemeVersion  string            `json:"scheme_version" bigquery:"scheme_version"`
	ConceptID      string            `json:"concept_id" bigquery:"concept_id"`
	PrefLabel      string            `json:"pref_label" bigquery:"pref_label"`
	AltLabels      []string          `json:"alt_labels,omitempty" bigquery:"alt_labels"`
	Definition     string            `json:"definition,omitempty" bigquery:"definition"`
	Broader        []string          `json:"broader,omitempty" bigquery:"broader"`
	Path           []string          `json:"path,omitempty" bigquery:"path"`
	Depth          int               `json:"depth" bigquery:"depth"`
	Status         string            `json:"status" bigquery:"status"`
	ReplacedBy     string            `json:"replaced_by,omitempty" bigquery:"replaced_by"`
	Flags          []string          `json:"flags,omitempty" bigquery:"flags"`
	Attributes     bigquery.NullJSON `json:"attributes,omitempty" bigquery:"attributes"`
	Embedding      []float64         `json:"embedding,omitempty" bigquery:"embedding"`
	EmbeddingModel string            `json:"embedding_model,omitempty" bigquery:"embedding_model"`
	LoadedAt       time.Time         `json:"loaded_at,omitempty" bigquery:"loaded_at"`
}

// Mapping represents one directed crosswalk row in ontology.mappings.
type Mapping struct {
	FromScheme  string `json:"from_scheme" bigquery:"from_scheme"`
	FromVersion string `json:"from_version" bigquery:"from_version"`
	FromID      string `json:"from_id" bigquery:"from_id"`
	Relation    string `json:"relation" bigquery:"relation"`
	ToScheme    string `json:"to_scheme" bigquery:"to_scheme"`
	ToVersion   string `json:"to_version,omitempty" bigquery:"to_version"`
	ToID        string `json:"to_id" bigquery:"to_id"`
	Provenance  string `json:"provenance,omitempty" bigquery:"provenance"`
	ApprovedBy  string `json:"approved_by,omitempty" bigquery:"approved_by"`
}

// ManifestRecord records an audit row in ontology.manifests whenever a scheme
// version is loaded.
type ManifestRecord struct {
	Scheme          string    `json:"scheme" bigquery:"scheme"`
	SchemeVersion   string    `json:"scheme_version" bigquery:"scheme_version"`
	Tier            int       `json:"tier" bigquery:"tier"`
	Loader          string    `json:"loader" bigquery:"loader"`
	Publisher       string    `json:"publisher,omitempty" bigquery:"publisher"`
	SourceURL       string    `json:"source_url,omitempty" bigquery:"source_url"`
	SourcePath      string    `json:"source_path,omitempty" bigquery:"source_path"`
	License         string    `json:"license,omitempty" bigquery:"license"`
	Redistributable bool      `json:"redistributable" bigquery:"redistributable"`
	SHA256          string    `json:"sha256" bigquery:"sha256"`
	ConceptCount    int       `json:"concept_count" bigquery:"concept_count"`
	ActiveCount     int       `json:"active_count" bigquery:"active_count"`
	MappingCount    int       `json:"mapping_count" bigquery:"mapping_count"`
	SkippedCount    int       `json:"skipped_count" bigquery:"skipped_count"`
	WarningCount    int       `json:"warning_count" bigquery:"warning_count"`
	EmbeddingModel  string    `json:"embedding_model,omitempty" bigquery:"embedding_model"`
	LoadedAt        time.Time `json:"loaded_at" bigquery:"loaded_at"`
}

// AssetProfile records the routed ontology profile for one media asset in
// media_ds.asset_profile.
type AssetProfile struct {
	MediaID        string            `json:"media_id" bigquery:"media_id"`
	ProfileID      string            `json:"profile_id" bigquery:"profile_id"`
	ProfileVersion string            `json:"profile_version,omitempty" bigquery:"profile_version"`
	Method         string            `json:"method,omitempty" bigquery:"method"`
	Confidence     float64           `json:"confidence,omitempty" bigquery:"confidence"`
	Evidence       bigquery.NullJSON `json:"evidence,omitempty" bigquery:"evidence"`
	Candidates     bigquery.NullJSON `json:"candidates,omitempty" bigquery:"candidates"`
	OverriddenBy   string            `json:"overridden_by,omitempty" bigquery:"overridden_by"`
	RunID          string            `json:"run_id,omitempty" bigquery:"run_id"`
	CreatedAt      time.Time         `json:"created_at" bigquery:"created_at"`
}

// SegmentConcept records one grounded concept assertion for a media segment in
// media_ds.segment_concepts.
type SegmentConcept struct {
	MediaID        string            `json:"media_id" bigquery:"media_id"`
	SequenceNumber int               `json:"sequence_number" bigquery:"sequence_number"`
	ProfileID      string            `json:"profile_id,omitempty" bigquery:"profile_id"`
	Axis           string            `json:"axis" bigquery:"axis"`
	Scheme         string            `json:"scheme" bigquery:"scheme"`
	SchemeVersion  string            `json:"scheme_version" bigquery:"scheme_version"`
	ConceptID      string            `json:"concept_id" bigquery:"concept_id"`
	StartTC        string            `json:"start_tc,omitempty" bigquery:"start_tc"`
	EndTC          string            `json:"end_tc,omitempty" bigquery:"end_tc"`
	Confidence     float64           `json:"confidence,omitempty" bigquery:"confidence"`
	Evidence       bigquery.NullJSON `json:"evidence,omitempty" bigquery:"evidence"`
	Method         string            `json:"method,omitempty" bigquery:"method"`
	Model          string            `json:"model,omitempty" bigquery:"model"`
	PromptHash     string            `json:"prompt_hash,omitempty" bigquery:"prompt_hash"`
	SchemaHash     string            `json:"schema_hash,omitempty" bigquery:"schema_hash"`
	RunID          string            `json:"run_id,omitempty" bigquery:"run_id"`
	CreatedAt      time.Time         `json:"created_at" bigquery:"created_at"`
}

// GroundingReject records a fail-closed validation rejection in
// media_ds.grounding_rejects.
type GroundingReject struct {
	MediaID        string            `json:"media_id" bigquery:"media_id"`
	SequenceNumber int               `json:"sequence_number,omitempty" bigquery:"sequence_number"`
	Axis           string            `json:"axis,omitempty" bigquery:"axis"`
	Reason         string            `json:"reason" bigquery:"reason"`
	Payload        bigquery.NullJSON `json:"payload,omitempty" bigquery:"payload"`
	RunID          string            `json:"run_id,omitempty" bigquery:"run_id"`
	CreatedAt      time.Time         `json:"created_at" bigquery:"created_at"`
}

// SchemeManifest configures how a controlled vocabulary is loaded, validated,
// and classified by licensing tier (1 = public/standard, 2 = restricted).
type SchemeManifest struct {
	Scheme          string            `toml:"scheme" json:"scheme"`
	Version         string            `toml:"version" json:"version"`
	Tier            int               `toml:"tier" json:"tier"`
	Loader          string            `toml:"loader" json:"loader"`
	Publisher       string            `toml:"publisher" json:"publisher"`
	SourceURL       string            `toml:"source_url" json:"source_url"`
	License         string            `toml:"license" json:"license"`
	Redistributable bool              `toml:"redistributable" json:"redistributable"`
	DefaultSource   string            `toml:"default_source" json:"default_source"`
	IDPattern       string            `toml:"id_pattern" json:"id_pattern"`
	SHA256          string            `toml:"sha256" json:"sha256"`
	SkipRows        int               `toml:"skip_rows" json:"skip_rows"`
	Options         map[string]string `toml:"options" json:"options"`
}

// Key returns the canonical "scheme@version" identifier for the manifest.
func (m SchemeManifest) Key() string {
	if m.Version == "" {
		return m.Scheme
	}
	return m.Scheme + "@" + m.Version
}

// MappingFromScheme returns the from_scheme written to ontology.mappings for
// this manifest (Options["from_scheme"] when set, otherwise Scheme).
func (m SchemeManifest) MappingFromScheme() string {
	if v := strings.TrimSpace(m.Options["from_scheme"]); v != "" {
		return v
	}
	return m.Scheme
}

// LoadResult holds the parsed concepts, mappings, non-fatal warnings, and count
// of intentionally skipped entries returned by a loader.
type LoadResult struct {
	Concepts        []Concept `json:"concepts"`
	Mappings        []Mapping `json:"mappings"`
	Warnings        []string  `json:"warnings,omitempty"`
	Skipped         int       `json:"skipped"`
	DetectedVersion string    `json:"detected_version,omitempty"`
}

// LoadOptions adjusts loader behavior per invocation.
type LoadOptions struct {
	// IncludeRetired overrides the manifest's include_retired option when true.
	IncludeRetired bool
	// Now sets LoadedAt on emitted concepts. Zero defaults to time.Now().UTC().
	Now time.Time
}

func (o LoadOptions) timestamp() time.Time {
	if !o.Now.IsZero() {
		return o.Now.UTC()
	}
	return time.Now().UTC()
}

func (o LoadOptions) includeRetired(m SchemeManifest) bool {
	if o.IncludeRetired {
		return true
	}
	return optionBool(m, "include_retired")
}
