// Copyright 2024 Google, LLC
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
//
// Author: rrmcguinness (Ryan McGuinness)
//         jaycherian (Jay Cherian)
//         kingman (Charlie Wang)

package cloud

import (
	"text/template"

	"google.golang.org/genai"
)

// DefaultSafetySettings Default System Settings for GenAI agents
var DefaultSafetySettings = []*genai.SafetySetting{
	{
		Category:  genai.HarmCategoryDangerousContent,
		Threshold: genai.HarmBlockThresholdBlockNone,
	},
	{
		Category:  genai.HarmCategoryHarassment,
		Threshold: genai.HarmBlockThresholdBlockNone,
	},
	{
		Category:  genai.HarmCategoryHateSpeech,
		Threshold: genai.HarmBlockThresholdBlockNone,
	},
	{
		Category:  genai.HarmCategorySexuallyExplicit,
		Threshold: genai.HarmBlockThresholdBlockNone,
	},
}

// BigQueryDataSource represents the configuration for a BigQuery data source.
type BigQueryDataSource struct {
	DatasetName        string `toml:"dataset"`              // The name of the BigQuery dataset.
	MediaTable         string `toml:"media_table"`          // The name of the BigQuery table containing media information.
	EmbeddingTable     string `toml:"embedding_table"`      // The name of the BigQuery table containing embedding vectors.
	ShotEmbeddingTable string `toml:"shot_embedding_table"` // The name of the BigQuery table containing shot embedding vectors.
}

// PromptTemplates holds the templates for different types of prompts.
type PromptTemplates struct {
	SystemInstructions string `toml:"system_instructions"` // The system instructions for the LLM.
	SummaryPrompt      string `toml:"summary"`             // The template for generating summaries.
	SegmentPrompt      string `toml:"segment"`             // The template for generating segment descriptions.
}

// PromptTemplate holds the templates for generating summaries and segments.
type PromptTemplate struct {
	SystemInstructions string
	SummaryPrompt      *template.Template
	SegmentPrompt      *template.Template
}

// VertexAiEmbeddingModel represents the configuration for a Vertex AI embedding model.
type VertexAiEmbeddingModel struct {
	Model                string `toml:"model"`                   // The name of the Vertex AI embedding model.
	MaxRequestsPerMinute int    `toml:"max_requests_per_minute"` // The maximum number of requests allowed per minute.
	// OutputDimensionality optionally truncates the embedding vector (Matryoshka
	// representation). 0 means "model default" (e.g. 3072 for gemini-embedding-2).
	// Query and document embeddings must use the same model and dimensionality.
	OutputDimensionality int32 `toml:"output_dimensionality"`
}

// EmbedContentConfig returns the request config for this embedding model, or
// nil when no override is configured.
func (m VertexAiEmbeddingModel) EmbedContentConfig() *genai.EmbedContentConfig {
	if m.OutputDimensionality <= 0 {
		return nil
	}
	return &genai.EmbedContentConfig{OutputDimensionality: genai.Ptr(m.OutputDimensionality)}
}

// VertexAiLLMModel represents the configuration for a Vertex AI large language model (LLM).
type VertexAiLLMModel struct {
	Model              string  `toml:"model"`               // The name of the Vertex AI LLM.
	SystemInstructions string  `toml:"system_instructions"` // The system instructions for the LLM.
	Temperature        float32 `toml:"temperature"`         // The temperature parameter for the LLM.
	TopP               float32 `toml:"top_p"`               // The top_p parameter for the LLM.
	TopK               float32 `toml:"top_k"`               // The top_k parameter for the LLM.
	MaxTokens          int32   `toml:"max_tokens"`          // The maximum number of tokens for the LLM output.
	OutputFormat       string  `toml:"output_format"`       // The desired output format for the LLM.
	EnableGoogle       bool    `toml:"enable_google"`       // Whether to enable Google Search for the LLM.
	RateLimit          int     `toml:"rate_limit"`          // The rate limit for the LLM in requests per second.
}

// TopicSubscription represents the configuration for a Pub/Sub topic subscription.
type TopicSubscription struct {
	Name             string `toml:"name"`               // The name of the Pub/Sub subscription.
	DeadLetterTopic  string `toml:"dead_letter_topic"`  // The name of the dead-letter topic for the subscription.
	TimeoutInSeconds int    `toml:"timeout_in_seconds"` // The timeout for the subscription in seconds.
}

// Storage represents the configuration for storage buckets.
type Storage struct {
	HiResInputBucket   string `toml:"high_res_input_bucket"` // The name of the bucket for high-resolution input files.
	LowResOutputBucket string `toml:"low_res_output_bucket"` // The name of the bucket for low-resolution output files.
	GCSFuseMountPoint  string `toml:"gcs_fuse_mount_point"`  // The mount point for GCS FUSE.
}

type Category struct {
	Name               string `toml:"name"`
	Definition         string `toml:"definition"`
	SystemInstructions string `toml:"system_instructions"`
	Summary            string `toml:"summary"`
	Segment            string `toml:"segment"`
}

type ContentType struct {
	Types          []string `toml:"types"`           // A list of content types.
	PromptTemplate string   `toml:"prompt_template"` // The template for generating content type
	DefaultType    string   `toml:"default_type"`    // The default content type to use if none is matched.
}

// Transcription configures the optional transcript step of the analysis job.
type Transcription struct {
	Enabled bool `toml:"enabled"` // Run the transcript step.
	// Model is a Gemini transcription model served through generateContent, for
	// example gemini-3.5-transcribe. It is called on the client's location
	// (global by default); it is not available in every region.
	Model           string   `toml:"model"`
	LanguageCodes   []string `toml:"language_codes"`    // Optional BCP-47 hints; empty means auto-detect.
	Diarization     bool     `toml:"diarization"`       // Request speaker labels (unverified; not used for search).
	MaxChunkSeconds int      `toml:"max_chunk_seconds"` // Longest audio chunk per request (word timestamps cap files at 15 min).
	OverlapSeconds  int      `toml:"overlap_seconds"`   // Overlap between audio chunks, stitched at the midpoint.
	// MaxConcurrentChunks limits parallel transcription requests per media file.
	// One at a time avoids most 429s; a 14-minute chunk takes about 20 s.
	MaxConcurrentChunks int `toml:"max_concurrent_chunks"`
}

// Segmentation configures how the summary step splits media into segments.
type Segmentation struct {
	// Mode is "windowed" (overlapping windows, seam merge, boundary snapping) or
	// "chunked" (legacy back-to-back 300 s chunks).
	Mode           string `toml:"mode"`
	WindowSeconds  int    `toml:"window_seconds"`   // Window length for the summary model.
	OverlapSeconds int    `toml:"overlap_seconds"`  // Overlap between consecutive windows.
	SnapWindowMs   int    `toml:"snap_window_ms"`   // Max distance to move a boundary to a cut (when snap_transitions is off), speech gap or silence.
	SeamMergeMs    int    `toml:"seam_merge_ms"`    // Boundaries from neighbouring windows closer than this are merged.
	MinSegmentMs   int    `toml:"min_segment_ms"`   // Boundaries that would create shorter segments are dropped.
	SceneThreshold string `toml:"scene_threshold"`  // ffmpeg scene-change score for cut detection.
	SilenceNoiseDb int    `toml:"silence_noise_db"` // silencedetect noise floor in dB (negative).
	SilenceMinMs   int    `toml:"silence_min_ms"`   // Minimum silence and speech-gap length used as a candidate.
	// SnapTransitions extends boundary snapping to guarded soft cuts, black/white
	// fades and gradual transitions (dissolves) within TransitionSnapWindowMs.
	// Unset (false) keeps snapping to raw cuts above SceneThreshold within SnapWindowMs.
	SnapTransitions        bool `toml:"snap_transitions"`
	TransitionSnapWindowMs int  `toml:"transition_snap_window_ms"` // Max distance to move a boundary to a visual transition when SnapTransitions is on.
	// SnapInsideSpeech keeps visual transitions that fall inside a spoken
	// utterance (tagged "+speech") when SnapTransitions is on. Unset means true.
	SnapInsideSpeech *bool `toml:"snap_inside_speech"`
	// SoftCutThreshold is the minimum scene score for guarded soft-cut snapping
	// (0 uses the mode default: 0.12 on de-duplicated scores, 0.15 on raw scores;
	// clamped to at least shots.score_floor).
	SoftCutThreshold    float64 `toml:"soft_cut_threshold"`
	FadeMinMs           int     `toml:"fade_min_ms"`           // Minimum contiguous black/white stretch duration in ms.
	DissolveResidualMax float64 `toml:"dissolve_residual_max"` // Max relative L1 residual for snapping to a gradual transition.
	DissolveAcrossMin   float64 `toml:"dissolve_across_min"`   // Min endpoint MAD (0-255) for snapping to a gradual transition.
	// ClipSegments sends each window, segment and the content-type check to the
	// model as its own clip cut from the media (stream copy), instead of a time
	// range inside the whole file. Unset means true.
	ClipSegments *bool `toml:"clip_segments"`
}

// Shots configures the shot list built inside each segment from the cut pass's
// scene scores. Segment boundaries keep using segmentation.scene_threshold.
type Shots struct {
	Enabled bool `toml:"enabled"` // Build the shot list after segmentation (windowed mode only).
	// Describe asks the per-segment model call to describe each detected shot
	// and stores the results under _derived/shot_descriptions/ and in BigQuery.
	// Requires Enabled and windowed segmentation; defaults to false when omitted.
	Describe bool `toml:"describe"`
	// DescribeMode selects how shots are described when Describe is true:
	// "frames" (default when empty; decoupled segment summary followed by
	// frame-anchored shot chunks) or "video" (legacy single-call video prompt).
	DescribeMode string `toml:"describe_mode"`
	// DescribeFrames selects how many frames are sampled per shot in "frames"
	// mode: "adaptive" (default when empty), "tri" (first, middle, last), or
	// "middle" (single midpoint frame).
	DescribeFrames string `toml:"describe_frames"`
	// DescribeChunkSize is the maximum number of shots sent per frame-anchored
	// description request. Defaults to 10 when <= 0.
	DescribeChunkSize int `toml:"describe_chunk_size"`
	// DescribeMaxFrames caps the frames sampled for a single shot in "adaptive"
	// mode. Defaults to 6 when <= 0.
	DescribeMaxFrames int `toml:"describe_max_frames"`
	// DescribeMediaResolution sets mediaResolution on inline JPEG still frames
	// in "frames" mode: "low" (default when empty), "medium", or "high". Inline
	// frames are extracted at 512 px width, so "low" preserves readability at a
	// fraction of the token cost; raise to "medium" or "high" for dense small
	// text.
	DescribeMediaResolution string `toml:"describe_media_resolution"`
	// DescribeThinkingLevel sets thinkingConfig.thinkingLevel for
	// frame-anchored shot description calls: "low" (default when empty),
	// "medium", "high", or "default" (leaves the configured model default unset).
	DescribeThinkingLevel string `toml:"describe_thinking_level"`
	// ExposeInferredNames controls whether the API returns Shot.InferredNames
	// in media and segment responses. Defaults to false (omitted from API
	// responses unless explicitly enabled).
	ExposeInferredNames bool `toml:"expose_inferred_names"`
	// DropRepeatedFrames has the cut pass also score the frames left after
	// dropping single repeated frames (24 fps film in 29.97 fps video repeats
	// one frame in five), and cuts shots on those scores. Unset means true.
	DropRepeatedFrames *bool `toml:"drop_repeated_frames"`
	// ScoreFloor is the lowest scene score stored for each frame by the cut pass,
	// so other thresholds can be tried later without decoding the video again.
	ScoreFloor   float64 `toml:"score_floor"`
	CutThreshold float64 `toml:"cut_threshold"` // Frames scoring at least this are shot cuts.
	MinShotMs    int     `toml:"min_shot_ms"`   // A cut closer than this to the previous one (or a segment edge) is dropped.
	// MotionGuard drops a cut scoring below segmentation.scene_threshold when
	// MotionNeighbours or more other frames within MotionWindowMs either side
	// score MotionScore or more: fast camera movement, not a cut. NewConfig
	// defaults it to true.
	MotionGuard      bool    `toml:"motion_guard"`
	MotionNeighbours int     `toml:"motion_neighbours"`
	MotionWindowMs   int     `toml:"motion_window_ms"`
	MotionScore      float64 `toml:"motion_score"`
	// Embed generates text and visual embeddings for each shot during
	// SHOT_EMBEDDING_STEP and stores them in big_query_data_source.shot_embedding_table.
	// Requires Enabled, windowed segmentation, and a configured shot embedding
	// table; defaults to false when omitted.
	Embed bool `toml:"embed"`
	// VisualEmbedding controls how each shot is embedded visually: "frames"
	// (default when empty; single midpoint frame for shots under 350 ms,
	// first/middle/last frames for longer shots) or "none".
	VisualEmbedding string `toml:"visual_embedding"`
	// EmbedConcurrency limits parallel shot-embedding requests (default 8 when <= 0).
	EmbedConcurrency int `toml:"embed_concurrency"`
}

// Ontology configures the opt-in controlled-vocabulary registry and grounding
// pipeline step. Defaults to Enabled = false and IncludeRestricted = false.
//
// CatalogPath and ProfilesPath accept a local filesystem path, a gs:// URI, or
// a path relative to GCP_CONFIG_PREFIX (the mounted config bucket in Cloud Run).
type Ontology struct {
	Enabled               bool   `toml:"enabled"`
	IncludeRestricted     bool   `toml:"include_restricted"`
	Dataset               string `toml:"dataset"`
	RestrictedDataset     string `toml:"restricted_dataset"`
	AssetProfileTable     string `toml:"asset_profile_table"`
	SegmentConceptsTable  string `toml:"segment_concepts_table"`
	GroundingRejectsTable string `toml:"grounding_rejects_table"`
	CatalogPath           string `toml:"catalog_path"`
	ProfilesPath          string `toml:"profiles_path"`
	VerifyModel           string `toml:"verify_model"`
	// VerifyThinkingLevel sets thinkingConfig.thinkingLevel for segment
	// grounding verification calls: "low" (default when empty), "medium",
	// "high", or "default" (leaves the configured model default unset).
	VerifyThinkingLevel string `toml:"verify_thinking_level"`
	Concurrency         int    `toml:"concurrency"`
	RunID               string `toml:"run_id"`
}

// Config represents the overall configuration for the application.
type Config struct {
	Application struct {
		Name            string `toml:"name"`              // The name of the application.
		GoogleProjectId string `toml:"google_project_id"` // The Google Cloud project ID.
		GoogleLocation  string `toml:"location"`          // The Google Cloud location.
		ThreadPoolSize  int    `toml:"thread_pool_size"`  // The size of the thread pool.
	} `toml:"application"`
	Storage            Storage                           `toml:"storage"`               // Storage configuration.
	BigQueryDataSource BigQueryDataSource                `toml:"big_query_data_source"` // BigQuery data source configuration.
	PromptTemplates    map[string]PromptTemplates        `toml:"prompt_templates"`      // Prompt templates configuration.
	TopicSubscriptions map[string]TopicSubscription      `toml:"topic_subscriptions"`   // Pub/Sub topic subscriptions configuration.
	EmbeddingModels    map[string]VertexAiEmbeddingModel `toml:"embedding_models"`      // Vertex AI embedding models configuration.
	AgentModels        map[string]VertexAiLLMModel       `toml:"agent_models"`          // Vertex AI LLM models configuration.
	Categories         map[string]Category               `toml:"categories"`            // A list of category definitions and LLM overrides.
	ContentType        ContentType                       `toml:"content_type"`          // Content type configuration.
	Transcription      Transcription                     `toml:"transcription"`         // Optional transcript step.
	Segmentation       Segmentation                      `toml:"segmentation"`          // Segmentation strategy.
	Shots              Shots                             `toml:"shots"`                 // Shot list inside each segment.
	Ontology           Ontology                          `toml:"ontology"`              // Opt-in ontology registry and grounding tables.
}

func (c *Config) Replace(newConfig *Config) {
	c.Application = newConfig.Application
	c.Storage = newConfig.Storage
	c.BigQueryDataSource = newConfig.BigQueryDataSource
	c.PromptTemplates = newConfig.PromptTemplates
	c.TopicSubscriptions = newConfig.TopicSubscriptions
	c.EmbeddingModels = newConfig.EmbeddingModels
	c.AgentModels = newConfig.AgentModels
	c.Categories = newConfig.Categories
	c.ContentType = newConfig.ContentType
	c.Transcription = newConfig.Transcription
	c.Segmentation = newConfig.Segmentation
	c.Shots = newConfig.Shots
	c.Ontology = newConfig.Ontology
}

// NewConfig creates a new Config instance with initialized maps and defaults.
func NewConfig() *Config {
	return &Config{
		TopicSubscriptions: make(map[string]TopicSubscription),
		EmbeddingModels:    make(map[string]VertexAiEmbeddingModel),
		AgentModels:        make(map[string]VertexAiLLMModel),
		Categories:         make(map[string]Category),
		Shots:              Shots{MotionGuard: true},
	}
}
