# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Ontology registry and `msctl` CLI:** adds `pkg/ontology` (config-driven TOML catalog, `skos_jsonld` with `dateReleased` version-drift warnings, `ebu_xml`, `movielabs_omc_csv`, `iab_tsv`, `jsonl`, and `ctv_mapping_tsv` loaders, pure fail-closed `Validate` checking non-empty loads, duplicate keys, full DFS `broader` cycles, `id_pattern`, and manifest scheme/version consistency while returning warnings separately, concept hierarchy `depth` distinct from scheme licensing `tier`, and `FormatEmbedText`), `cmd/msctl` (`ontology validate` for offline checks and `ontology load` for local or `gs://` sources with `-source` restricted to single-scheme selections, rate-limited/retried Vertex AI embeddings defaulting to 300 RPM with a 60 s per-call timeout, BigQuery NDJSON load jobs into 1-hour staging tables committed atomically in a single multi-statement transaction with idempotency/partial-rows guards and `-replace`, and fail-closed Tier 2 isolation into `-restricted-dataset`), and `scripts/fetch_taxonomies.sh` for downloading external taxonomies outside the repository (with normalized `..`-safe path checks and Tier 2 EBU downloads under `tier2/ebu_cs/` behind `--accept-tier2-license`). Bundles Tier 1 starter vocabularies under `configs/ontologies/data/` (`brand_safety_matrix` with provenance noting its GARM category structure and original project definitions, `km_trailer`, `km_episodic`) and `third_party/movielabs_creative_vocabulary/` (`movielabs_creative_vocabulary_1_0`, CC BY 4.0, matching `pkg/model/shot_grammar.go`); external Tier 1 (IPTC CC BY 4.0, MovieLabs OMC vocabularies CC BY 4.0 / schemas Apache-2.0) and Tier 2 taxonomies are never bundled. Adds Terraform module `build/terraform/modules/ontology/` (`ontology` dataset plus opt-in `ontology_restricted` when `enable_restricted_ontology = true`), additive `media_ds` grounding tables (`asset_profile`, `segment_concepts`, `grounding_rejects`), and `[ontology]` config in `configs/.env.toml` (`enabled = false` by default). Run `terraform apply` before loading vocabularies.

- **Shot list:** the analysis job lists the shots inside each segment and writes them to `gs://<low-res bucket>/_derived/shots/<file>.json` (windowed segmentation only; `[shots]` in `configs/.env.toml`). Shots are cut on scene scores measured after repeated frames are dropped (`drop_repeated_frames = true`): film transferred to video often repeats one frame in five, and the frame after each repeat scores high whenever the camera moves. With those spikes gone, shots use a lower cut threshold (`cut_threshold = 0.12`) than segment snapping, so softer cuts are found too. A motion guard drops a cut below `[segmentation] scene_threshold` when the frames around it also score high, because that is fast camera movement rather than a cut. A shot is never shorter than `min_shot_ms` (500 ms) unless its whole segment is, and a shot that crosses a segment boundary is split, so every shot belongs to one segment. If the step fails, the analysis continues without it.
- **Shot descriptions and storage:** when `[shots] enabled = true` and `describe = true` (set in `configs/.env.toml`; omitted defaults to `false` in Go) in windowed segmentation mode, the segment step describes each detected shot and classifies `shot_size`, `camera_angle`, and `camera_movement` against MovieLabs Creative Vocabulary v1.0 (`CC BY 4.0`, attribution in `NOTICE`). By default (`describe_mode = "frames"`), Pass 1 produces the compact segment summary (`{sequence, start, end, script}`) and Pass 2 describes shots in frame-anchored chunks (`describe_chunk_size = 10`) using adaptive ffmpeg JPEG sampling (`describe_frames = "adaptive"`, `describe_max_frames = 6`, `describe_media_resolution = "low"`, `describe_thinking_level = "low"`), deterministic near-black detection, and midpoint-matched spoken excerpts; set `describe_mode = "video"` to revert to the single-call video prompt. Prompts enforce a strict names rule (`people` and shot `description` only name people shown on screen or spoken in that shot; `inferred_names` is restricted to names from supplied context such as summary, transcript, cast, or credits, and is omitted from API responses unless `[shots] expose_inferred_names = true`). Invalid non-empty grammar values are cleared rather than stored. Per-segment descriptions (including `same_shot_as_previous`, `needs_closer_look`, `near_black`, and `missed_transitions` with `offset_s` and absolute `media_ms` anchored to `time_origin_ms`, which is `0` in `frames` mode) are written to `gs://<low-res bucket>/_derived/shot_descriptions/<file>/<sequence>.json` before the segment step completes, keeping `ims_segment_summary_<N>` in GCS object custom metadata strictly `{sequence, start, end, script}`. Malformed JSON or shot-index mismatches retry once, and failed chunks/mismatches omit only the affected shots without failing the segment. Persistence merges authoritative shot timing and transitions with the descriptions into `segments.shots` and records `shot_grammar_vocab` on `media_ds.media`; both `MediaService.Get` and `MediaService.GetSegment` return `shots` (with `inferred_names` gated off by default). Deterministic Gemini safety/policy blocks (`ErrSafetyBlocked`) fail fast without 5-minute retry backoff. This is an additive BigQuery schema change on `media_ds.media` (no backfill required); run `terraform apply` before deploying the updated analysis image.
- **Shot embeddings and RRF search:** adds the `media_ds.shot_embeddings` BigQuery table (`terraform apply` must run before deploying updated analysis/API images and config), `big_query_data_source.shot_embedding_table`, and `[shots]` embedding settings (`embed`, `visual_embedding`, `embed_concurrency`). Runs as its own resumable step (`SHOT_EMBEDDING_STEP`) after `EMBEDDING_STEP` so shot-embedding failures never re-insert segment embeddings on retry, using deterministic BigQuery streaming insert IDs (`media_id/seq/shot/kind/model_name`). Each shot receives a `text` embedding (description, people, and on-screen text) plus visual frame embeddings (`visual_embedding = "frames"`, default: 1 midpoint JPEG for shots `< 350 ms` and first/middle/last JPEGs for longer shots via `adaptiveFrameTimestampsMs`, or `"none"`), with bounded concurrency (`embed_concurrency`, default `8`), RPM limiting (default `300` RPM per job, matching `tools/reembed`; lower if your project quota is small), per-call timeouts, exponential backoff on transient errors, output dimensionality validation, and 100-row batch inserts; if `shot_embeddings` does not exist yet, the step logs a warning and skips shot embeddings rather than failing. When `shot_embedding_table` is set, `SearchService.FindSegments` embeds the query once, queries `segment_text` (`candidateK`), `shot_text` (`candidateK`), and `shot_visual` (`3 × candidateK`) concurrently, collapses each shot list to unique segments (best shot wins) with consecutive segment ranks `1, 2, 3…`, and fuses results in Go using reciprocal rank fusion (`k=60`), degrading gracefully to segment-only results if shot KNN queries fail. Extended `tools/reembed` with `-target=segments|shots|both` (default `segments`) and `-shot-embedding-table` to backfill shot **text** embeddings with deterministic insert IDs (visual shot embeddings require proxy access via the analysis pipeline).

### Changed

- **Search API assembly & validation:** `GET /api/v1/media` preserves ranked media order instead of iterating a map, clamps `?count=` to `1–100` (default `10`, returning HTTP `400` on non-integers), skips orphaned media or segment IDs with a warning instead of failing the search, drops unmatched `shot_index` entries, and returns compact segments (`sequence`, `start`, `end`, `script`, and optional `matched_shots` with `start_ms`/`end_ms` and per-list ranks), leaving full `shots[]` and `transcript` to `GET /media/:id`.
- **Cleanup script:** `scripts/cleanup_media_file.sh` deletes `shot_embeddings` rows alongside `segment_embeddings` and `media`, using parameterized `ENDS_WITH(media_url, @suffix)` queries instead of unescaped `LIKE`.
- **Transition-aware boundary snapping:** in windowed mode, when `[segmentation] snap_transitions = true` (enabled in `configs/.env.toml`; omitted defaults to `false` in Go for older configs), segment boundaries snap to the nearest detected visual transition within `transition_snap_window_ms` (5 s) — strong cuts (`cut`), motion-guarded soft cuts (`soft_cut`), black/white fades or dips (`fade`), and gradual transitions (`dissolve`) — including transitions inside speech when `snap_inside_speech = true` (tagged `+speech`, mirroring `+gap` for transitions inside a pause). When no transition is within reach, snapping falls back to `gap` or `silence` within `snap_window_ms` (1.5 s) or the quantized `model` time, and the shot list marks the `segment` edge with `transition_in_reason` / `transition_out_reason = "no_transition_detected"` (alongside `fade` and `dissolve` edge transitions). No BigQuery schema change is required. Note: because `snap_inside_speech = true` intentionally snaps to visual transitions inside utterances, regression scoring with `evaluate-pipeline-quality` needs the companion `epq-transition-speech-split` scorer update.
- **Cut detection** keeps the scene score of every frame scoring at least `[shots] score_floor` (0.08) in the boundary data (`cuts` in `_derived/boundaries/<file>.json`), so other shot settings can be tried without decoding the video again. When the shot list or transition snapping is on, the same ffmpeg run (one decode) also scores the frames after dropping single repeated frames (`mpdecimate=max=1`) and keeps those scores too (`cuts_dedup`). When `snap_transitions` is on, the same decode adds one 8 fps `32×24` grayscale thumbnail branch (kept only in a temporary directory, never uploaded) and detects black/white fades (`fades`) and monotonic linear blends (`transitions`, stored down to loose floors so thresholds can be retuned without re-decoding) in Go. `cuts_ms` remains raw frames above `[segmentation] scene_threshold` (0.3); set `snap_transitions = false` to revert to the previous snapping behaviour.
- **Faster window and segment requests:** windows, segments and the content-type check are sent to Gemini as their own clips instead of time ranges inside the whole proxy. A range request takes longer the bigger the proxy is (on the 1.2.0 test runs, segment requests averaged 116 s for a film with a 584 MB proxy), while the same range sent as its own file takes a few seconds. Clips are cut with an ffmpeg stream copy that starts on the keyframe at or before the span, and are sent from their first frame, because in a clip the model counts time from the start of the file; the prompt's length and transcript, and the times in the answer, are measured from that keyframe. A segment is sent as a clip only when the keyframe is at most 1 s before it (otherwise as a range inside the whole proxy, as before), and the job logs how many were. Clips are stored under `_derived/clips/<file>/` in the low-resolution bucket, deleted right after each request completes, and swept again when the job ends; `build/terraform/modules/low_res/main.tf` adds a 1-day lifecycle rule for `_derived/clips/`, and `scripts/cleanup_media_file.sh` also deletes clips a crashed job left behind. Set `[segmentation] clip_segments = false` for the previous behaviour.
- `scripts/cleanup_media_file.sh` also deletes the shot list and per-segment shot descriptions (`_derived/shot_descriptions/<file>/`).

### Removed

- The per-window and per-segment context caches. Each one was created for a single request, kept for an hour and never deleted, and requests through it were no faster. The cache for the whole-file summary of short media is unchanged.

## [1.2.0] - 2026-12-17

Upgrading from 1.1.0: run `terraform apply` first (new BigQuery columns, analysis job retries and timeout, workflow rule), then deploy the images, then re-embed existing media for the new embedding model with `tools/reembed`. See README section 7.

### Security

- ffmpeg/ffprobe arguments are tokenized before file names are substituted, and media paths are validated (absolute, no protocol URLs or control characters), so a crafted object name can't inject ffmpeg options.
- BigQuery lookups bind the media ID and segment sequence as query parameters instead of formatting them into SQL; the API rejects media IDs that aren't UUIDs.
- The web app renders model-generated segment scripts as text instead of HTML.

### Changed

- **Transcript reliability:** each audio chunk is its own resumable step, so a rate-limited chunk no longer drops the whole transcript, and a finished chunk is never requested (or paid for) again. A failing chunk exits the job so Cloud Run's task retry resumes with only the missing chunks; on the last attempt it is recorded as missing and the transcript is saved as `partial`. Chunks are sent one at a time by default (`[transcription] max_concurrent_chunks = 1`). A chunk that stops early (`finishReason` other than `STOP`) or has more than 60 s without words that silence detection doesn't explain is re-requested once for that span. Re-requests are best effort: if one fails, the chunk keeps its main transcription and the span gets a second pass with the full retry window after all chunks are done, as its own resumable step. A span that still fails on the last attempt is listed as `unchecked`, counts against `transcript_coverage` and makes the transcript `partial`. A chunk that finishes normally without any words (music or ambience without speech) is not re-requested, so media without speech isn't transcribed twice. A chunk the model rejects permanently (for example HTTP 400) is recorded as missing at once instead of after every task retry.
- **Retries:** every content-generation call (transcription and the Flash models) uses capped exponential backoff with full jitter: up to 5 minutes of waiting and 10 attempts per Flash call; transcription requests wait from about 30 s up to 10 minutes in total over 10 attempts (5-minute timeout each), so with the job's task retries they ride out about 40 minutes of shared-capacity 429s. Only 408, 429, 5xx, timeouts and network errors are retried, plus empty responses (no text from a Flash model, no candidate from the transcription model), which log their `finishReason`/`blockReason`. This replaces the fixed 1-minute retry for Flash calls and the 10/20/30-second retries for transcription; other errors (for example 400) fail at once. Embedding calls are unchanged.
- **Seam de-duplication** in the transcript only compares the first word after a chunk seam, so repeated words inside a chunk ("move, move") are kept.
- **Proxies:** the proxy MP4 keeps its index (`moov`) at the start of the file (`-movflags +faststart`) and is never upscaled: sources narrower than 740 px keep their size (rounded down to an even width). Smaller proxies and an index at the front make every Gemini request and ffmpeg pass on the proxy faster; only new uploads are affected.
- **Segmentation:** media is segmented on overlapping 5-minute windows instead of back-to-back 300-second chunks, so window edges no longer force segment breaks. Boundaries from neighbouring windows are merged at the seams and snapped to the nearest shot cut, pause between utterances or silence. Segment times are frame-accurate milliseconds (`start_ms`, `end_ms`) and never run past the end of the video. Set `[segmentation] mode = "chunked"` for the previous behaviour.
- **Media IDs** are derived from the analyzed object name instead of the model-generated title, so two files that get the same title no longer share an ID.
- **Models:** All agent models now use `gemini-3.8-flash` (previously `gemini-2.5-flash` / `gemini-2.5-pro`; `critical-pro` was mislabeled and pointed at `gemini-2.5-flash`).
- **Embeddings:** Default embedding model is now `gemini-embedding-2` with a new `output_dimensionality` setting (default `768`, matching the previous `text-embedding-005` vector size). Existing deployments must re-embed: see "Upgrading an Existing Deployment to a New Embedding Model" in the README.
- **Search:** `VECTOR_SEARCH` is restricted to embeddings from the configured model (`model_name`), so vectors from different models are never compared.
- **Dependencies:** Go 1.26 and refreshed Go modules (including `google.golang.org/genai` v1.79.1, BigQuery, gRPC, OpenTelemetry, `x/net`, `x/crypto`); web app dependencies refreshed (axios 1.16, vite 6).

### Added

- **Transcript step:** word-level transcript of the speech with `gemini-3.5-transcribe` (chunked for media over 14 minutes, deterministic checks for broken or out-of-range word times), stored under `_derived/transcripts/` and used as context for segmentation and segment descriptions. Enabled by default; set `[transcription] enabled = false` to turn it off.
- New BigQuery columns: `frame_rate`, `transcript_uri`, `transcript_status`, `transcript_coverage`, and per segment `start_ms`, `end_ms`, `boundary_source`, `transcript`. Re-run Terraform when upgrading.
- The media analysis job sets `max_retries = 3` explicitly and passes it to the job as `TASK_MAX_RETRIES`. Run `terraform apply` before deploying a new analysis image built outside Terraform (see README section 7).
- `tools/reembed`: idempotent backfill of segment embeddings for a new embedding model.

### Fixed

- A Gemini API error (404, 429, 5xx) no longer panics the analysis job; the request is retried.
- Step-state metadata updates retry with backoff when GCS limits object mutations.
- The media analysis job timeout is 3 hours (was 1 hour) so long media with transcription finishes in one attempt.
- The analysis workflow skips objects under `_derived/`; previously any object written to the low-resolution bucket (for example an audio file) was analyzed.
- Embedding persistence dropped the final partial batch for media with more than 100 segments.
- Segment timestamp validation now accepts `MM:SS` in addition to `HH:MM:SS` (returned by newer models for short clips).
- Search no longer loops forever on a BigQuery iterator error.
- Renamed the embedding rate-limit TOML key from `MaxRequestsPerMinute` to `max_requests_per_minute` to match the config field. Note: this setting is not yet enforced by the pipeline.
- Docker builds: Bazel is installed with a pinned, checksum-verified Bazelisk (`.bazelversion` 8.9.0); the apt repository's signing key URL returned 404, so all images failed to build.
- Web app: the segment video stays inside its grid cell instead of covering the segment table; timestamps in `MM:SS` and `HH:MM:SS` both seek correctly; all line breaks in scripts are rendered; no empty cast table.

## [1.1.0] - 2025-11-12

### Added

- **Workflow Orchestration:** Introduced Cloud Workflows to orchestrate the media processing pipeline, providing a robust, event-driven architecture.
- **Pipeline Separation:** Decoupled the processing pipeline into two distinct Cloud Run Jobs: one for proxy generation and one for media analysis.
- **Long Video Processing:** Implemented chunking logic to allow the analysis of long-form video content by breaking it into smaller, manageable segments.
- **Gemini API Enhancements:**
    - Integrated Gemini API's [Explicit Context Caching](https://docs.cloud.google.com/vertex-ai/generative-ai/docs/context-cache/context-cache-overview) to improve performance and reduce analysis costs.
    - Utilized Gemini Video Understanding API's [clipping intervals](https://docs.cloud.google.com/vertex-ai/generative-ai/docs/multimodal/video-understanding#clipping-intervals) to precisely specify video segments for analysis, improving the accuracy of generated descriptions.
- **State Management & Persistence:**
    - Intermediate pipeline state is now persisted as Cloud Storage object metadata, allowing for better resilience and debugging.
    - Implemented micro-batching when persisting segment summaries to improve efficiency.
- **Input Validation:** Added robust validation for generated segment timestamps to ensure continuity and correctness, and to detect and skip empty or overly short segments.
- **Documentation:** Updated `README.md` and other documentation to reflect the new workflow architecture, including instructions for manually triggering pipelines.

### Changed

- **Domain Model:** Renamed the core domain object from `Scene` to `Segment` for better clarity and consistency.
- **Performance:** Increased the default CPU allocation for the proxy generation job to improve processing speed for larger files.
- **Prompt Engineering:** Adjusted default prompts to improve the precision of generated timestamps from the AI model.

### Fixed

- **Deployment Stability:** Added a delay during deployment to wait for IAM permissions to propagate, resolving transient permission errors.
- **Terraform:** Corrected a dependency issue within the Terraform configuration.
- **Reliability:** Implemented longer retry mechanisms for certain operations to handle transient network or API issues.


## [1.0.0] - 2025-09-04

### Added

- Initial release of the Media Search Solution.
- Automated video ingestion and proxy generation pipeline.
- AI-driven metadata extraction using Google's Gemini models for video segmentation and contextual analysis.
- Persistence of metadata to BigQuery.
- Secure web application for AI-driven search and playback.
- Infrastructure deployment using Terraform.
- Comprehensive deployment and usage guides.

[Unreleased]: https://github.com/GoogleCloudPlatform/media-search-solution/compare/v1.2.0...HEAD
[1.2.0]: https://github.com/GoogleCloudPlatform/media-search-solution/compare/v1.1.0...v1.2.0
[1.1.0]: https://github.com/GoogleCloudPlatform/media-search-solution/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/GoogleCloudPlatform/media-search-solution/releases/tag/v1.0.0
