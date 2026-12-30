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

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/storage"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
	"golang.org/x/time/rate"
	"google.golang.org/api/iterator"
	"google.golang.org/genai"
)

const (
	defaultEmbedRPM   = 300
	embedCallTimeout  = 60 * time.Second
	stagingTableTTL   = time.Hour
	stagingCleanupTTL = 15 * time.Second
)

var bqIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type loadOptions struct {
	catalog           string
	scheme            string
	source            string
	project           string
	dataset           string
	restrictedDataset string
	location          string
	embedModel        string
	dims              int
	rpm               int
	skipEmbed         bool
	dryRun            bool
	includeTier2      bool
	includeRetired    bool
	replace           bool
}

type loadedScheme struct {
	manifest ontology.SchemeManifest
	result   *ontology.LoadResult
	warnings []string
	sha256   string
	source   string
}

type commitRequest struct {
	Dataset           string
	Scheme            string
	MappingFromScheme string
	Version           string
	Replace           bool
	Concepts          []ontology.Concept
	Mappings          []ontology.Mapping
	Manifest          ontology.ManifestRecord
}

type ontologyStore interface {
	ManifestExists(ctx context.Context, dataset, scheme, version string) (bool, error)
	CountSchemeVersionRows(ctx context.Context, dataset, scheme, mappingFromScheme, version string) (int64, error)
	CommitSchemeVersion(ctx context.Context, req commitRequest) error
	Close() error
}

type textEmbedder interface {
	Embed(ctx context.Context, text string) ([]float64, error)
}

type gcsLoader func(ctx context.Context, manifest ontology.SchemeManifest, uri string, opts ontology.LoadOptions) (*ontology.LoadResult, string, error)

type cliDeps struct {
	now         func() time.Time
	newStore    func(ctx context.Context, project string) (ontologyStore, error)
	newEmbedder func(ctx context.Context, project, location, model string, dims, rpm int) (textEmbedder, error)
	loadGCS     gcsLoader
}

func defaultDeps() cliDeps {
	return cliDeps{
		now:         func() time.Time { return time.Now().UTC() },
		newStore:    newBigQueryStore,
		newEmbedder: newVertexEmbedder,
		loadGCS:     loadFromGCS,
	}
}

func runOntologyCommand(ctx context.Context, args []string, stdout, stderr io.Writer, deps cliDeps) error {
	if len(args) == 0 {
		printRootUsage(stderr)
		return errors.New("missing ontology subcommand (expected load or validate)")
	}
	switch args[0] {
	case "load":
		return runOntologyLoadCmd(ctx, args[1:], stdout, stderr, deps)
	case "validate":
		return runOntologyValidateCmd(ctx, args[1:], stdout, stderr, deps)
	case "-h", "--help", "help":
		printRootUsage(stdout)
		return nil
	default:
		return fmt.Errorf("unknown ontology subcommand %q (expected load or validate)", args[0])
	}
}

func runOntologyLoadCmd(ctx context.Context, args []string, stdout, stderr io.Writer, deps cliDeps) error {
	var o loadOptions
	fs := flag.NewFlagSet("ontology load", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.catalog, "catalog", "configs/ontologies/catalog.toml", "path to ontology catalog TOML")
	fs.StringVar(&o.scheme, "scheme", "", "comma-separated scheme selectors (name or name@version) or 'all'")
	fs.StringVar(&o.source, "source", "", "local file/directory or gs://bucket/prefix (optional for bundled Tier 1 schemes)")
	fs.StringVar(&o.project, "project", "", "Google Cloud project ID (required unless -dry-run)")
	fs.StringVar(&o.dataset, "dataset", "ontology", "BigQuery dataset for Tier 1 schemes")
	fs.StringVar(&o.restrictedDataset, "restricted-dataset", "ontology_restricted", "BigQuery dataset for Tier 2 (restricted) schemes")
	fs.StringVar(&o.location, "location", "global", "Vertex AI location for embedding requests")
	fs.StringVar(&o.embedModel, "embed-model", "gemini-embedding-2", "Vertex AI embedding model")
	fs.IntVar(&o.dims, "dims", 768, "embedding output dimensionality (0 = model default)")
	fs.IntVar(&o.rpm, "rpm", defaultEmbedRPM, "maximum embedding requests per minute")
	fs.BoolVar(&o.skipEmbed, "skip-embed", false, "skip embedding active concepts")
	fs.BoolVar(&o.dryRun, "dry-run", false, "parse, validate, and report target datasets without embedding or writing to BigQuery")
	fs.BoolVar(&o.includeTier2, "include-tier2", false, "allow loading Tier 2 (restricted) schemes into -restricted-dataset")
	fs.BoolVar(&o.includeRetired, "include-retired", false, "include retired/deprecated SKOS concepts")
	fs.BoolVar(&o.replace, "replace", false, "atomically delete and replace existing rows for (scheme, scheme_version) inside the load transaction")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return executeOntologyLoad(ctx, o, stdout, deps)
}

func runOntologyValidateCmd(ctx context.Context, args []string, stdout, stderr io.Writer, deps cliDeps) error {
	var o loadOptions
	fs := flag.NewFlagSet("ontology validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.catalog, "catalog", "configs/ontologies/catalog.toml", "path to ontology catalog TOML")
	fs.StringVar(&o.scheme, "scheme", "", "comma-separated scheme selectors (name or name@version) or 'all'")
	fs.StringVar(&o.source, "source", "", "local file/directory (optional for bundled Tier 1 schemes)")
	fs.BoolVar(&o.includeTier2, "include-tier2", false, "include Tier 2 schemes when -scheme=all")
	fs.BoolVar(&o.includeRetired, "include-retired", false, "include retired/deprecated SKOS concepts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.HasPrefix(strings.TrimSpace(o.source), "gs://") {
		return errors.New("ontology validate operates offline and does not read gs:// URIs; download locally or use ontology load -dry-run")
	}
	cat, err := ontology.LoadCatalog(o.catalog)
	if err != nil {
		return err
	}
	selected, err := selectSchemes(cat, o.scheme, o.includeTier2, false)
	if err != nil {
		return err
	}
	isAll := strings.EqualFold(strings.TrimSpace(o.scheme), "all")
	if strings.TrimSpace(o.source) != "" && (isAll || len(selected) != 1) {
		return errors.New("-source can only be used when selecting a single scheme (not -scheme=all or multiple schemes)")
	}
	catalogDir := filepath.Dir(o.catalog)
	now := deps.now()
	validated := 0
	var allErrs []error
	for _, m := range selected {
		src, skip, err := resolveSchemeSource(m, o.source, catalogDir, isAll)
		if err != nil {
			allErrs = append(allErrs, err)
			continue
		}
		if skip {
			fmt.Fprintf(stdout, "SKIP %s (tier %d): external scheme with no -source\n", m.Key(), m.Tier)
			continue
		}
		res, digest, err := ontology.LoadFromPath(m, src, ontology.LoadOptions{IncludeRetired: o.includeRetired, Now: now})
		if err != nil {
			allErrs = append(allErrs, fmt.Errorf("%s: %w", m.Key(), err))
			continue
		}
		valWarnings, errs := ontology.Validate(m, res)
		warnings := append(append([]string(nil), res.Warnings...), valWarnings...)
		active, deprecated, review := countStatuses(res.Concepts)
		tierTag := fmt.Sprintf("tier=%d", m.Tier)
		if m.Tier == 2 {
			tierTag = "tier=2 restricted"
		}
		shortSHA := digest
		if len(shortSHA) > 16 {
			shortSHA = shortSHA[:16]
		}
		fmt.Fprintf(stdout, "%s [%s]: concepts=%d (active=%d deprecated=%d review=%d) mappings=%d skipped=%d warnings=%d sha256=%s\n",
			m.Key(), tierTag, len(res.Concepts), active, deprecated, review, len(res.Mappings), res.Skipped, len(warnings), shortSHA)
		for _, w := range warnings {
			fmt.Fprintf(stdout, "  WARN: %s\n", w)
		}
		for _, e := range errs {
			allErrs = append(allErrs, fmt.Errorf("%s: %w", m.Key(), e))
		}
		validated++
	}
	if len(allErrs) > 0 {
		return errors.Join(allErrs...)
	}
	if validated == 0 {
		return errors.New("no schemes were validated")
	}
	return nil
}

func executeOntologyLoad(ctx context.Context, o loadOptions, stdout io.Writer, deps cliDeps) error {
	if strings.TrimSpace(o.scheme) == "" {
		return errors.New("-scheme is required")
	}
	if !bqIdentRe.MatchString(o.dataset) {
		return fmt.Errorf("invalid -dataset %q", o.dataset)
	}
	if !bqIdentRe.MatchString(o.restrictedDataset) {
		return fmt.Errorf("invalid -restricted-dataset %q", o.restrictedDataset)
	}
	if o.dataset == o.restrictedDataset {
		return fmt.Errorf("-restricted-dataset (%q) must differ from -dataset", o.restrictedDataset)
	}
	if !o.dryRun {
		if strings.TrimSpace(o.project) == "" {
			return errors.New("-project is required unless -dry-run is set")
		}
		if !o.skipEmbed {
			if o.rpm <= 0 {
				return errors.New("-rpm must be positive")
			}
			if o.dims < 0 {
				return errors.New("-dims must be non-negative")
			}
		}
	}

	cat, err := ontology.LoadCatalog(o.catalog)
	if err != nil {
		return err
	}
	selected, err := selectSchemes(cat, o.scheme, o.includeTier2, true)
	if err != nil {
		return err
	}

	catalogDir := filepath.Dir(o.catalog)
	isAll := strings.EqualFold(strings.TrimSpace(o.scheme), "all")
	if strings.TrimSpace(o.source) != "" && (isAll || len(selected) != 1) {
		return errors.New("-source can only be used when selecting a single scheme (not -scheme=all or multiple schemes)")
	}
	now := deps.now()
	var loaded []loadedScheme

	for _, m := range selected {
		if _, err := targetDatasetFor(m, o); err != nil {
			return err
		}
		src, skip, err := resolveSchemeSource(m, o.source, catalogDir, isAll)
		if err != nil {
			return err
		}
		if skip {
			fmt.Fprintf(stdout, "SKIP %s (tier %d): external scheme with no -source\n", m.Key(), m.Tier)
			continue
		}
		var (
			res    *ontology.LoadResult
			digest string
		)
		loadOpts := ontology.LoadOptions{IncludeRetired: o.includeRetired, Now: now}
		if strings.HasPrefix(src, "gs://") {
			res, digest, err = deps.loadGCS(ctx, m, src, loadOpts)
		} else {
			res, digest, err = ontology.LoadFromPath(m, src, loadOpts)
		}
		if err != nil {
			return fmt.Errorf("loading %s: %w", m.Key(), err)
		}
		valWarnings, errs := ontology.Validate(m, res)
		if len(errs) > 0 {
			return fmt.Errorf("validation failed for %s: %w", m.Key(), errors.Join(errs...))
		}
		warnings := append(append([]string(nil), res.Warnings...), valWarnings...)
		loaded = append(loaded, loadedScheme{
			manifest: m,
			result:   res,
			warnings: warnings,
			sha256:   digest,
			source:   src,
		})
	}
	if len(loaded) == 0 {
		return errors.New("no schemes matched for loading")
	}

	if o.dryRun {
		for _, item := range loaded {
			ds, err := targetDatasetFor(item.manifest, o)
			if err != nil {
				return err
			}
			active, deprecated, review := countStatuses(item.result.Concepts)
			fmt.Fprintf(stdout, "DRY-RUN %s -> %s: concepts=%d (active=%d deprecated=%d review=%d) mappings=%d skipped=%d warnings=%d\n",
				item.manifest.Key(), ds, len(item.result.Concepts), active, deprecated, review,
				len(item.result.Mappings), item.result.Skipped, len(item.warnings))
		}
		return nil
	}

	store, err := deps.newStore(ctx, o.project)
	if err != nil {
		return fmt.Errorf("creating BigQuery client: %w", err)
	}
	defer store.Close()

	// Check idempotency for every scheme before spending embedding quota.
	for _, item := range loaded {
		ds, err := targetDatasetFor(item.manifest, o)
		if err != nil {
			return err
		}
		version := effectiveVersion(item.manifest, item.result)
		exists, err := store.ManifestExists(ctx, ds, item.manifest.Scheme, version)
		if err != nil {
			return fmt.Errorf("checking existing manifest for %s: %w", item.manifest.Key(), err)
		}
		if exists && !o.replace {
			return fmt.Errorf("scheme %s@%s already exists in %s.manifests; pass -replace to overwrite", item.manifest.Scheme, version, ds)
		}
		if !o.replace && !exists {
			partial, err := store.CountSchemeVersionRows(ctx, ds, item.manifest.Scheme, item.manifest.MappingFromScheme(), version)
			if err != nil {
				return fmt.Errorf("checking existing rows for %s: %w", item.manifest.Key(), err)
			}
			if partial > 0 {
				return fmt.Errorf("scheme %s@%s has %d existing rows in %s without a manifest (likely from a prior failed load); pass -replace to delete and reload atomically", item.manifest.Scheme, version, partial, ds)
			}
		}
	}

	var emb textEmbedder
	if !o.skipEmbed {
		needsEmbed := false
		for _, item := range loaded {
			for _, c := range item.result.Concepts {
				if c.Status == ontology.StatusActive && ontology.FormatEmbedText(c) != "" {
					needsEmbed = true
					break
				}
			}
		}
		if needsEmbed {
			emb, err = deps.newEmbedder(ctx, o.project, o.location, o.embedModel, o.dims, o.rpm)
			if err != nil {
				return fmt.Errorf("creating embedding client: %w", err)
			}
		}
	}

	for _, item := range loaded {
		ds, err := targetDatasetFor(item.manifest, o)
		if err != nil {
			return err
		}
		version := effectiveVersion(item.manifest, item.result)
		embeddedCount := 0
		if emb != nil {
			for i := range item.result.Concepts {
				c := &item.result.Concepts[i]
				if c.Status != ontology.StatusActive {
					continue
				}
				text := ontology.FormatEmbedText(*c)
				if text == "" {
					continue
				}
				vec, err := emb.Embed(ctx, text)
				if err != nil {
					return fmt.Errorf("embedding %s concept %q: %w", item.manifest.Key(), c.ConceptID, err)
				}
				c.Embedding = vec
				c.EmbeddingModel = o.embedModel
				embeddedCount++
			}
		}

		active, _, _ := countStatuses(item.result.Concepts)
		embedModel := ""
		if embeddedCount > 0 {
			embedModel = o.embedModel
		}
		rec := ontology.ManifestRecord{
			Scheme:          item.manifest.Scheme,
			SchemeVersion:   version,
			Tier:            item.manifest.Tier,
			Loader:          item.manifest.Loader,
			Publisher:       item.manifest.Publisher,
			SourceURL:       item.manifest.SourceURL,
			SourcePath:      item.source,
			License:         item.manifest.License,
			Redistributable: item.manifest.Redistributable,
			SHA256:          item.sha256,
			ConceptCount:    len(item.result.Concepts),
			ActiveCount:     active,
			MappingCount:    len(item.result.Mappings),
			SkippedCount:    item.result.Skipped,
			WarningCount:    len(item.warnings),
			EmbeddingModel:  embedModel,
			LoadedAt:        now,
		}
		if err := store.CommitSchemeVersion(ctx, commitRequest{
			Dataset:           ds,
			Scheme:            item.manifest.Scheme,
			MappingFromScheme: item.manifest.MappingFromScheme(),
			Version:           version,
			Replace:           o.replace,
			Concepts:          item.result.Concepts,
			Mappings:          item.result.Mappings,
			Manifest:          rec,
		}); err != nil {
			return fmt.Errorf("committing %s@%s into %s: %w", item.manifest.Scheme, version, ds, err)
		}
		fmt.Fprintf(stdout, "LOADED %s -> %s: concepts=%d embedded=%d mappings=%d skipped=%d warnings=%d\n",
			item.manifest.Key(), ds, len(item.result.Concepts), embeddedCount, len(item.result.Mappings),
			item.result.Skipped, len(item.warnings))
	}
	return nil
}

func selectSchemes(cat *ontology.Catalog, selector string, includeTier2, enforceTier2Guard bool) ([]ontology.SchemeManifest, error) {
	trimmed := strings.TrimSpace(selector)
	if trimmed == "" {
		return nil, errors.New("-scheme is required")
	}
	if strings.EqualFold(trimmed, "all") {
		var out []ontology.SchemeManifest
		for _, s := range cat.Schemes {
			if s.Tier == 2 && !includeTier2 {
				continue
			}
			out = append(out, s)
		}
		return out, nil
	}
	var out []ontology.SchemeManifest
	seen := make(map[string]struct{})
	for _, part := range strings.Split(trimmed, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		m, err := cat.Find(part)
		if err != nil {
			return nil, err
		}
		if enforceTier2Guard && m.Tier == 2 && !includeTier2 {
			return nil, fmt.Errorf("scheme %s is tier 2 (restricted); pass -include-tier2 to load it into the restricted dataset", m.Key())
		}
		if _, dup := seen[m.Key()]; dup {
			continue
		}
		seen[m.Key()] = struct{}{}
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil, errors.New("-scheme must select at least one scheme")
	}
	return out, nil
}

func targetDatasetFor(m ontology.SchemeManifest, o loadOptions) (string, error) {
	if o.dataset == o.restrictedDataset {
		return "", fmt.Errorf("-restricted-dataset (%q) must differ from -dataset", o.restrictedDataset)
	}
	switch m.Tier {
	case 1:
		return o.dataset, nil
	case 2:
		if !o.includeTier2 {
			return "", fmt.Errorf("scheme %s is tier 2 (restricted); pass -include-tier2 to load it into %q", m.Key(), o.restrictedDataset)
		}
		return o.restrictedDataset, nil
	default:
		return "", fmt.Errorf("scheme %s has unsupported tier %d", m.Key(), m.Tier)
	}
}

func resolveSchemeSource(m ontology.SchemeManifest, sourceFlag, catalogDir string, isAll bool) (string, bool, error) {
	src := strings.TrimSpace(sourceFlag)
	if src != "" {
		return src, false, nil
	}
	if def := strings.TrimSpace(m.DefaultSource); def != "" {
		return filepath.Join(catalogDir, def), false, nil
	}
	if isAll {
		return "", true, nil
	}
	return "", false, fmt.Errorf("scheme %s has no bundled default_source; pass -source", m.Key())
}

func effectiveVersion(m ontology.SchemeManifest, res *ontology.LoadResult) string {
	if res != nil && strings.TrimSpace(res.DetectedVersion) != "" {
		return strings.TrimSpace(res.DetectedVersion)
	}
	if v := strings.TrimSpace(m.Version); v != "" {
		return v
	}
	if res != nil && len(res.Concepts) > 0 && strings.TrimSpace(res.Concepts[0].SchemeVersion) != "" {
		return strings.TrimSpace(res.Concepts[0].SchemeVersion)
	}
	if res != nil && len(res.Mappings) > 0 && strings.TrimSpace(res.Mappings[0].FromVersion) != "" {
		return strings.TrimSpace(res.Mappings[0].FromVersion)
	}
	return strings.TrimSpace(m.Version)
}

func countStatuses(concepts []ontology.Concept) (active, deprecated, review int) {
	for _, c := range concepts {
		switch c.Status {
		case ontology.StatusActive:
			active++
		case ontology.StatusDeprecated:
			deprecated++
		case ontology.StatusReview:
			review++
		}
	}
	return active, deprecated, review
}

func parseGCSURI(uri string) (bucket, object string, err error) {
	rest := strings.TrimPrefix(uri, "gs://")
	if rest == uri || rest == "" {
		return "", "", fmt.Errorf("invalid GCS URI %q", uri)
	}
	idx := strings.IndexByte(rest, '/')
	if idx <= 0 {
		return "", "", fmt.Errorf("GCS URI %q must include bucket and object/prefix", uri)
	}
	bucket = rest[:idx]
	object = rest[idx+1:]
	if object == "" {
		return "", "", fmt.Errorf("GCS URI %q must include object or prefix", uri)
	}
	return bucket, object, nil
}

func loadFromGCS(ctx context.Context, manifest ontology.SchemeManifest, uri string, opts ontology.LoadOptions) (*ontology.LoadResult, string, error) {
	bucketName, objectPath, err := parseGCSURI(uri)
	if err != nil {
		return nil, "", err
	}
	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("creating GCS client: %w", err)
	}
	defer client.Close()

	bkt := client.Bucket(bucketName)
	readObject := func(objName string) ([]byte, error) {
		rc, err := bkt.Object(objName).NewReader(ctx)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(rc)
	}

	isPrefix := strings.HasSuffix(objectPath, "/") || manifest.Loader == ontology.LoaderMovieLabsOMCCSV
	if !isPrefix {
		raw, err := readObject(objectPath)
		if err == nil {
			sum := sha256.Sum256(raw)
			digest := hex.EncodeToString(sum[:])
			if want := strings.ToLower(strings.TrimSpace(manifest.SHA256)); want != "" && digest != want {
				return nil, "", fmt.Errorf("sha256 mismatch for %s: got %s, want %s", manifest.Key(), digest, want)
			}
			res, err := ontology.Load(manifest, bytes.NewReader(raw), opts)
			return res, digest, err
		}
		if !errors.Is(err, storage.ErrObjectNotExist) {
			return nil, "", fmt.Errorf("reading %s: %w", uri, err)
		}
	}

	prefix := objectPath
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if manifest.Loader != ontology.LoaderMovieLabsOMCCSV {
		if defName := strings.TrimSpace(manifest.Options["default_filename"]); defName != "" {
			raw, err := readObject(prefix + defName)
			if err != nil {
				return nil, "", fmt.Errorf("reading gs://%s/%s: %w", bucketName, prefix+defName, err)
			}
			sum := sha256.Sum256(raw)
			digest := hex.EncodeToString(sum[:])
			if want := strings.ToLower(strings.TrimSpace(manifest.SHA256)); want != "" && digest != want {
				return nil, "", fmt.Errorf("sha256 mismatch for %s: got %s, want %s", manifest.Key(), digest, want)
			}
			res, err := ontology.Load(manifest, bytes.NewReader(raw), opts)
			return res, digest, err
		}
	}

	pattern := ontology.DirGlob(manifest)
	var names []string
	it := bkt.Objects(ctx, &storage.Query{Prefix: prefix})
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, "", fmt.Errorf("listing gs://%s/%s: %w", bucketName, prefix, err)
		}
		if strings.HasSuffix(attrs.Name, "/") {
			continue
		}
		base := path.Base(attrs.Name)
		ok, err := path.Match(pattern, base)
		if err != nil {
			return nil, "", fmt.Errorf("invalid glob %q: %w", pattern, err)
		}
		if ok {
			names = append(names, attrs.Name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, "", fmt.Errorf("no objects matching %q under gs://%s/%s", pattern, bucketName, prefix)
	}
	named := make([]ontology.NamedSource, 0, len(names))
	for _, name := range names {
		raw, err := readObject(name)
		if err != nil {
			return nil, "", fmt.Errorf("reading gs://%s/%s: %w", bucketName, name, err)
		}
		named = append(named, ontology.NamedSource{Name: strings.TrimPrefix(name, prefix), Data: raw})
	}
	res, digest, err := ontology.LoadNamedSources(manifest, named, opts)
	if err != nil {
		return nil, "", err
	}
	if want := strings.ToLower(strings.TrimSpace(manifest.SHA256)); want != "" && digest != want {
		return nil, "", fmt.Errorf("sha256 mismatch for %s: got %s, want %s", manifest.Key(), digest, want)
	}
	return res, digest, nil
}

type bigQueryStore struct {
	client *bigquery.Client
}

func newBigQueryStore(ctx context.Context, project string) (ontologyStore, error) {
	c, err := bigquery.NewClient(ctx, project)
	if err != nil {
		return nil, err
	}
	return &bigQueryStore{client: c}, nil
}

func (s *bigQueryStore) Close() error { return s.client.Close() }

func (s *bigQueryStore) fqn(dataset, table string) string {
	return strings.ReplaceAll(s.client.Dataset(dataset).Table(table).FullyQualifiedName(), ":", ".")
}

func (s *bigQueryStore) ManifestExists(ctx context.Context, dataset, scheme, version string) (bool, error) {
	q := s.client.Query(fmt.Sprintf("SELECT COUNT(1) AS cnt FROM `%s` WHERE scheme = @scheme AND scheme_version = @scheme_version", s.fqn(dataset, "manifests")))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "scheme", Value: scheme},
		{Name: "scheme_version", Value: version},
	}
	it, err := q.Read(ctx)
	if err != nil {
		return false, err
	}
	var row struct {
		Count int64 `bigquery:"cnt"`
	}
	if err := it.Next(&row); err != nil {
		if errors.Is(err, iterator.Done) {
			return false, nil
		}
		return false, err
	}
	return row.Count > 0, nil
}

func (s *bigQueryStore) CountSchemeVersionRows(ctx context.Context, dataset, scheme, mappingFromScheme, version string) (int64, error) {
	q := s.client.Query(fmt.Sprintf(
		"SELECT (SELECT COUNT(1) FROM `%s` WHERE scheme = @scheme AND scheme_version = @scheme_version) + "+
			"(SELECT COUNT(1) FROM `%s` WHERE from_scheme = @from_scheme AND from_version = @from_version) AS cnt",
		s.fqn(dataset, "concepts"),
		s.fqn(dataset, "mappings"),
	))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "scheme", Value: scheme},
		{Name: "scheme_version", Value: version},
		{Name: "from_scheme", Value: mappingFromScheme},
		{Name: "from_version", Value: version},
	}
	it, err := q.Read(ctx)
	if err != nil {
		return 0, err
	}
	var row struct {
		Count int64 `bigquery:"cnt"`
	}
	if err := it.Next(&row); err != nil {
		if errors.Is(err, iterator.Done) {
			return 0, nil
		}
		return 0, err
	}
	return row.Count, nil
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

func marshalConceptsNDJSON(rows []ontology.Concept) ([]byte, error) {
	var buf bytes.Buffer
	for i, c := range rows {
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
			Embedding:      c.Embedding,
			EmbeddingModel: c.EmbeddingModel,
		}
		if c.Attributes.Valid && strings.TrimSpace(c.Attributes.JSONVal) != "" {
			var compacted bytes.Buffer
			if err := json.Compact(&compacted, []byte(c.Attributes.JSONVal)); err != nil {
				return nil, fmt.Errorf("concept[%d] (%q) invalid attributes JSON: %w", i, c.ConceptID, err)
			}
			row.Attributes = json.RawMessage(compacted.Bytes())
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

func marshalNDJSONRows[T any](rows []T) ([]byte, error) {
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

func newStagingTableID(prefix string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating staging table suffix: %w", err)
	}
	return fmt.Sprintf("_msctl_staging_%s_%s", prefix, hex.EncodeToString(b[:])), nil
}

func schemaColumnNames(schema bigquery.Schema) (string, error) {
	if len(schema) == 0 {
		return "", errors.New("table schema is empty")
	}
	cols := make([]string, len(schema))
	for i, f := range schema {
		if !bqIdentRe.MatchString(f.Name) {
			return "", fmt.Errorf("invalid BigQuery column name %q", f.Name)
		}
		cols[i] = "`" + f.Name + "`"
	}
	return strings.Join(cols, ", "), nil
}

func (s *bigQueryStore) datasetLocation(ctx context.Context, dataset string) string {
	meta, err := s.client.Dataset(dataset).Metadata(ctx)
	if err != nil || meta == nil {
		return ""
	}
	return meta.Location
}

func (s *bigQueryStore) loadNDJSON(ctx context.Context, dataset, tableID string, schema bigquery.Schema, location string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	rs := bigquery.NewReaderSource(bytes.NewReader(data))
	rs.SourceFormat = bigquery.JSON
	if len(schema) > 0 {
		rs.Schema = schema
	}
	loader := s.client.Dataset(dataset).Table(tableID).LoaderFrom(rs)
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

func (s *bigQueryStore) stageNDJSON(ctx context.Context, dataset, targetTable, location string, data []byte) (string, string, func(), error) {
	targetMeta, err := s.client.Dataset(dataset).Table(targetTable).Metadata(ctx)
	if err != nil {
		return "", "", nil, fmt.Errorf("reading %s.%s metadata: %w", dataset, targetTable, err)
	}
	cols, err := schemaColumnNames(targetMeta.Schema)
	if err != nil {
		return "", "", nil, fmt.Errorf("%s.%s: %w", dataset, targetTable, err)
	}
	stagingID, err := newStagingTableID(targetTable)
	if err != nil {
		return "", "", nil, err
	}
	tbl := s.client.Dataset(dataset).Table(stagingID)
	if err := tbl.Create(ctx, &bigquery.TableMetadata{
		Schema:         targetMeta.Schema,
		ExpirationTime: time.Now().UTC().Add(stagingTableTTL),
	}); err != nil {
		return "", "", nil, fmt.Errorf("creating staging table %s.%s: %w", dataset, stagingID, err)
	}
	cleanup := func() {
		delCtx, cancel := context.WithTimeout(context.Background(), stagingCleanupTTL)
		defer cancel()
		_ = tbl.Delete(delCtx)
	}
	if err := s.loadNDJSON(ctx, dataset, stagingID, targetMeta.Schema, location, data); err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("loading staging table %s.%s: %w", dataset, stagingID, err)
	}
	return stagingID, cols, cleanup, nil
}

func (s *bigQueryStore) CommitSchemeVersion(ctx context.Context, req commitRequest) error {
	location := s.datasetLocation(ctx, req.Dataset)

	var (
		conceptsStaging, conceptsCols string
		mappingsStaging, mappingsCols string
	)
	if len(req.Concepts) > 0 {
		data, err := marshalConceptsNDJSON(req.Concepts)
		if err != nil {
			return err
		}
		var cleanup func()
		conceptsStaging, conceptsCols, cleanup, err = s.stageNDJSON(ctx, req.Dataset, "concepts", location, data)
		if err != nil {
			return err
		}
		defer cleanup()
	}
	if len(req.Mappings) > 0 {
		data, err := marshalNDJSONRows(req.Mappings)
		if err != nil {
			return err
		}
		var cleanup func()
		mappingsStaging, mappingsCols, cleanup, err = s.stageNDJSON(ctx, req.Dataset, "mappings", location, data)
		if err != nil {
			return err
		}
		defer cleanup()
	}

	var sqlBuf strings.Builder
	sqlBuf.WriteString("BEGIN TRANSACTION;\n")
	if req.Replace {
		fmt.Fprintf(&sqlBuf, "DELETE FROM `%s` WHERE scheme = @scheme AND scheme_version = @scheme_version;\n", s.fqn(req.Dataset, "concepts"))
		fmt.Fprintf(&sqlBuf, "DELETE FROM `%s` WHERE from_scheme = @from_scheme AND from_version = @scheme_version;\n", s.fqn(req.Dataset, "mappings"))
		fmt.Fprintf(&sqlBuf, "DELETE FROM `%s` WHERE scheme = @scheme AND scheme_version = @scheme_version;\n", s.fqn(req.Dataset, "manifests"))
	}
	if conceptsStaging != "" {
		fmt.Fprintf(&sqlBuf, "INSERT INTO `%s` (%s) SELECT %s FROM `%s`;\n",
			s.fqn(req.Dataset, "concepts"), conceptsCols, conceptsCols, s.fqn(req.Dataset, conceptsStaging))
	}
	if mappingsStaging != "" {
		fmt.Fprintf(&sqlBuf, "INSERT INTO `%s` (%s) SELECT %s FROM `%s`;\n",
			s.fqn(req.Dataset, "mappings"), mappingsCols, mappingsCols, s.fqn(req.Dataset, mappingsStaging))
	}
	fmt.Fprintf(&sqlBuf,
		"INSERT INTO `%s` (scheme, scheme_version, tier, loader, publisher, source_url, source_path, license, redistributable, sha256, concept_count, active_count, mapping_count, skipped_count, warning_count, embedding_model, loaded_at) "+
			"VALUES (@scheme, @scheme_version, @tier, @loader, @publisher, @source_url, @source_path, @license, @redistributable, @sha256, @concept_count, @active_count, @mapping_count, @skipped_count, @warning_count, @embedding_model, @loaded_at);\n",
		s.fqn(req.Dataset, "manifests"),
	)
	sqlBuf.WriteString("COMMIT TRANSACTION;\n")

	loadedAt := req.Manifest.LoadedAt.UTC()
	if loadedAt.IsZero() {
		loadedAt = time.Now().UTC()
	}
	params := []bigquery.QueryParameter{
		{Name: "scheme", Value: req.Scheme},
		{Name: "scheme_version", Value: req.Version},
		{Name: "tier", Value: req.Manifest.Tier},
		{Name: "loader", Value: req.Manifest.Loader},
		{Name: "publisher", Value: req.Manifest.Publisher},
		{Name: "source_url", Value: req.Manifest.SourceURL},
		{Name: "source_path", Value: req.Manifest.SourcePath},
		{Name: "license", Value: req.Manifest.License},
		{Name: "redistributable", Value: req.Manifest.Redistributable},
		{Name: "sha256", Value: req.Manifest.SHA256},
		{Name: "concept_count", Value: req.Manifest.ConceptCount},
		{Name: "active_count", Value: req.Manifest.ActiveCount},
		{Name: "mapping_count", Value: req.Manifest.MappingCount},
		{Name: "skipped_count", Value: req.Manifest.SkippedCount},
		{Name: "warning_count", Value: req.Manifest.WarningCount},
		{Name: "embedding_model", Value: req.Manifest.EmbeddingModel},
		{Name: "loaded_at", Value: loadedAt},
	}
	if req.Replace {
		params = append(params, bigquery.QueryParameter{Name: "from_scheme", Value: req.MappingFromScheme})
	}

	q := s.client.Query(sqlBuf.String())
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

func (s *bigQueryStore) InsertConcepts(ctx context.Context, dataset string, rows []ontology.Concept) error {
	if len(rows) == 0 {
		return nil
	}
	data, err := marshalConceptsNDJSON(rows)
	if err != nil {
		return err
	}
	meta, err := s.client.Dataset(dataset).Table("concepts").Metadata(ctx)
	if err != nil {
		return err
	}
	return s.loadNDJSON(ctx, dataset, "concepts", meta.Schema, s.datasetLocation(ctx, dataset), data)
}

func (s *bigQueryStore) InsertMappings(ctx context.Context, dataset string, rows []ontology.Mapping) error {
	if len(rows) == 0 {
		return nil
	}
	data, err := marshalNDJSONRows(rows)
	if err != nil {
		return err
	}
	meta, err := s.client.Dataset(dataset).Table("mappings").Metadata(ctx)
	if err != nil {
		return err
	}
	return s.loadNDJSON(ctx, dataset, "mappings", meta.Schema, s.datasetLocation(ctx, dataset), data)
}

func (s *bigQueryStore) InsertManifest(ctx context.Context, dataset string, rec ontology.ManifestRecord) error {
	data, err := marshalNDJSONRows([]ontology.ManifestRecord{rec})
	if err != nil {
		return err
	}
	meta, err := s.client.Dataset(dataset).Table("manifests").Metadata(ctx)
	if err != nil {
		return err
	}
	return s.loadNDJSON(ctx, dataset, "manifests", meta.Schema, s.datasetLocation(ctx, dataset), data)
}

type vertexEmbedder struct {
	client      *genai.Client
	embedFn     func(context.Context, string, []*genai.Content, *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error)
	model       string
	dims        int
	cfg         *genai.EmbedContentConfig
	limiter     *rate.Limiter
	retry       cloud.RetryPolicy
	callTimeout time.Duration
}

func newVertexEmbedder(ctx context.Context, project, location, model string, dims, rpm int) (textEmbedder, error) {
	gc, err := genai.NewClient(ctx, &genai.ClientConfig{
		Project:  project,
		Location: location,
		Backend:  genai.BackendVertexAI,
	})
	if err != nil {
		return nil, err
	}
	var cfg *genai.EmbedContentConfig
	if dims > 0 {
		cfg = &genai.EmbedContentConfig{OutputDimensionality: genai.Ptr(int32(dims))}
	}
	return &vertexEmbedder{
		client:      gc,
		model:       model,
		dims:        dims,
		cfg:         cfg,
		limiter:     rate.NewLimiter(rate.Limit(float64(rpm)/60.0), 1),
		retry:       cloud.RetryPolicy{},
		callTimeout: embedCallTimeout,
	}, nil
}

func (e *vertexEmbedder) Embed(ctx context.Context, text string) ([]float64, error) {
	timeout := e.callTimeout
	if timeout <= 0 {
		timeout = embedCallTimeout
	}
	var out []float64
	err := e.retry.Do(ctx, func(rctx context.Context) error {
		if err := e.limiter.Wait(rctx); err != nil {
			return err
		}
		call := e.embedFn
		if call == nil {
			call = e.client.Models.EmbedContent
		}
		callCtx, cancel := context.WithTimeout(rctx, timeout)
		defer cancel()
		resp, err := call(callCtx, e.model, []*genai.Content{genai.NewContentFromText(text, genai.RoleUser)}, e.cfg)
		if err != nil {
			return err
		}
		if resp == nil || len(resp.Embeddings) == 0 || resp.Embeddings[0] == nil || len(resp.Embeddings[0].Values) == 0 {
			return cloud.ErrEmptyResponse
		}
		vals := resp.Embeddings[0].Values
		if e.dims > 0 && len(vals) != e.dims {
			return fmt.Errorf("model returned %d dimensions, want %d", len(vals), e.dims)
		}
		out = make([]float64, len(vals))
		for i, v := range vals {
			out[i] = float64(v)
		}
		return nil
	})
	return out, err
}
