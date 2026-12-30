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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/ontology"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/profiles"
	"github.com/google/uuid"
	"golang.org/x/time/rate"
	"google.golang.org/api/iterator"
	"google.golang.org/genai"
)

const (
	defaultOntologyDataset      = "ontology"
	defaultRestrictedDataset    = "ontology_restricted"
	defaultAssetProfileTable    = "asset_profile"
	defaultSegmentConceptsTable = "segment_concepts"
	defaultGroundingRejectTable = "grounding_rejects"
	defaultCatalogPath          = "configs/ontologies/catalog.toml"
	defaultProfilesPath         = "configs/ontologies/profiles.toml"
	defaultVerifyModelKey       = "critical-flash"
	defaultVerifyThinkingLevel  = "low"
	defaultGroundingConcurrency = 6
	defaultVerifyRateLimit      = 60
	defaultVerifyCallTimeout    = 120 * time.Second
	groundingStagePrefix        = "_grounding_staging"

	// profileHintMetadataKey is read from custom metadata on the analyzed
	// low-res proxy GCS object. Note: the proxy step does not currently copy
	// custom metadata from the high-res upload object.
	profileHintMetadataKey = "ims_profile_hint"

	// Trailers longer than 10 minutes are treated as misclassified by
	// category_map and routed to film (>= 30 min) or base instead of
	// trailer_promo. Explicit ims_profile_hint metadata still overrides.
	maxTrailerPromoDurationS = 600
	minLongFormFilmDurationS = 1800

	maxRetrieveCandidates = 35
	maxLexicalExtra       = 10
	maxDefinitionRunes    = 180
	maxRejectRawRunes     = 500
	shortHashHexLen       = 16

	rejectReasonUnknownConceptID      = "unknown_concept_id"
	rejectReasonInvalidConfidence     = "invalid_confidence"
	rejectReasonBelowConfidence       = "below_confidence_threshold"
	rejectReasonInvalidJSON           = "invalid_json"
	rejectReasonVerifyCallFailed      = "verify_call_failed"
	rejectReasonCandidateRetrievalErr = "candidate_retrieval_failed"

	verifySystemInstruction = "You are a precise media taxonomy verifier. Select only controlled-vocabulary concept IDs clearly supported by the provided video segment, and return strictly valid JSON matching the requested schema."

	qryLoadActiveConcepts           = "SELECT concept_id, pref_label, alt_labels, definition, broader, path, status FROM `%s` WHERE scheme = @scheme AND scheme_version = @scheme_version AND status = 'active' ORDER BY concept_id ASC"
	qryLoadSegmentEmbeddings        = "SELECT sequence_number, embeddings FROM `%s` WHERE media_id = @media_id AND model_name = @model_name AND ARRAY_LENGTH(embeddings) = @dims"
	qryLoadSegmentEmbeddingsAnyDims = "SELECT sequence_number, embeddings FROM `%s` WHERE media_id = @media_id AND model_name = @model_name AND ARRAY_LENGTH(embeddings) > 0"
	qryConceptKnn                   = "SELECT base.concept_id FROM VECTOR_SEARCH((SELECT concept_id, embedding FROM `%s` WHERE scheme = @scheme AND scheme_version = @scheme_version AND status = 'active' AND embedding_model = @model_name AND ARRAY_LENGTH(embedding) = @dims), 'embedding', (SELECT [ %s ] AS embed), top_k => %d, distance_type => 'EUCLIDEAN') ORDER BY distance ASC"
	qryConceptKnnWithRoot           = "SELECT base.concept_id FROM VECTOR_SEARCH((SELECT concept_id, embedding FROM `%s` WHERE scheme = @scheme AND scheme_version = @scheme_version AND status = 'active' AND embedding_model = @model_name AND ARRAY_LENGTH(embedding) = @dims AND concept_id IN UNNEST(@subtree_ids)), 'embedding', (SELECT [ %s ] AS embed), top_k => %d, distance_type => 'EUCLIDEAN') ORDER BY distance ASC"
)

var lexicalStopwords = map[string]struct{}{
	"and": {}, "are": {}, "but": {}, "for": {}, "from": {}, "had": {},
	"has": {}, "have": {}, "her": {}, "his": {}, "into": {}, "its": {},
	"not": {}, "onto": {}, "over": {}, "that": {}, "the": {}, "their": {},
	"them": {}, "then": {}, "there": {}, "these": {}, "they": {}, "this": {},
	"those": {}, "was": {}, "were": {}, "with": {}, "you": {}, "your": {},
}

type conceptSearchRequest struct {
	Dataset       string
	Scheme        string
	SchemeVersion string
	ModelName     string
	Dims          int
	Vector        []float64
	Root          string
	SubtreeIDs    []string
	TopK          int
}

type groundingCommitRequest struct {
	MediaID      string
	RunID        string
	ReplaceRun   bool
	AssetProfile ontology.AssetProfile
	Assertions   []ontology.SegmentConcept
	Rejects      []ontology.GroundingReject
}

type groundingStore interface {
	LoadActiveConcepts(ctx context.Context, dataset, scheme, schemeVersion string) ([]ontology.Concept, error)
	LoadSegmentEmbeddings(ctx context.Context, mediaID, modelName string, dims int) (map[int][]float64, error)
	VectorSearchConcepts(ctx context.Context, req conceptSearchRequest) ([]string, error)
	CommitGroundingRun(ctx context.Context, req groundingCommitRequest) error
}

type segmentVerifier interface {
	Verify(ctx context.Context, systemInstruction, prompt string, schema *genai.Schema) (string, error)
}

type groundingStats struct {
	segments   int
	assertions int
	rejects    int
	failed     int
}

type groundingOptions struct {
	store            groundingStore
	verifier         segmentVerifier
	modelName        string
	embedder         contentEmbedder
	embeddingCfg     cloud.VertexAiEmbeddingModel
	embedCallTimeout time.Duration
	retryPolicy      cloud.RetryPolicy
	now              func() time.Time
	logf             func(string, ...any)
}

type conceptTokens struct {
	concept ontology.Concept
	labels  [][]string
}

type axisContext struct {
	axis       profiles.AxisConfig
	dataset    string
	tier       int
	concepts   []ontology.Concept
	byID       map[string]ontology.Concept
	subtreeIDs []string
	lexIndex   []conceptTokens
}

type verifyPick struct {
	ConceptID  string  `json:"concept_id"`
	Confidence float64 `json:"confidence"`
	Evidence   string  `json:"evidence"`
}

func ground_segments(genaiRunConfig *common.GenaiRunConfig) {
	stepConfig, err := common.NewGenaiStepConfig(common.GROUND_SEGMENTS_STEP, genaiRunConfig, nil)
	if err != nil {
		log.Fatal(err)
	}
	stepConfig.StepLogic = groundSegmentsLogicFunc(stepConfig)
	stepConfig.RunStep()
}

func groundSegmentsLogicFunc(config *common.GenaiStepConfig) func() (string, error) {
	return func() (string, error) {
		ctx := config.BasicRunConfig.Ctx
		now := time.Now().UTC()

		rawOntCfg := config.GenaiRunConfig.CloudConfig.Ontology
		ontCfg, err := normalizeOntologyConfig(rawOntCfg, now)
		if err != nil {
			return "", err
		}

		storageClient := config.BasicRunConfig.GetStorageClient()
		catRaw, err := cloud.ReadConfigBytes(ctx, storageClient, ontCfg.CatalogPath)
		if err != nil {
			return "", fmt.Errorf("loading ontology catalog: %w", err)
		}
		cat, err := ontology.LoadCatalogReader(bytes.NewReader(catRaw))
		if err != nil {
			return "", err
		}

		profRaw, err := cloud.ReadConfigBytes(ctx, storageClient, ontCfg.ProfilesPath)
		if err != nil {
			return "", fmt.Errorf("loading ontology profiles: %w", err)
		}
		pf, err := profiles.LoadReader(bytes.NewReader(profRaw))
		if err != nil {
			return "", err
		}

		verifyModel, modelName, err := buildVerifyModel(config.GenaiRunConfig, ontCfg.VerifyModel, ontCfg.VerifyThinkingLevel)
		if err != nil {
			return "", err
		}

		bqDS := config.GenaiRunConfig.CloudConfig.BigQueryDataSource
		bqClient := config.GenaiRunConfig.BigQueryClient
		media, err := loadPersistedMedia(config)
		if err != nil {
			return "", err
		}

		var objMetadata map[string]string
		if storageClient != nil {
			attrs, err := storageClient.Bucket(config.BasicRunConfig.InputBucket).Object(config.BasicRunConfig.InputFile).Attrs(ctx)
			if err != nil {
				log.Printf("Warning: could not read GCS object metadata for profile hint: %v", err)
			} else {
				objMetadata = attrs.Metadata
			}
		}

		store := &bqGroundingStore{
			client:                bqClient,
			mediaDataset:          bqDS.DatasetName,
			embeddingTable:        bqDS.EmbeddingTable,
			assetProfileTable:     ontCfg.AssetProfileTable,
			segmentConceptsTable:  ontCfg.SegmentConceptsTable,
			groundingRejectsTable: ontCfg.GroundingRejectsTable,
		}
		verifier := &geminiSegmentVerifier{
			model:       verifyModel,
			counters:    config.Counters,
			callTimeout: defaultVerifyCallTimeout,
		}

		embeddingCfg := config.GenaiRunConfig.CloudConfig.EmbeddingModels["multi-lingual"]
		// Pass rawOntCfg so runGrounding knows whether RunID was pinned by
		// config (fixed run_id triggers DELETE+INSERT in the transaction).
		resolved, assetProfile, stats, err := runGrounding(ctx, media, objMetadata, rawOntCfg, cat, pf, groundingOptions{
			store:            store,
			verifier:         verifier,
			modelName:        modelName,
			embedder:         config.GenaiRunConfig.GenAIEmbedding,
			embeddingCfg:     embeddingCfg,
			embedCallTimeout: defaultEmbedCallTimeout,
			retryPolicy:      embedRetryPolicy,
			now:              func() time.Time { return time.Now().UTC() },
			logf:             log.Printf,
		})
		if err != nil {
			return "", err
		}

		log.Printf("Grounding: profile=%s (%s) segments=%d assertions=%d rejects=%d failed=%d",
			resolved.ID, assetProfile.Method, stats.segments, stats.assertions, stats.rejects, stats.failed)
		return fmt.Sprintf("profile=%s segments=%d assertions=%d rejects=%d failed=%d run_id=%s",
			resolved.ID, stats.segments, stats.assertions, stats.rejects, stats.failed, assetProfile.RunID), nil
	}
}

func resolveVerifyThinkingLevel(v string) (genai.ThinkingLevel, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "low":
		return genai.ThinkingLevelLow, nil
	case "medium":
		return genai.ThinkingLevelMedium, nil
	case "high":
		return genai.ThinkingLevelHigh, nil
	case "default":
		return "", nil
	default:
		return "", fmt.Errorf("invalid ontology.verify_thinking_level %q: must be \"low\", \"medium\", \"high\", or \"default\"", v)
	}
}

func normalizeOntologyConfig(cfg cloud.Ontology, now time.Time) (cloud.Ontology, error) {
	cfg.Dataset = strings.TrimSpace(cfg.Dataset)
	if cfg.Dataset == "" {
		cfg.Dataset = defaultOntologyDataset
	}
	cfg.RestrictedDataset = strings.TrimSpace(cfg.RestrictedDataset)
	if cfg.RestrictedDataset == "" {
		cfg.RestrictedDataset = defaultRestrictedDataset
	}
	cfg.AssetProfileTable = strings.TrimSpace(cfg.AssetProfileTable)
	if cfg.AssetProfileTable == "" {
		cfg.AssetProfileTable = defaultAssetProfileTable
	}
	cfg.SegmentConceptsTable = strings.TrimSpace(cfg.SegmentConceptsTable)
	if cfg.SegmentConceptsTable == "" {
		cfg.SegmentConceptsTable = defaultSegmentConceptsTable
	}
	cfg.GroundingRejectsTable = strings.TrimSpace(cfg.GroundingRejectsTable)
	if cfg.GroundingRejectsTable == "" {
		cfg.GroundingRejectsTable = defaultGroundingRejectTable
	}
	cfg.CatalogPath = strings.TrimSpace(cfg.CatalogPath)
	if cfg.CatalogPath == "" {
		cfg.CatalogPath = defaultCatalogPath
	}
	cfg.ProfilesPath = strings.TrimSpace(cfg.ProfilesPath)
	if cfg.ProfilesPath == "" {
		cfg.ProfilesPath = defaultProfilesPath
	}
	cfg.VerifyModel = strings.TrimSpace(cfg.VerifyModel)
	if cfg.VerifyModel == "" {
		cfg.VerifyModel = defaultVerifyModelKey
	}
	cfg.VerifyThinkingLevel = strings.ToLower(strings.TrimSpace(cfg.VerifyThinkingLevel))
	if cfg.VerifyThinkingLevel == "" {
		cfg.VerifyThinkingLevel = defaultVerifyThinkingLevel
	}
	if _, err := resolveVerifyThinkingLevel(cfg.VerifyThinkingLevel); err != nil {
		return cloud.Ontology{}, err
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = defaultGroundingConcurrency
	}
	cfg.RunID = strings.TrimSpace(cfg.RunID)
	if cfg.RunID == "" {
		if now.IsZero() {
			now = time.Now().UTC()
		}
		cfg.RunID = now.UTC().Format("20060102T150405Z") + "-" + uuid.NewString()[:8]
	}

	for name, ident := range map[string]string{
		"dataset":                 cfg.Dataset,
		"restricted_dataset":      cfg.RestrictedDataset,
		"asset_profile_table":     cfg.AssetProfileTable,
		"segment_concepts_table":  cfg.SegmentConceptsTable,
		"grounding_rejects_table": cfg.GroundingRejectsTable,
	} {
		if !ontology.ValidBQIdent(ident) {
			return cloud.Ontology{}, fmt.Errorf("invalid ontology.%s identifier %q", name, ident)
		}
	}
	if cfg.Dataset == cfg.RestrictedDataset {
		return cloud.Ontology{}, fmt.Errorf("ontology.restricted_dataset (%q) must differ from ontology.dataset", cfg.RestrictedDataset)
	}
	return cfg, nil
}

// buildVerifyModel returns a fresh QuotaAwareGenerativeAIModel based on the
// configured agent model key with Temperature pinned to 0.0, JSON output, and
// ThinkingLevel set (with ThinkingBudget cleared so Vertex AI accepts it).
// A new wrapper is constructed rather than copying the struct by value because
// QuotaAwareGenerativeAIModel embeds a rate.Limiter (containing a mutex).
func buildVerifyModel(runCfg *common.GenaiRunConfig, modelKey, thinkingLevel string) (*cloud.QuotaAwareGenerativeAIModel, string, error) {
	if runCfg == nil {
		return nil, "", errors.New("genai run config must not be nil")
	}
	tl, err := resolveVerifyThinkingLevel(thinkingLevel)
	if err != nil {
		return nil, "", err
	}
	base, ok := runCfg.AgentModels[modelKey]
	if !ok || base == nil {
		return nil, "", fmt.Errorf("ontology.verify_model %q is not configured in agent_models", modelKey)
	}
	var genCfg genai.GenerateContentConfig
	if base.GenerativeContentConfig != nil {
		genCfg = *base.GenerativeContentConfig
	}
	genCfg.Temperature = genai.Ptr[float32](0.0)
	genCfg.ResponseMIMEType = "application/json"
	genCfg.SystemInstruction = nil
	genCfg.Tools = []*genai.Tool{}
	if tl != "" {
		var tc genai.ThinkingConfig
		if genCfg.ThinkingConfig != nil {
			tc = *genCfg.ThinkingConfig
		}
		tc.ThinkingLevel = tl
		// Vertex AI rejects requests that set both ThinkingLevel and ThinkingBudget.
		tc.ThinkingBudget = nil
		genCfg.ThinkingConfig = &tc
	}

	var (
		modelCfg  cloud.VertexAiLLMModel
		rateLimit int
	)
	if runCfg.CloudConfig != nil {
		modelCfg = runCfg.CloudConfig.AgentModels[modelKey]
		rateLimit = modelCfg.RateLimit
	}
	if rateLimit <= 0 {
		rateLimit = defaultVerifyRateLimit
	}
	modelName := strings.TrimSpace(modelCfg.Model)
	if modelName == "" {
		modelName = base.ModelName
	}
	return cloud.NewQuotaAwareModel(&genCfg, modelName, base.ModelHandle, rateLimit), modelName, nil
}

func datasetForScheme(m ontology.SchemeManifest, cfg cloud.Ontology) (string, error) {
	if cfg.Dataset == cfg.RestrictedDataset {
		return "", fmt.Errorf("ontology.restricted_dataset (%q) must differ from ontology.dataset", cfg.RestrictedDataset)
	}
	switch m.Tier {
	case 1:
		return cfg.Dataset, nil
	case 2:
		if !cfg.IncludeRestricted {
			return "", fmt.Errorf("scheme %s is tier 2 (restricted); set ontology.include_restricted = true to use %q", m.Key(), cfg.RestrictedDataset)
		}
		return cfg.RestrictedDataset, nil
	default:
		return "", fmt.Errorf("scheme %s has unsupported tier %d", m.Key(), m.Tier)
	}
}

func formatMissingConceptsRemediation(m ontology.SchemeManifest) string {
	if strings.TrimSpace(m.DefaultSource) != "" {
		return fmt.Sprintf("go run ./cmd/msctl ontology load -scheme=%s -project=$PROJECT_ID", m.Scheme)
	}
	defName := strings.TrimSpace(m.Options["default_filename"])
	if m.Tier == 2 {
		srcHint := "/tmp/taxonomies/tier2/"
		if defName != "" {
			srcHint += defName
		}
		return fmt.Sprintf("scripts/fetch_taxonomies.sh /tmp/taxonomies --include-tier2 --accept-tier2-license && go run ./cmd/msctl ontology load -scheme=%s -source=%s -include-tier2 -project=$PROJECT_ID", m.Scheme, srcHint)
	}
	srcHint := "/tmp/taxonomies/tier1/"
	if strings.HasPrefix(m.Scheme, "iptc_") && defName != "" {
		srcHint = "/tmp/taxonomies/tier1/iptc/" + defName
	} else if defName != "" {
		srcHint += defName
	}
	return fmt.Sprintf("scripts/fetch_taxonomies.sh /tmp/taxonomies && go run ./cmd/msctl ontology load -scheme=%s -source=%s -project=$PROJECT_ID (or select the bundled_only profile)", m.Scheme, srcHint)
}

// routeProfile selects the ontology profile for media using an optional
// ims_profile_hint GCS metadata value first, then mapping media.Category
// (movie/film -> film; trailer/trailer_comp -> trailer_promo when duration is
// unknown or <= 600s, else film when >= 1800s or base; bundled_only ->
// bundled_only; otherwise base).
func routeProfile(pf *profiles.ProfileFile, media *model.Media, objMetadata map[string]string, now time.Time) (*profiles.ResolvedProfile, ontology.AssetProfile, error) {
	if pf == nil {
		return nil, ontology.AssetProfile{}, errors.New("profiles file must not be nil")
	}
	if media == nil {
		return nil, ontology.AssetProfile{}, errors.New("media must not be nil")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var (
		profileID  string
		method     string
		confidence float64
		evidence   = map[string]any{}
	)

	hint := strings.TrimSpace(objMetadata[profileHintMetadataKey])
	if hint != "" && pf.Has(hint) {
		profileID = hint
		method = "hint"
		confidence = 1.0
		evidence["source"] = "object_metadata"
		evidence["key"] = profileHintMetadataKey
		evidence["value"] = hint
	} else {
		if hint != "" {
			evidence["ignored_hint"] = hint
		}
		method = "category_map"
		evidence["category"] = media.Category
		switch strings.ToLower(strings.TrimSpace(media.Category)) {
		case "movie", "film":
			if pf.Has("film") {
				profileID = "film"
				confidence = 0.8
			}
		case "trailer", "trailer_comp":
			if media.LengthInSeconds > maxTrailerPromoDurationS {
				evidence["duration_guard"] = true
				evidence["duration_s"] = media.LengthInSeconds
				if media.LengthInSeconds >= minLongFormFilmDurationS && pf.Has("film") {
					profileID = "film"
					confidence = 0.6
				} else {
					profileID = "base"
					confidence = 0.5
				}
			} else if pf.Has("trailer_promo") {
				profileID = "trailer_promo"
				confidence = 0.8
			}
		case "bundled_only":
			if pf.Has("bundled_only") {
				profileID = "bundled_only"
				confidence = 0.8
			}
		}
		if profileID == "" {
			profileID = "base"
			confidence = 0.5
		}
	}

	resolved, err := pf.Resolve(profileID)
	if err != nil {
		return nil, ontology.AssetProfile{}, fmt.Errorf("resolving routed profile %q: %w", profileID, err)
	}
	ap := ontology.AssetProfile{
		MediaID:        media.Id,
		ProfileID:      resolved.ID,
		ProfileVersion: resolved.Version,
		Method:         method,
		Confidence:     confidence,
		Evidence:       marshalNullJSON(evidence),
		CreatedAt:      now.UTC(),
	}
	return resolved, ap, nil
}

func runGrounding(
	ctx context.Context,
	media *model.Media,
	objMetadata map[string]string,
	ontCfg cloud.Ontology,
	cat *ontology.Catalog,
	pf *profiles.ProfileFile,
	opts groundingOptions,
) (*profiles.ResolvedProfile, ontology.AssetProfile, groundingStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, ontology.AssetProfile{}, groundingStats{}, err
	}
	if opts.now == nil {
		opts.now = func() time.Time { return time.Now().UTC() }
	}
	if opts.logf == nil {
		opts.logf = log.Printf
	}
	now := opts.now().UTC()

	fixedRunID := strings.TrimSpace(ontCfg.RunID) != ""
	ontCfg, err := normalizeOntologyConfig(ontCfg, now)
	if err != nil {
		return nil, ontology.AssetProfile{}, groundingStats{}, err
	}
	if _, errs := profiles.Lint(pf, cat, profiles.LintOptions{IncludeTier2: ontCfg.IncludeRestricted}); len(errs) > 0 {
		return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf("ontology profile lint failed: %w", errors.Join(errs...))
	}

	resolved, assetProfile, err := routeProfile(pf, media, objMetadata, now)
	if err != nil {
		return nil, ontology.AssetProfile{}, groundingStats{}, err
	}
	assetProfile.RunID = ontCfg.RunID
	if hint := strings.TrimSpace(objMetadata[profileHintMetadataKey]); hint != "" && assetProfile.Method != "hint" {
		opts.logf("Warning: ignoring unknown %s metadata value %q; routed via %s to %q",
			profileHintMetadataKey, hint, assetProfile.Method, resolved.ID)
	}

	type schemeKey struct {
		scheme  string
		version string
	}
	conceptCache := make(map[schemeKey][]ontology.Concept)
	var (
		axes             []axisContext
		needsRetrieveVec bool
	)
	for _, ax := range resolved.Axes {
		if ax.Level != profiles.LevelSegment {
			opts.logf("Warning: axis %q uses level=%q, which is skipped by segment grounding", ax.Axis, ax.Level)
			continue
		}
		manifest, err := cat.Find(ax.Scheme + "@" + ax.SchemeVersion)
		if err != nil {
			return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf("axis %q: %w", ax.Axis, err)
		}
		ds, err := datasetForScheme(manifest, ontCfg)
		if err != nil {
			return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf("axis %q: %w", ax.Axis, err)
		}
		sk := schemeKey{scheme: ax.Scheme, version: ax.SchemeVersion}
		active, loaded := conceptCache[sk]
		if !loaded {
			rows, err := opts.store.LoadActiveConcepts(ctx, ds, ax.Scheme, ax.SchemeVersion)
			if err != nil {
				return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf("loading active concepts for %s@%s from %s: %w", ax.Scheme, ax.SchemeVersion, ds, err)
			}
			active = normalizeActiveConcepts(rows)
			conceptCache[sk] = active
		}

		filtered := active
		var subtreeIDs []string
		if root := strings.TrimSpace(ax.Root); root != "" {
			if len(active) == 0 {
				return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf(
					"axis %q has 0 active concepts for scheme %s in dataset %q; load it first: %s",
					ax.Axis, manifest.Key(), ds, formatMissingConceptsRemediation(manifest),
				)
			}
			filtered = filterSubtree(active, root)
			subtreeIDs = make([]string, len(filtered))
			for i, c := range filtered {
				subtreeIDs[i] = c.ConceptID
			}
			if len(filtered) == 0 {
				return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf("axis %q root %q matched 0 active concepts in %s.%s", ax.Axis, root, ds, manifest.Key())
			}
		} else if len(filtered) == 0 {
			return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf(
				"axis %q has 0 active concepts for scheme %s in dataset %q; load it first: %s",
				ax.Axis, manifest.Key(), ds, formatMissingConceptsRemediation(manifest),
			)
		}

		if ax.Method == profiles.MethodEnum && len(filtered) > profiles.MaxEnumConcepts {
			return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf(
				"axis %q uses method %q on %s with %d active concepts (max %d; switch to method %q)",
				ax.Axis, profiles.MethodEnum, manifest.Key(), len(filtered), profiles.MaxEnumConcepts, profiles.MethodRetrieveVerify,
			)
		}

		byID := make(map[string]ontology.Concept, len(filtered))
		for _, c := range filtered {
			byID[c.ConceptID] = c
		}
		ac := axisContext{
			axis:       ax,
			dataset:    ds,
			tier:       manifest.Tier,
			concepts:   filtered,
			byID:       byID,
			subtreeIDs: subtreeIDs,
		}
		if ax.Method == profiles.MethodRetrieveVerify {
			ac.lexIndex = buildLexicalIndex(filtered)
			needsRetrieveVec = true
		}
		axes = append(axes, ac)
	}

	var segEmbeddings map[int][]float64
	if needsRetrieveVec {
		segEmbeddings, err = opts.store.LoadSegmentEmbeddings(ctx, media.Id, opts.embeddingCfg.Model, int(opts.embeddingCfg.OutputDimensionality))
		if err != nil {
			return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf("loading segment embeddings for %s: %w", media.Id, err)
		}
	}

	var segs []*model.Segment
	for _, s := range media.Segments {
		if s != nil {
			segs = append(segs, s)
		}
	}

	var (
		mu         sync.Mutex
		assertions []ontology.SegmentConcept
		rejects    []ontology.GroundingReject
		failedCnt  atomic.Int64
	)

	if len(segs) > 0 && len(axes) > 0 {
		policy := opts.retryPolicy
		if policy.Initial <= 0 && policy.Max <= 0 && policy.Budget <= 0 && policy.MaxAttempts <= 0 {
			policy = embedRetryPolicy
		}
		embedTimeout := opts.embedCallTimeout
		if embedTimeout <= 0 {
			embedTimeout = defaultEmbedCallTimeout
		}
		limiter := embedLimiter(opts.embeddingCfg.MaxRequestsPerMinute, ontCfg.Concurrency)

		jobs := make(chan *model.Segment, len(segs))
		for _, s := range segs {
			jobs <- s
		}
		close(jobs)

		workers := min(ontCfg.Concurrency, len(segs))
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for seg := range jobs {
					if ctx.Err() != nil {
						return
					}
					segAssertions, segRejects, failed := groundOneSegment(
						ctx, media.Id, resolved.ID, seg, axes, segEmbeddings,
						ontCfg.RunID, opts.modelName, opts.embeddingCfg, opts.embedder,
						limiter, embedTimeout, policy, opts.store, opts.verifier, now, opts.logf,
					)
					if ctx.Err() != nil {
						return
					}
					if failed {
						failedCnt.Add(1)
					}
					if len(segAssertions) > 0 || len(segRejects) > 0 {
						mu.Lock()
						assertions = append(assertions, segAssertions...)
						rejects = append(rejects, segRejects...)
						mu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return nil, ontology.AssetProfile{}, groundingStats{}, err
		}
		if int(failedCnt.Load()) == len(segs) {
			return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf(
				"all %d segment(s) failed grounding; nothing persisted", len(segs),
			)
		}
	}

	sort.Slice(assertions, func(i, j int) bool {
		if assertions[i].SequenceNumber != assertions[j].SequenceNumber {
			return assertions[i].SequenceNumber < assertions[j].SequenceNumber
		}
		if assertions[i].Axis != assertions[j].Axis {
			return assertions[i].Axis < assertions[j].Axis
		}
		if assertions[i].Confidence != assertions[j].Confidence {
			return assertions[i].Confidence > assertions[j].Confidence
		}
		return assertions[i].ConceptID < assertions[j].ConceptID
	})
	sort.Slice(rejects, func(i, j int) bool {
		if rejects[i].SequenceNumber != rejects[j].SequenceNumber {
			return rejects[i].SequenceNumber < rejects[j].SequenceNumber
		}
		if rejects[i].Axis != rejects[j].Axis {
			return rejects[i].Axis < rejects[j].Axis
		}
		if rejects[i].Reason != rejects[j].Reason {
			return rejects[i].Reason < rejects[j].Reason
		}
		return rejects[i].Payload.JSONVal < rejects[j].Payload.JSONVal
	})

	if err := opts.store.CommitGroundingRun(ctx, groundingCommitRequest{
		MediaID:      media.Id,
		RunID:        ontCfg.RunID,
		ReplaceRun:   fixedRunID,
		AssetProfile: assetProfile,
		Assertions:   assertions,
		Rejects:      rejects,
	}); err != nil {
		return nil, ontology.AssetProfile{}, groundingStats{}, fmt.Errorf("committing grounding run: %w", err)
	}

	stats := groundingStats{
		segments:   len(segs),
		assertions: len(assertions),
		rejects:    len(rejects),
		failed:     int(failedCnt.Load()),
	}
	return resolved, assetProfile, stats, nil
}

func groundOneSegment(
	ctx context.Context,
	mediaID, profileID string,
	seg *model.Segment,
	axes []axisContext,
	segEmbeddings map[int][]float64,
	runID, modelName string,
	embeddingCfg cloud.VertexAiEmbeddingModel,
	embedder contentEmbedder,
	limiter *rate.Limiter,
	embedTimeout time.Duration,
	retryPolicy cloud.RetryPolicy,
	store groundingStore,
	verifier segmentVerifier,
	now time.Time,
	logf func(string, ...any),
) ([]ontology.SegmentConcept, []ontology.GroundingReject, bool) {
	var (
		vecLoaded bool
		segVec    []float64
		vecErr    error
	)
	getSegVector := func() ([]float64, error) {
		if vecLoaded {
			return segVec, vecErr
		}
		vecLoaded = true
		if existing := segEmbeddings[seg.SequenceNumber]; len(existing) > 0 {
			segVec = existing
			return segVec, nil
		}
		script := strings.TrimSpace(seg.Script)
		if script == "" || embedder == nil {
			return nil, nil
		}
		var values []float32
		vecErr = retryPolicy.Do(ctx, func(rctx context.Context) error {
			if werr := limiter.Wait(rctx); werr != nil {
				return werr
			}
			callCtx, cancel := context.WithTimeout(rctx, embedTimeout)
			resp, err := embedder.EmbedContent(callCtx, embeddingCfg.Model, []*genai.Content{genai.NewContentFromText(script, genai.RoleUser)}, embeddingCfg.EmbedContentConfig())
			cancel()
			if err != nil {
				return err
			}
			if resp == nil || len(resp.Embeddings) == 0 || resp.Embeddings[0] == nil || len(resp.Embeddings[0].Values) == 0 {
				return cloud.ErrEmptyResponse
			}
			values = resp.Embeddings[0].Values
			return nil
		})
		if vecErr != nil {
			return nil, vecErr
		}
		if expected := int(embeddingCfg.OutputDimensionality); expected > 0 && len(values) != expected {
			vecErr = fmt.Errorf("fallback embedding returned %d dimensions, want %d", len(values), expected)
			return nil, vecErr
		}
		segVec = make([]float64, len(values))
		for i, v := range values {
			segVec[i] = float64(v)
		}
		return segVec, nil
	}

	segText := seg.Script
	if strings.TrimSpace(seg.Transcript) != "" {
		segText = segText + "\n" + seg.Transcript
	}

	candidatesByAxis := make(map[string][]ontology.Concept, len(axes))
	candidateSets := make(map[string]map[string]struct{}, len(axes))
	activeAxes := make([]profiles.AxisConfig, 0, len(axes))
	var (
		rejects           []ontology.GroundingReject
		eligibleAxes      int
		retrievalFailures int
	)

	for _, ax := range axes {
		if len(ax.concepts) == 0 {
			continue
		}
		eligibleAxes++
		var cands []ontology.Concept
		switch ax.axis.Method {
		case profiles.MethodEnum:
			cands = ax.concepts
		case profiles.MethodRetrieveVerify:
			vec, err := getSegVector()
			if err != nil {
				if ctx.Err() != nil {
					return nil, nil, false
				}
				retrievalFailures++
				logf("Warning: segment %d axis %q embedding fallback failed: %v", seg.SequenceNumber, ax.axis.Axis, err)
				rejects = append(rejects, ontology.GroundingReject{
					MediaID:        mediaID,
					SequenceNumber: seg.SequenceNumber,
					Axis:           ax.axis.Axis,
					Reason:         rejectReasonCandidateRetrievalErr,
					Payload:        marshalNullJSON(map[string]string{"error": err.Error()}),
					RunID:          runID,
					CreatedAt:      now,
				})
				continue
			}
			seen := make(map[string]bool)
			if len(vec) > 0 {
				hits, err := store.VectorSearchConcepts(ctx, conceptSearchRequest{
					Dataset:       ax.dataset,
					Scheme:        ax.axis.Scheme,
					SchemeVersion: ax.axis.SchemeVersion,
					ModelName:     embeddingCfg.Model,
					Dims:          len(vec),
					Vector:        vec,
					Root:          strings.TrimSpace(ax.axis.Root),
					SubtreeIDs:    ax.subtreeIDs,
					TopK:          ax.axis.TopK,
				})
				if err != nil {
					if ctx.Err() != nil {
						return nil, nil, false
					}
					retrievalFailures++
					logf("Warning: segment %d axis %q vector search failed: %v", seg.SequenceNumber, ax.axis.Axis, err)
					rejects = append(rejects, ontology.GroundingReject{
						MediaID:        mediaID,
						SequenceNumber: seg.SequenceNumber,
						Axis:           ax.axis.Axis,
						Reason:         rejectReasonCandidateRetrievalErr,
						Payload:        marshalNullJSON(map[string]string{"error": err.Error()}),
						RunID:          runID,
						CreatedAt:      now,
					})
					continue
				}
				for _, id := range hits {
					if seen[id] {
						continue
					}
					c, ok := ax.byID[id]
					if !ok || c.Status != ontology.StatusActive {
						continue
					}
					seen[id] = true
					cands = append(cands, c)
				}
			}
			totalCap := max(maxRetrieveCandidates, ax.axis.TopK)
			if extraAllowed := min(maxLexicalExtra, totalCap-len(cands)); extraAllowed > 0 {
				lex := lexicalMatches(segText, ax.lexIndex, seen, extraAllowed)
				cands = append(cands, lex...)
			}
		}
		if len(cands) == 0 {
			continue
		}
		candidatesByAxis[ax.axis.Axis] = cands
		idSet := make(map[string]struct{}, len(cands))
		for _, c := range cands {
			idSet[c.ConceptID] = struct{}{}
		}
		candidateSets[ax.axis.Axis] = idSet
		activeAxes = append(activeAxes, ax.axis)
	}

	if len(activeAxes) == 0 {
		allRetrievalFailed := eligibleAxes > 0 && retrievalFailures == eligibleAxes
		return nil, rejects, allRetrievalFailed
	}

	schema := buildVerifySchema(activeAxes, candidatesByAxis)
	schemaBytes, _ := json.Marshal(schema)
	schemaHash := shortSHA256(schemaBytes)
	prompt := buildVerifyPrompt(seg, activeAxes, candidatesByAxis)
	promptHash := shortSHA256([]byte(verifySystemInstruction + "\n" + prompt))

	rawResp, err := verifier.Verify(ctx, verifySystemInstruction, prompt, schema)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, false
		}
		logf("Warning: segment %d verify call failed: %v", seg.SequenceNumber, err)
		rejects = append(rejects, ontology.GroundingReject{
			MediaID:        mediaID,
			SequenceNumber: seg.SequenceNumber,
			Reason:         rejectReasonVerifyCallFailed,
			Payload:        marshalNullJSON(map[string]string{"error": err.Error()}),
			RunID:          runID,
			CreatedAt:      now,
		})
		return nil, rejects, true
	}

	assertions, valRejects := validateVerifyResponse(
		rawResp, mediaID, profileID, seg, axes, candidateSets,
		modelName, promptHash, schemaHash, runID, now,
	)
	rejects = append(rejects, valRejects...)
	invalidJSON := len(valRejects) == 1 && valRejects[0].Reason == rejectReasonInvalidJSON
	if invalidJSON {
		logf("Warning: segment %d verify response was invalid JSON", seg.SequenceNumber)
	}
	return assertions, rejects, invalidJSON
}

func normalizeActiveConcepts(rows []ontology.Concept) []ontology.Concept {
	seen := make(map[string]struct{}, len(rows))
	out := make([]ontology.Concept, 0, len(rows))
	for _, c := range rows {
		if c.Status != ontology.StatusActive || c.ConceptID == "" {
			continue
		}
		if _, dup := seen[c.ConceptID]; dup {
			continue
		}
		seen[c.ConceptID] = struct{}{}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ConceptID < out[j].ConceptID })
	return out
}

// filterSubtree returns the subset of concepts rooted at root. Because
// pkg/ontology populates Concept.Broader with parent concept IDs and
// Concept.Path with root-to-self PrefLabel values, filterSubtree walks Broader
// transitively when root matches a concept_id (cycle-safe) and also matches
// concepts whose Path contains root directly. Returns empty when nothing
// matches (fail-closed).
func filterSubtree(concepts []ontology.Concept, root string) []ontology.Concept {
	root = strings.TrimSpace(root)
	if root == "" {
		return concepts
	}
	byID := make(map[string]struct{}, len(concepts))
	children := make(map[string][]string)
	for _, c := range concepts {
		byID[c.ConceptID] = struct{}{}
		for _, b := range c.Broader {
			if b != "" {
				children[b] = append(children[b], c.ConceptID)
			}
		}
	}
	included := make(map[string]struct{})
	if _, ok := byID[root]; ok {
		queue := []string{root}
		included[root] = struct{}{}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, ch := range children[cur] {
				if _, seen := included[ch]; seen {
					continue
				}
				included[ch] = struct{}{}
				queue = append(queue, ch)
			}
		}
	}
	var out []ontology.Concept
	for _, c := range concepts {
		if _, ok := included[c.ConceptID]; ok || slices.Contains(c.Path, root) {
			out = append(out, c)
		}
	}
	return out
}

func tokenizeLexical(s string) []string {
	var tokens []string
	seen := make(map[string]struct{})
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := cur.String()
		cur.Reset()
		if len([]rune(tok)) < 3 {
			return
		}
		if _, stop := lexicalStopwords[tok]; stop {
			return
		}
		if _, dup := seen[tok]; dup {
			return
		}
		seen[tok] = struct{}{}
		tokens = append(tokens, tok)
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func buildLexicalIndex(concepts []ontology.Concept) []conceptTokens {
	idx := make([]conceptTokens, 0, len(concepts))
	for _, c := range concepts {
		var labels [][]string
		if toks := tokenizeLexical(c.PrefLabel); len(toks) > 0 {
			labels = append(labels, toks)
		}
		for _, alt := range c.AltLabels {
			if toks := tokenizeLexical(alt); len(toks) > 0 {
				labels = append(labels, toks)
			}
		}
		if len(labels) > 0 {
			idx = append(idx, conceptTokens{concept: c, labels: labels})
		}
	}
	return idx
}

func lexicalMatches(text string, index []conceptTokens, exclude map[string]bool, limit int) []ontology.Concept {
	if limit <= 0 || len(index) == 0 {
		return nil
	}
	textToks := tokenizeLexical(text)
	if len(textToks) == 0 {
		return nil
	}
	textSet := make(map[string]struct{}, len(textToks))
	for _, t := range textToks {
		textSet[t] = struct{}{}
	}

	type scored struct {
		concept ontology.Concept
		score   int
	}
	var matches []scored
	for _, item := range index {
		if exclude[item.concept.ConceptID] {
			continue
		}
		best := 0
		for _, labelToks := range item.labels {
			hits := 0
			for _, lt := range labelToks {
				if _, ok := textSet[lt]; ok {
					hits++
				}
			}
			if hits == 0 {
				continue
			}
			s := hits
			if hits == len(labelToks) {
				s += len(labelToks)
			}
			if s > best {
				best = s
			}
		}
		if best > 0 {
			matches = append(matches, scored{concept: item.concept, score: best})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].concept.ConceptID < matches[j].concept.ConceptID
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]ontology.Concept, len(matches))
	for i, m := range matches {
		out[i] = m.concept
	}
	return out
}

func buildVerifySchema(axes []profiles.AxisConfig, candidatesByAxis map[string][]ontology.Concept) *genai.Schema {
	props := make(map[string]*genai.Schema, len(axes))
	required := make([]string, 0, len(axes))
	for _, ax := range axes {
		cands := candidatesByAxis[ax.Axis]
		if len(cands) == 0 {
			continue
		}
		enumIDs := make([]string, len(cands))
		for i, c := range cands {
			enumIDs[i] = c.ConceptID
		}
		props[ax.Axis] = &genai.Schema{
			Type: "array",
			Items: &genai.Schema{
				Type: "object",
				Properties: map[string]*genai.Schema{
					"concept_id": {Type: "string", Enum: enumIDs},
					"confidence": {Type: "number"},
					"evidence":   {Type: "string"},
				},
				Required: []string{"concept_id", "confidence", "evidence"},
			},
		}
		required = append(required, ax.Axis)
	}
	return &genai.Schema{
		Type:       "object",
		Properties: props,
		Required:   required,
	}
}

func buildVerifyPrompt(seg *model.Segment, axes []profiles.AxisConfig, candidatesByAxis map[string][]ontology.Concept) string {
	var b strings.Builder
	b.WriteString("Assign controlled-vocabulary concepts supported by the video segment below.\n")
	b.WriteString("Rules:\n")
	b.WriteString("- For each axis, choose at most max_picks concept_ids strictly from that axis's candidate list.\n")
	b.WriteString("- Return an empty array [] for an axis if no candidate is clearly supported; never guess on fleeting mentions.\n")
	b.WriteString("- Set confidence in [0.0, 1.0] and include a brief evidence snippet citing supporting text from the segment.\n\n")
	fmt.Fprintf(&b, "Segment %d (%s - %s):\n", seg.SequenceNumber, seg.Start, seg.End)
	fmt.Fprintf(&b, "Script: %s\n", strings.TrimSpace(seg.Script))
	if tr := strings.TrimSpace(seg.Transcript); tr != "" {
		fmt.Fprintf(&b, "Transcript: %s\n", tr)
	}
	for _, ax := range axes {
		cands := candidatesByAxis[ax.Axis]
		if len(cands) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\nAxis: %s (scheme=%s@%s, max_picks=%d, min_confidence=%.2f)\n",
			ax.Axis, ax.Scheme, ax.SchemeVersion, ax.MaxPicks, ax.EffectiveMinConfidence())
		for _, c := range cands {
			def := truncateRunes(collapseSpaces(c.Definition), maxDefinitionRunes)
			if def != "" {
				fmt.Fprintf(&b, "- %s | %s | %s\n", c.ConceptID, collapseSpaces(c.PrefLabel), def)
			} else {
				fmt.Fprintf(&b, "- %s | %s\n", c.ConceptID, collapseSpaces(c.PrefLabel))
			}
		}
	}
	return b.String()
}

// stripMarkdownCodeFence removes a leading ```[lang] and trailing ``` Markdown
// code fence if present. Unclosed fences are returned untouched so JSON
// unmarshaling fails closed.
func stripMarkdownCodeFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	rest := trimmed[3:]
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		return trimmed
	}
	rest = strings.TrimSpace(rest[nl+1:])
	if !strings.HasSuffix(rest, "```") {
		return trimmed
	}
	return strings.TrimSpace(rest[:len(rest)-3])
}

// validateVerifyResponse parses and validates a model verification response
// fail-closed. Invalid concept IDs, out-of-range confidences, below-threshold
// scores, and malformed JSON are recorded in grounding_rejects; no default
// value is ever written for an empty or rejected axis.
func validateVerifyResponse(
	rawJSON string,
	mediaID, profileID string,
	seg *model.Segment,
	axes []axisContext,
	candidateSets map[string]map[string]struct{},
	modelName, promptHash, schemaHash, runID string,
	now time.Time,
) ([]ontology.SegmentConcept, []ontology.GroundingReject) {
	cleaned := stripMarkdownCodeFence(rawJSON)
	var parsed map[string][]verifyPick
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil || parsed == nil {
		errMsg := "response JSON was null"
		if err != nil {
			errMsg = err.Error()
		}
		return nil, []ontology.GroundingReject{{
			MediaID:        mediaID,
			SequenceNumber: seg.SequenceNumber,
			Reason:         rejectReasonInvalidJSON,
			Payload: marshalNullJSON(map[string]string{
				"error": errMsg,
				"raw":   truncateRunes(rawJSON, maxRejectRawRunes),
			}),
			RunID:     runID,
			CreatedAt: now,
		}}
	}

	var (
		assertions []ontology.SegmentConcept
		rejects    []ontology.GroundingReject
	)
	for _, ax := range axes {
		candSet := candidateSets[ax.axis.Axis]
		if len(candSet) == 0 {
			continue
		}
		minConf := ax.axis.EffectiveMinConfidence()
		picks := parsed[ax.axis.Axis]
		bestByID := make(map[string]verifyPick, len(picks))
		for _, pick := range picks {
			_, inCands := candSet[pick.ConceptID]
			concept, inScheme := ax.byID[pick.ConceptID]
			if !inCands || !inScheme || concept.Status != ontology.StatusActive {
				rejects = append(rejects, ontology.GroundingReject{
					MediaID:        mediaID,
					SequenceNumber: seg.SequenceNumber,
					Axis:           ax.axis.Axis,
					Reason:         rejectReasonUnknownConceptID,
					Payload: marshalNullJSON(map[string]any{
						"concept_id": pick.ConceptID,
						"confidence": safeJSONFloat(pick.Confidence),
						"evidence":   pick.Evidence,
					}),
					RunID:     runID,
					CreatedAt: now,
				})
				continue
			}
			if math.IsNaN(pick.Confidence) || math.IsInf(pick.Confidence, 0) || pick.Confidence < 0 || pick.Confidence > 1 {
				rejects = append(rejects, ontology.GroundingReject{
					MediaID:        mediaID,
					SequenceNumber: seg.SequenceNumber,
					Axis:           ax.axis.Axis,
					Reason:         rejectReasonInvalidConfidence,
					Payload: marshalNullJSON(map[string]any{
						"concept_id": pick.ConceptID,
						"confidence": safeJSONFloat(pick.Confidence),
						"evidence":   pick.Evidence,
					}),
					RunID:     runID,
					CreatedAt: now,
				})
				continue
			}
			if pick.Confidence < minConf {
				rejects = append(rejects, ontology.GroundingReject{
					MediaID:        mediaID,
					SequenceNumber: seg.SequenceNumber,
					Axis:           ax.axis.Axis,
					Reason:         rejectReasonBelowConfidence,
					Payload: marshalNullJSON(map[string]any{
						"concept_id":     pick.ConceptID,
						"confidence":     pick.Confidence,
						"min_confidence": minConf,
						"evidence":       pick.Evidence,
					}),
					RunID:     runID,
					CreatedAt: now,
				})
				continue
			}
			if prev, exists := bestByID[pick.ConceptID]; !exists || pick.Confidence > prev.Confidence {
				bestByID[pick.ConceptID] = pick
			}
		}

		kept := make([]verifyPick, 0, len(bestByID))
		for _, p := range bestByID {
			kept = append(kept, p)
		}
		sort.Slice(kept, func(i, j int) bool {
			if kept[i].Confidence != kept[j].Confidence {
				return kept[i].Confidence > kept[j].Confidence
			}
			return kept[i].ConceptID < kept[j].ConceptID
		})
		if len(kept) > ax.axis.MaxPicks {
			kept = kept[:ax.axis.MaxPicks]
		}
		for _, p := range kept {
			assertions = append(assertions, ontology.SegmentConcept{
				MediaID:        mediaID,
				SequenceNumber: seg.SequenceNumber,
				ProfileID:      profileID,
				Axis:           ax.axis.Axis,
				Scheme:         ax.axis.Scheme,
				SchemeVersion:  ax.axis.SchemeVersion,
				ConceptID:      p.ConceptID,
				StartTC:        seg.Start,
				EndTC:          seg.End,
				Confidence:     p.Confidence,
				Evidence:       marshalNullJSON(map[string]string{"snippet": p.Evidence}),
				Method:         ax.axis.Method,
				Model:          modelName,
				PromptHash:     promptHash,
				SchemaHash:     schemaHash,
				RunID:          runID,
				CreatedAt:      now,
			})
		}
	}
	return assertions, rejects
}

func safeJSONFloat(f float64) any {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Sprint(f)
	}
	return f
}

func marshalNullJSON(v any) bigquery.NullJSON {
	b, err := json.Marshal(v)
	if err != nil {
		return bigquery.NullJSON{}
	}
	return bigquery.NullJSON{JSONVal: string(b), Valid: true}
}

func shortSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:shortHashHexLen]
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func formatFloatVectorLiteral(vec []float64) (string, error) {
	parts := make([]string, len(vec))
	for i, v := range vec {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return "", fmt.Errorf("embedding vector contains non-finite value at index %d", i)
		}
		parts[i] = strconv.FormatFloat(v, 'f', -1, 64)
	}
	return strings.Join(parts, ","), nil
}

// timeoutContentGenerator wraps a ContentGenerator with a per-attempt deadline
// applied inside cloud.GenerateMultiModalResponse's retry policy.
type timeoutContentGenerator struct {
	inner   cloud.ContentGenerator
	timeout time.Duration
}

func (t *timeoutContentGenerator) GenerateContent(ctx context.Context, systemInstruction, cacheName string, contents []*genai.Content, outputSchema *genai.Schema) (*genai.GenerateContentResponse, error) {
	if t.timeout <= 0 {
		return t.inner.GenerateContent(ctx, systemInstruction, cacheName, contents, outputSchema)
	}
	callCtx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.inner.GenerateContent(callCtx, systemInstruction, cacheName, contents, outputSchema)
}

type geminiSegmentVerifier struct {
	model       cloud.ContentGenerator
	counters    *common.GenAICounter
	callTimeout time.Duration
}

func (g *geminiSegmentVerifier) Verify(ctx context.Context, systemInstruction, prompt string, schema *genai.Schema) (string, error) {
	timeout := g.callTimeout
	if timeout <= 0 {
		timeout = defaultVerifyCallTimeout
	}
	return cloud.GenerateMultiModalResponse(
		ctx,
		g.counters.InputCounter,
		g.counters.OutputCounter,
		g.counters.RetryCounter,
		&timeoutContentGenerator{inner: g.model, timeout: timeout},
		systemInstruction,
		"",
		[]*genai.Content{genai.NewContentFromText(prompt, genai.RoleUser)},
		schema,
	)
}

type bqGroundingStore struct {
	client                *bigquery.Client
	mediaDataset          string
	embeddingTable        string
	assetProfileTable     string
	segmentConceptsTable  string
	groundingRejectsTable string
}

func (s *bqGroundingStore) fqn(dataset, table string) string {
	return ontology.BQFQN(s.client, dataset, table)
}

func (s *bqGroundingStore) LoadActiveConcepts(ctx context.Context, dataset, scheme, schemeVersion string) ([]ontology.Concept, error) {
	q := s.client.Query(fmt.Sprintf(qryLoadActiveConcepts, s.fqn(dataset, "concepts")))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "scheme", Value: scheme},
		{Name: "scheme_version", Value: schemeVersion},
	}
	it, err := q.Read(ctx)
	if err != nil {
		return nil, err
	}
	var out []ontology.Concept
	for {
		var row struct {
			ConceptID  string              `bigquery:"concept_id"`
			PrefLabel  bigquery.NullString `bigquery:"pref_label"`
			AltLabels  []string            `bigquery:"alt_labels"`
			Definition bigquery.NullString `bigquery:"definition"`
			Broader    []string            `bigquery:"broader"`
			Path       []string            `bigquery:"path"`
			Status     bigquery.NullString `bigquery:"status"`
		}
		err := it.Next(&row)
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		out = append(out, ontology.Concept{
			Scheme:        scheme,
			SchemeVersion: schemeVersion,
			ConceptID:     row.ConceptID,
			PrefLabel:     row.PrefLabel.StringVal,
			AltLabels:     row.AltLabels,
			Definition:    row.Definition.StringVal,
			Broader:       row.Broader,
			Path:          row.Path,
			Status:        row.Status.StringVal,
		})
	}
	return out, nil
}

func (s *bqGroundingStore) LoadSegmentEmbeddings(ctx context.Context, mediaID, modelName string, dims int) (map[int][]float64, error) {
	fqn := s.fqn(s.mediaDataset, s.embeddingTable)
	var q *bigquery.Query
	if dims > 0 {
		q = s.client.Query(fmt.Sprintf(qryLoadSegmentEmbeddings, fqn))
		q.Parameters = []bigquery.QueryParameter{
			{Name: "media_id", Value: mediaID},
			{Name: "model_name", Value: modelName},
			{Name: "dims", Value: dims},
		}
	} else {
		q = s.client.Query(fmt.Sprintf(qryLoadSegmentEmbeddingsAnyDims, fqn))
		q.Parameters = []bigquery.QueryParameter{
			{Name: "media_id", Value: mediaID},
			{Name: "model_name", Value: modelName},
		}
	}
	it, err := q.Read(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int][]float64)
	for {
		var row struct {
			SequenceNumber int       `bigquery:"sequence_number"`
			Embeddings     []float64 `bigquery:"embeddings"`
		}
		err := it.Next(&row)
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(row.Embeddings) > 0 {
			out[row.SequenceNumber] = row.Embeddings
		}
	}
	return out, nil
}

func (s *bqGroundingStore) VectorSearchConcepts(ctx context.Context, req conceptSearchRequest) ([]string, error) {
	vecLiteral, err := formatFloatVectorLiteral(req.Vector)
	if err != nil {
		return nil, err
	}
	fqn := s.fqn(req.Dataset, "concepts")
	params := []bigquery.QueryParameter{
		{Name: "scheme", Value: req.Scheme},
		{Name: "scheme_version", Value: req.SchemeVersion},
		{Name: "model_name", Value: req.ModelName},
		{Name: "dims", Value: req.Dims},
	}
	var sqlText string
	if req.Root != "" {
		subtreeIDs := req.SubtreeIDs
		if subtreeIDs == nil {
			subtreeIDs = []string{}
		}
		sqlText = fmt.Sprintf(qryConceptKnnWithRoot, fqn, vecLiteral, req.TopK)
		params = append(params, bigquery.QueryParameter{Name: "subtree_ids", Value: subtreeIDs})
	} else {
		sqlText = fmt.Sprintf(qryConceptKnn, fqn, vecLiteral, req.TopK)
	}
	q := s.client.Query(sqlText)
	q.Parameters = params
	it, err := q.Read(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for {
		var row struct {
			ConceptID string `bigquery:"concept_id"`
		}
		err := it.Next(&row)
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		ids = append(ids, row.ConceptID)
	}
	return ids, nil
}

// CommitGroundingRun loads asset_profile, segment_concepts, and
// grounding_rejects into temporary 1-hour staging tables via NDJSON load jobs
// and commits all three in one BigQuery multi-statement transaction. When
// req.ReplaceRun is true (fixed ontology.run_id), any prior rows for
// (media_id, run_id) are deleted inside the same transaction first.
func (s *bqGroundingStore) CommitGroundingRun(ctx context.Context, req groundingCommitRequest) error {
	location := ontology.BQDatasetLocation(ctx, s.client, s.mediaDataset)

	apData, err := ontology.MarshalAssetProfilesNDJSON([]ontology.AssetProfile{req.AssetProfile})
	if err != nil {
		return err
	}
	apStaged, err := ontology.StageBQNDJSON(ctx, s.client, s.mediaDataset, s.assetProfileTable, groundingStagePrefix, location, apData)
	if err != nil {
		return err
	}
	defer apStaged.Cleanup()

	var scStaged ontology.StagedTable
	if len(req.Assertions) > 0 {
		scData, err := ontology.MarshalSegmentConceptsNDJSON(req.Assertions)
		if err != nil {
			return err
		}
		scStaged, err = ontology.StageBQNDJSON(ctx, s.client, s.mediaDataset, s.segmentConceptsTable, groundingStagePrefix, location, scData)
		if err != nil {
			return err
		}
		defer scStaged.Cleanup()
	}

	var grStaged ontology.StagedTable
	if len(req.Rejects) > 0 {
		grData, err := ontology.MarshalGroundingRejectsNDJSON(req.Rejects)
		if err != nil {
			return err
		}
		grStaged, err = ontology.StageBQNDJSON(ctx, s.client, s.mediaDataset, s.groundingRejectsTable, groundingStagePrefix, location, grData)
		if err != nil {
			return err
		}
		defer grStaged.Cleanup()
	}

	var (
		stmts  []string
		params []bigquery.QueryParameter
	)
	if req.ReplaceRun {
		stmts = append(stmts,
			fmt.Sprintf("DELETE FROM `%s` WHERE media_id = @media_id AND run_id = @run_id", s.fqn(s.mediaDataset, s.assetProfileTable)),
			fmt.Sprintf("DELETE FROM `%s` WHERE media_id = @media_id AND run_id = @run_id", s.fqn(s.mediaDataset, s.segmentConceptsTable)),
			fmt.Sprintf("DELETE FROM `%s` WHERE media_id = @media_id AND run_id = @run_id", s.fqn(s.mediaDataset, s.groundingRejectsTable)),
		)
		params = []bigquery.QueryParameter{
			{Name: "media_id", Value: req.MediaID},
			{Name: "run_id", Value: req.RunID},
		}
	}
	stmts = append(stmts, fmt.Sprintf("INSERT INTO `%s` (%s) SELECT %s FROM `%s`",
		s.fqn(s.mediaDataset, s.assetProfileTable), apStaged.Columns, apStaged.Columns, s.fqn(s.mediaDataset, apStaged.TableID)))
	if scStaged.TableID != "" {
		stmts = append(stmts, fmt.Sprintf("INSERT INTO `%s` (%s) SELECT %s FROM `%s`",
			s.fqn(s.mediaDataset, s.segmentConceptsTable), scStaged.Columns, scStaged.Columns, s.fqn(s.mediaDataset, scStaged.TableID)))
	}
	if grStaged.TableID != "" {
		stmts = append(stmts, fmt.Sprintf("INSERT INTO `%s` (%s) SELECT %s FROM `%s`",
			s.fqn(s.mediaDataset, s.groundingRejectsTable), grStaged.Columns, grStaged.Columns, s.fqn(s.mediaDataset, grStaged.TableID)))
	}
	return ontology.RunBQTransaction(ctx, s.client, location, stmts, params)
}
