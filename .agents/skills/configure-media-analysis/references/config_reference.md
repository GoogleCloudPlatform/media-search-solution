# Configuration and Prompt Reference

Verified against the repository's `v1.2.0` (`92a8cdd`) Go code and `configs/.env.toml`. Read live values from
`configs/.env.toml` and `gs://<config_bucket>/.env.toml` rather than assuming defaults haven't changed.

Not yet on main: #52 adds `[segmentation]` transition-snapping keys, #54–#58 add `[shots]`, #56 raises the embedding
rate default, and #59/#60 add `[ontology]`. This reference is updated after those merge.

## 1. Layering and reload behavior

| Component | Files read | Reload mechanism | Notes |
| --- | --- | --- | --- |
| `LoadConfig` (`pkg/cloud/utils.go`) | `<GCP_CONFIG_PREFIX>/.env.toml`, then `.env.<GCP_RUNTIME>.toml` | Caller-controlled | Defaults `GCP_RUNTIME` to `"test"` if unset; both `NewGenaiRunConfig` (`analyze/common/genai_run_config.go`) and `SetupOS` (`web/apps/api_server/setup.go`) override unset `GCP_RUNTIME` to `"local"` first. |
| `media-analysis-job` (`analyze/common/genai_run_config.go`) | `.env.toml` + `.env.local.toml` from `/mnt/<config_bucket>` | **Once per execution at startup** | Does **not** subscribe to `ConfigTopic`. New executions pick up uploads automatically. |
| `media-search` (`web/apps/api_server/setup.go`, `listeners.go`) | `.env.toml` + `.env.local.toml` from `/mnt/<config_bucket>` | Subscribes to `ConfigTopic` (`media_config_update_events_subscription`) | `MediaConfigUpdateCommand` (`pkg/commands/media_config_update.go`) polls up to 5 × 10 s for the GCSFUSE file's mtime to be `< 30 s`, then calls `Config.Replace` and `TemplateService.UpdateTemplates`. Does **not** update `searchService.ModelName`, `searchService.EmbedConfig` or `cloud.AgentModels`. |
| Terraform (`build/terraform/main.tf`) | Local `configs/.env.toml`; generates `configs/.env.local.toml` from `configs/example_.env.local.toml` | Uploads via `google_storage_bucket_object` on `terraform apply` | Keeps `config_bucket` versioning enabled (`build/terraform/modules/config_res/main.tf`). A future `terraform apply` overwrites manual bucket edits if local `configs/.env.toml` wasn't updated. |
| `scripts/deploy_media_search.sh` | Local `configs/.env.toml` and `configs/.env.local.toml` | **Avoid for config updates** | Deletes and recreates `media-search` (`gcloud run services delete`), and its `.env.toml` / `.env.local.toml` existence checks capture `gcloud storage objects list --stat` stdout alongside `echo $?`, so the comparison `= 0` is always false and both files are overwritten. |

## 2. Prompt templates and template variables

All templates are parsed with Go's `text/template` in `pkg/cloud/templates.go` (`GetTemplateByMediaType`,
`GetContentTypeTemplate`). Any parse error calls `panic(err)` — both when `media-analysis-job` starts and when
`media-search` reloads on `ConfigTopic`.

| Config key | Parsed by / used in | System instruction source | Variables injected |
| --- | --- | --- | --- |
| `[content_type].prompt_template` | `getContentTypLogicFunc` (`analyze/steps/analysis/content_type_step.go`) | `[agent_models.creative-flash].system_instructions` (`getContentTypLogicFunc`) | `{{ .CONTENT_TYPES }}` (entries of `[content_type].types` joined by `\n`) |
| `[prompt_templates.<type>].summary` | `generatePrompt` (`analyze/steps/analysis/get_content_summary.go`) | `[prompt_templates.<type>].system_instructions` (`doSummaryGeneration`) | `{{ .CATEGORIES }}`, `{{ .EXAMPLE_JSON }}`, `{{ .VIDEO_LENGTH }}`, `{{ .VIDEO_END_TIMESTAMP }}` |
| `[prompt_templates.<type>].segment` | `generateSegmentSummaryPrompt` (`analyze/steps/analysis/get_segment_summary.go`) | `[prompt_templates.<type>].system_instructions` (`getSegmentSummaryLogicFunc`) | `{{ .SEQUENCE }}`, `{{ .SUMMARY_DOCUMENT }}`, `{{ .TIME_START }}`, `{{ .TIME_END }}`, `{{ .EXAMPLE_JSON }}` |

Important notes:

- `docs/PromptConfiguration.md` omits `{{ .VIDEO_END_TIMESTAMP }}` from its summary variable list, even though
  `generatePrompt` in `analyze/steps/analysis/get_content_summary.go` provides it (formatted as `HH:MM:SS`) and the
  shipped `trailer` and `sports` templates use it.
- Transcripts are **not** passed via a template variable: when a transcript exists, `get_content_summary_windowed`
  (`windowed_summary.go`) and `getSegmentSummaryLogicFunc` (`get_segment_summary.go`) append `transcriptPromptBlock(...)`
  directly to the rendered prompt.
- `[prompt_templates.trailer].summary` includes `{{ .CATEGORIES }}`, while `[prompt_templates.sports].summary` does not.
- `{{ .CATEGORIES }}` is formatted in `generatePrompt` (`get_content_summary.go`) by iterating over the Go map
  `config.Categories` (`key - definition; `), so its ordering is not guaranteed.

## 3. Content-type detection vs. categories

These two sections serve different purposes and are easy to confuse:

- **`[content_type]`** (`ContentType` in `pkg/cloud/config.go`) chooses the **prompt profile** (`[prompt_templates.<type>]`):
  - `types`: list of profile keys (default `["trailer", "sports"]`).
  - `default_type`: fallback when the model's response matches none of `types` (default `"trailer"`).
  - `prompt_template`: sent to `creative-flash` on the **first 30 seconds only**
    (`CONTENT_TYPE_ANALYSIS_START_OFFSET = 0`, `CONTENT_TYPE_ANALYSIS_END_OFFSET = 30` in `content_type_step.go`).
  - Matching (`getContentTypLogicFunc` in `content_type_step.go`) checks
    `strings.Contains(strings.ToLower(out), strings.ToLower(value))` in slice order and breaks on the first match. Put
    longer/more specific names ahead of shorter prefixes.
  - Missing template panic: neither `content_type_step.go` nor `templates.go` checks that every entry in `types` (or
    `default_type`) exists under `[prompt_templates.*]`. If it is missing, `GetTemplateBy(contentType)` returns `nil`
    and `get_content_summary.go` / `get_segment_summary.go` panics.
- **`[categories.*]`** (`Category` in `pkg/cloud/config.go`) defines the labels injected via `{{ .CATEGORIES }}` for the
  `media.category` column in BigQuery.
  - `configs/.env.toml` ships 5 categories (`trailer`, `trailer_comp`, `movie`, `news`, `sports`) — notice
    `trailer_comp.name` has the typo `"Tailer Composition"`.
  - Only the map key and `definition` are read in `generatePrompt` (`get_content_summary.go`). The `name`,
    `system_instructions`, `summary` and `segment` fields on `[categories.*]` are not read by the Go code.

### Content-type auto-detection caveat

Because detection inspects only the first 30 seconds and only two prompt profiles ship by default (`trailer` and
`sports`), auto-detection mismatches short and sample clips often — for example, clips starting on logos, slates,
intro music or generic narration, as well as categories like `short`, `tv_episode` or `news` that have no matching
profile in `types`. Always inspect `ims_content_type` on the low-res proxy after a verification upload to confirm your
edited profile actually ran.

## 4. `[transcription]` settings

Defined in `Transcription` (`pkg/cloud/config.go`); fallback defaults applied in `transcriptionDefaults`
(`analyze/steps/analysis/windowed_summary.go`).

| Key | Default in `.env.toml` | Go fallback (`transcriptionDefaults`) | Meaning and safe range |
| --- | --- | --- | --- |
| `enabled` | `true` | `false` (zero value) | Run the transcript step before content-type and summary. |
| `model` | (read from `.env.toml`) | Non-empty fallback in `transcriptionDefaults` | Transcription model ID (managed via `manage-models`). |
| `language_codes` | `[]` | `nil` (auto-detect) | Optional BCP-47 language hints passed to `AudioTranscriptionConfig`. |
| `diarization` | `true` | `false` | Request speaker labels (unverified; not used for search). |
| `max_chunk_seconds` | `840` (14 min) | `840` if `<= 0` | Max audio chunk length per request. Word timestamps cap a request at **15 min (900 s)**; keep `<= 840` to leave headroom. |
| `overlap_seconds` | `15` | `15` if `< 0` or `>= max_chunk_seconds` | Overlap between adjacent audio chunks, stitched at the midpoint. |
| `max_concurrent_chunks` | `1` | `1` if `<= 0` | Parallel transcription requests per file. Keep at `1` to avoid HTTP 429s on shared capacity; with `> 1`, one failed chunk stops the job and discards in-flight sibling requests (retried on task retry). |

## 5. `[segmentation]` settings

Defined in `Segmentation` (`pkg/cloud/config.go`); fallback defaults applied in `segmentationDefaults`
(`analyze/steps/analysis/windowed_summary.go`).

| Key | Default in `.env.toml` | Go fallback (`segmentationDefaults`) | Meaning and safe range |
| --- | --- | --- | --- |
| `mode` | `"windowed"` | None; anything other than `"windowed"` runs legacy chunked mode | `"windowed"` (overlapping windows, seam merge, boundary snapping, millisecond times) or `"chunked"` (back-to-back 300 s chunks, whole seconds). |
| `window_seconds` | `300` | `300` if `<= 0` | Summary-model window length in seconds. |
| `overlap_seconds` | `60` | `60` if `<= 0` or `>= window_seconds` | Overlap between consecutive windows. |
| `snap_window_ms` | `1500` | `1500` if `<= 0` | Max distance to snap a boundary to a cut, speech gap or silence. |
| `seam_merge_ms` | `4000` | `4000` if `<= 0` | Boundaries from neighboring windows closer than this are merged. |
| `min_segment_ms` | `2000` | `2000` if `<= 0` | Boundaries that would create shorter segments are dropped. |
| `scene_threshold` | `"0.3"` (string) | `"0.3"` if not a valid float | `ffmpeg` scene-change threshold (`gt(scene,<t>)`). Lower finds more cuts (and more false positives); higher finds fewer. Must be quoted as a string in TOML. |
| `silence_noise_db` | `-35` | `-35` if `>= 0` | `ffmpeg` `silencedetect` noise floor in dB. Must be negative (e.g. `-45` for stricter silence, `-25` for noisy audio). |
| `silence_min_ms` | `300` | `300` if `<= 0` | Minimum silence and speech-gap duration used as a snap candidate. |

## 6. Output schema alignment (`pkg/model/schemas.go`)

Summary and segment outputs are constrained with `ResponseSchema`:

- **`NewMediaSummarySchema()`** — required: `title` (string), `category` (string), `summary` (string),
  `length_in_seconds` (integer). Optional/nullable: `media_url` (string; overwritten in `normalizeAndValidateOutput` in
  `get_content_summary.go` from `InputBucket/InputFile`), `director` (string), `release_year` (integer), `genre`
  (string), `rating` (string), `cast` (array of `{character_name, actor_name}`), `segment_time_stamps` (array of
  `{start, end}`).
  - Note: `[prompt_templates.sports].summary` asks for `director` as "an array of the head coaches", whereas
    `schemas.go` defines `director` as a single nullable string.
  - Summary timestamp validation (`validateContentSummary` in `get_content_summary.go`, up to `maxRetries = 5`) checks
    that `segment_time_stamps` is non-empty, starts within 1 s of 0, ends within 1 s of the clip/window length, has
    `start < end`, and has no gap `> 1 s` between consecutive segments (`start - prevEnd > 1`). Both `HH:MM:SS` and
    `MM:SS` are accepted.
- **`NewSegmentExtractorSchema()`** — required: `sequence` (integer), `start` (string), `end` (string), `script`
  (string).
  - Note: the shipped `segment` prompts say `sequence_number`, while `schemas.go` expects `sequence`. `getInputObjects` in
    `persist.go` replaces `sequence == 0` with the 1-based index, overwrites `start`/`end`/`start_ms`/`end_ms`/
    `boundary_source`/`transcript` from the summary step and transcript, and skips any segment with an empty `script`.

## 7. Unused or mismatched keys in `v1.2.0` (`92a8cdd`)

| Key in `.env.toml` | Actual behavior in Go |
| --- | --- |
| `[storage].hires_input_bucket`, `lowres_output_bucket` | Ignored; `Storage` in `pkg/cloud/config.go` binds `high_res_input_bucket` and `low_res_output_bucket`. Only `HiResInputBucket` is read (`FileUpload` in `web/apps/api_server/file_upload.go`). |
| `[application].location` | Ignored for Vertex AI (`NewCloudServiceClients` in `pkg/cloud/state.go` hard-codes `Location: "global"`). |
| `[application].thread_pool_size` | Parsed into `Config`, not read. |
| `[agent_models.*].enable_google` | Parsed into `Config`, not read in `pkg/cloud/state.go`. |
| `[embedding_models.*].max_requests_per_minute` | Parsed into `Config`, not read in `generate_embeddings.go` (`tools/reembed` uses its own `-rpm` flag). |
| `[categories.*].name`, `system_instructions`, `summary`, `segment` | Not read; only map key and `definition` are used. |

If you add or remove entries under `[categories]`, `[agent_models]` or `[embedding_models]` and commit `configs/.env.toml`,
check `TestConfig` in `test/cloud/config_test.go`, which asserts exact counts (`5` categories, `4` agent models, `2`
embedding models).
