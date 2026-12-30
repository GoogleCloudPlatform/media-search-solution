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
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
)

const (
	// BQStageTTL is the expiration lifetime set on temporary BigQuery staging
	// tables so a crashed process never leaves tables behind permanently.
	BQStageTTL = time.Hour

	// BQStageCleanupTimeout bounds best-effort deletion of temporary staging
	// tables after a transaction completes or fails.
	BQStageCleanupTimeout = 15 * time.Second
)

var bqIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidBQIdent reports whether s is a valid unquoted BigQuery dataset, table,
// or column identifier.
func ValidBQIdent(s string) bool {
	return bqIdentRe.MatchString(s)
}

// BQFQN returns the standard-SQL `project.dataset.table` name for a BigQuery
// table reference.
func BQFQN(client *bigquery.Client, dataset, table string) string {
	return strings.ReplaceAll(client.Dataset(dataset).Table(table).FullyQualifiedName(), ":", ".")
}

// BQDatasetLocation returns the dataset's geographic location, or "" if
// metadata cannot be read.
func BQDatasetLocation(ctx context.Context, client *bigquery.Client, dataset string) string {
	meta, err := client.Dataset(dataset).Metadata(ctx)
	if err != nil || meta == nil {
		return ""
	}
	return meta.Location
}

// CompactNullJSON compacts a valid bigquery.NullJSON value into a native JSON
// json.RawMessage suitable for BigQuery NDJSON load jobs. Unset or blank values
// return nil with a nil error.
func CompactNullJSON(v bigquery.NullJSON) (json.RawMessage, error) {
	if !v.Valid || strings.TrimSpace(v.JSONVal) == "" {
		return nil, nil
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, []byte(v.JSONVal)); err != nil {
		return nil, err
	}
	return json.RawMessage(compacted.Bytes()), nil
}

// MarshalNDJSONRows encodes rows as newline-delimited JSON.
func MarshalNDJSONRows[T any](rows []T) ([]byte, error) {
	var buf bytes.Buffer
	for i, row := range rows {
		b, err := json.Marshal(row)
		if err != nil {
			return nil, fmt.Errorf("marshaling row[%d]: %w", i, err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

type conceptNDJSONRow struct {
	Scheme         string          `json:"scheme"`
	SchemeVersion  string          `json:"scheme_version"`
	ConceptID      string          `json:"concept_id"`
	PrefLabel      string          `json:"pref_label,omitempty"`
	AltLabels      []string        `json:"alt_labels,omitempty"`
	Definition     string          `json:"definition,omitempty"`
	Broader        []string        `json:"broader,omitempty"`
	Path           []string        `json:"path,omitempty"`
	Depth          int             `json:"depth,omitempty"`
	Status         string          `json:"status,omitempty"`
	ReplacedBy     string          `json:"replaced_by,omitempty"`
	Flags          []string        `json:"flags,omitempty"`
	Attributes     json.RawMessage `json:"attributes,omitempty"`
	Embedding      []float64       `json:"embedding,omitempty"`
	EmbeddingModel string          `json:"embedding_model,omitempty"`
	LoadedAt       *time.Time      `json:"loaded_at,omitempty"`
}

// MarshalConceptsNDJSON encodes Concept rows as BigQuery NDJSON, serializing
// bigquery.NullJSON Attributes as native JSON objects rather than wrapper maps.
func MarshalConceptsNDJSON(rows []Concept) ([]byte, error) {
	var buf bytes.Buffer
	for i, c := range rows {
		attrs, err := CompactNullJSON(c.Attributes)
		if err != nil {
			return nil, fmt.Errorf("concept[%d] (%q) invalid attributes JSON: %w", i, c.ConceptID, err)
		}
		row := conceptNDJSONRow{
			Scheme:         c.Scheme,
			SchemeVersion:  c.SchemeVersion,
			ConceptID:      c.ConceptID,
			PrefLabel:      c.PrefLabel,
			AltLabels:      c.AltLabels,
			Definition:     c.Definition,
			Broader:        c.Broader,
			Path:           c.Path,
			Depth:          c.Depth,
			Status:         c.Status,
			ReplacedBy:     c.ReplacedBy,
			Flags:          c.Flags,
			Attributes:     attrs,
			Embedding:      c.Embedding,
			EmbeddingModel: c.EmbeddingModel,
		}
		if !c.LoadedAt.IsZero() {
			t := c.LoadedAt.UTC()
			row.LoadedAt = &t
		}
		b, err := json.Marshal(row)
		if err != nil {
			return nil, fmt.Errorf("marshaling concept[%d] (%q): %w", i, c.ConceptID, err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

type assetProfileNDJSONRow struct {
	MediaID        string          `json:"media_id"`
	ProfileID      string          `json:"profile_id"`
	ProfileVersion string          `json:"profile_version,omitempty"`
	Method         string          `json:"method,omitempty"`
	Confidence     float64         `json:"confidence"`
	Evidence       json.RawMessage `json:"evidence,omitempty"`
	Candidates     json.RawMessage `json:"candidates,omitempty"`
	OverriddenBy   string          `json:"overridden_by,omitempty"`
	RunID          string          `json:"run_id,omitempty"`
	CreatedAt      *time.Time      `json:"created_at,omitempty"`
}

// MarshalAssetProfilesNDJSON encodes AssetProfile rows as BigQuery NDJSON.
func MarshalAssetProfilesNDJSON(rows []AssetProfile) ([]byte, error) {
	var buf bytes.Buffer
	for i, r := range rows {
		evidence, err := CompactNullJSON(r.Evidence)
		if err != nil {
			return nil, fmt.Errorf("asset_profile[%d] (%q) invalid evidence JSON: %w", i, r.MediaID, err)
		}
		candidates, err := CompactNullJSON(r.Candidates)
		if err != nil {
			return nil, fmt.Errorf("asset_profile[%d] (%q) invalid candidates JSON: %w", i, r.MediaID, err)
		}
		row := assetProfileNDJSONRow{
			MediaID:        r.MediaID,
			ProfileID:      r.ProfileID,
			ProfileVersion: r.ProfileVersion,
			Method:         r.Method,
			Confidence:     r.Confidence,
			Evidence:       evidence,
			Candidates:     candidates,
			OverriddenBy:   r.OverriddenBy,
			RunID:          r.RunID,
		}
		if !r.CreatedAt.IsZero() {
			t := r.CreatedAt.UTC()
			row.CreatedAt = &t
		}
		b, err := json.Marshal(row)
		if err != nil {
			return nil, fmt.Errorf("marshaling asset_profile[%d] (%q): %w", i, r.MediaID, err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

type segmentConceptNDJSONRow struct {
	MediaID        string          `json:"media_id"`
	SequenceNumber int             `json:"sequence_number"`
	ProfileID      string          `json:"profile_id,omitempty"`
	Axis           string          `json:"axis"`
	Scheme         string          `json:"scheme"`
	SchemeVersion  string          `json:"scheme_version"`
	ConceptID      string          `json:"concept_id"`
	StartTC        string          `json:"start_tc,omitempty"`
	EndTC          string          `json:"end_tc,omitempty"`
	Confidence     float64         `json:"confidence"`
	Evidence       json.RawMessage `json:"evidence,omitempty"`
	Method         string          `json:"method,omitempty"`
	Model          string          `json:"model,omitempty"`
	PromptHash     string          `json:"prompt_hash,omitempty"`
	SchemaHash     string          `json:"schema_hash,omitempty"`
	RunID          string          `json:"run_id,omitempty"`
	CreatedAt      *time.Time      `json:"created_at,omitempty"`
}

// MarshalSegmentConceptsNDJSON encodes SegmentConcept rows as BigQuery NDJSON.
func MarshalSegmentConceptsNDJSON(rows []SegmentConcept) ([]byte, error) {
	var buf bytes.Buffer
	for i, r := range rows {
		evidence, err := CompactNullJSON(r.Evidence)
		if err != nil {
			return nil, fmt.Errorf("segment_concept[%d] (%s:%d:%s) invalid evidence JSON: %w", i, r.MediaID, r.SequenceNumber, r.ConceptID, err)
		}
		row := segmentConceptNDJSONRow{
			MediaID:        r.MediaID,
			SequenceNumber: r.SequenceNumber,
			ProfileID:      r.ProfileID,
			Axis:           r.Axis,
			Scheme:         r.Scheme,
			SchemeVersion:  r.SchemeVersion,
			ConceptID:      r.ConceptID,
			StartTC:        r.StartTC,
			EndTC:          r.EndTC,
			Confidence:     r.Confidence,
			Evidence:       evidence,
			Method:         r.Method,
			Model:          r.Model,
			PromptHash:     r.PromptHash,
			SchemaHash:     r.SchemaHash,
			RunID:          r.RunID,
		}
		if !r.CreatedAt.IsZero() {
			t := r.CreatedAt.UTC()
			row.CreatedAt = &t
		}
		b, err := json.Marshal(row)
		if err != nil {
			return nil, fmt.Errorf("marshaling segment_concept[%d] (%s:%d:%s): %w", i, r.MediaID, r.SequenceNumber, r.ConceptID, err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

type groundingRejectNDJSONRow struct {
	MediaID        string          `json:"media_id"`
	SequenceNumber int             `json:"sequence_number,omitempty"`
	Axis           string          `json:"axis,omitempty"`
	Reason         string          `json:"reason"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	RunID          string          `json:"run_id,omitempty"`
	CreatedAt      *time.Time      `json:"created_at,omitempty"`
}

// MarshalGroundingRejectsNDJSON encodes GroundingReject rows as BigQuery NDJSON.
func MarshalGroundingRejectsNDJSON(rows []GroundingReject) ([]byte, error) {
	var buf bytes.Buffer
	for i, r := range rows {
		payload, err := CompactNullJSON(r.Payload)
		if err != nil {
			return nil, fmt.Errorf("grounding_reject[%d] (%s:%d) invalid payload JSON: %w", i, r.MediaID, r.SequenceNumber, err)
		}
		row := groundingRejectNDJSONRow{
			MediaID:        r.MediaID,
			SequenceNumber: r.SequenceNumber,
			Axis:           r.Axis,
			Reason:         r.Reason,
			Payload:        payload,
			RunID:          r.RunID,
		}
		if !r.CreatedAt.IsZero() {
			t := r.CreatedAt.UTC()
			row.CreatedAt = &t
		}
		b, err := json.Marshal(row)
		if err != nil {
			return nil, fmt.Errorf("marshaling grounding_reject[%d] (%s:%d): %w", i, r.MediaID, r.SequenceNumber, err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// StagedTable describes a temporary BigQuery staging table populated by
// StageBQNDJSON. Callers should defer Cleanup().
type StagedTable struct {
	TableID string
	Columns string
	Cleanup func()
}

func newBQStagingTableID(prefix, targetTable string) (string, error) {
	if !ValidBQIdent(prefix) {
		return "", fmt.Errorf("invalid staging table prefix %q", prefix)
	}
	if !ValidBQIdent(targetTable) {
		return "", fmt.Errorf("invalid target table identifier %q", targetTable)
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating staging table suffix: %w", err)
	}
	return fmt.Sprintf("%s_%s_%s", prefix, targetTable, hex.EncodeToString(b[:])), nil
}

func bqSchemaColumnNames(schema bigquery.Schema) (string, error) {
	if len(schema) == 0 {
		return "", errors.New("table schema is empty")
	}
	cols := make([]string, len(schema))
	for i, f := range schema {
		if !ValidBQIdent(f.Name) {
			return "", fmt.Errorf("invalid BigQuery column name %q", f.Name)
		}
		cols[i] = "`" + f.Name + "`"
	}
	return strings.Join(cols, ", "), nil
}

// LoadBQNDJSON runs a BigQuery JSON load job (WRITE_APPEND, CREATE_NEVER) into
// dataset.tableID.
func LoadBQNDJSON(ctx context.Context, client *bigquery.Client, dataset, tableID string, schema bigquery.Schema, location string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	rs := bigquery.NewReaderSource(bytes.NewReader(data))
	rs.SourceFormat = bigquery.JSON
	if len(schema) > 0 {
		rs.Schema = schema
	}
	loader := client.Dataset(dataset).Table(tableID).LoaderFrom(rs)
	loader.WriteDisposition = bigquery.WriteAppend
	loader.CreateDisposition = bigquery.CreateNever
	if location != "" {
		loader.Location = location
	}
	job, err := loader.Run(ctx)
	if err != nil {
		return err
	}
	status, err := job.Wait(ctx)
	if err != nil {
		return err
	}
	return status.Err()
}

// StageBQNDJSON creates an expiring temporary staging table mirroring
// dataset.targetTable's schema, loads data into it via LoadBQNDJSON, and
// returns its table ID, backtick-quoted column list, and a best-effort cleanup
// function. If loading fails, the staging table is deleted before returning.
func StageBQNDJSON(ctx context.Context, client *bigquery.Client, dataset, targetTable, prefix, location string, data []byte) (StagedTable, error) {
	targetMeta, err := client.Dataset(dataset).Table(targetTable).Metadata(ctx)
	if err != nil {
		return StagedTable{}, fmt.Errorf("reading %s.%s metadata: %w", dataset, targetTable, err)
	}
	cols, err := bqSchemaColumnNames(targetMeta.Schema)
	if err != nil {
		return StagedTable{}, fmt.Errorf("%s.%s: %w", dataset, targetTable, err)
	}
	stagingID, err := newBQStagingTableID(prefix, targetTable)
	if err != nil {
		return StagedTable{}, err
	}
	tbl := client.Dataset(dataset).Table(stagingID)
	if err := tbl.Create(ctx, &bigquery.TableMetadata{
		Schema:         targetMeta.Schema,
		ExpirationTime: time.Now().UTC().Add(BQStageTTL),
	}); err != nil {
		return StagedTable{}, fmt.Errorf("creating staging table %s.%s: %w", dataset, stagingID, err)
	}
	cleanup := func() {
		delCtx, cancel := context.WithTimeout(context.Background(), BQStageCleanupTimeout)
		defer cancel()
		_ = tbl.Delete(delCtx)
	}
	if err := LoadBQNDJSON(ctx, client, dataset, stagingID, targetMeta.Schema, location, data); err != nil {
		cleanup()
		return StagedTable{}, fmt.Errorf("loading staging table %s.%s: %w", dataset, stagingID, err)
	}
	return StagedTable{
		TableID: stagingID,
		Columns: cols,
		Cleanup: cleanup,
	}, nil
}

// RunBQTransaction executes statements atomically inside a BigQuery
// multi-statement transaction (`BEGIN TRANSACTION; ... COMMIT TRANSACTION;`).
func RunBQTransaction(ctx context.Context, client *bigquery.Client, location string, statements []string, params []bigquery.QueryParameter) error {
	if len(statements) == 0 {
		return nil
	}
	var sqlBuf strings.Builder
	sqlBuf.WriteString("BEGIN TRANSACTION;\n")
	for _, stmt := range statements {
		trimmed := strings.TrimSpace(stmt)
		if trimmed == "" {
			continue
		}
		sqlBuf.WriteString(trimmed)
		if !strings.HasSuffix(trimmed, ";") {
			sqlBuf.WriteByte(';')
		}
		sqlBuf.WriteByte('\n')
	}
	sqlBuf.WriteString("COMMIT TRANSACTION;\n")

	q := client.Query(sqlBuf.String())
	q.Parameters = params
	if location != "" {
		q.Location = location
	}
	job, err := q.Run(ctx)
	if err != nil {
		return err
	}
	status, err := job.Wait(ctx)
	if err != nil {
		return err
	}
	return status.Err()
}
