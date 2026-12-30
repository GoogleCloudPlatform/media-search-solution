# Model Roles and Audited Code Sites

Verified against the repository's `v1.2.0` (`92a8cdd`) source code. To avoid stale pinned versions in documentation,
run `bash .agents/skills/manage-models/scripts/list_models.sh` to print the literal model IDs currently configured in
`configs/.env.toml` and present at each code site below.

## 1. Role-to-code map

| Role / config section | Active in `v1.2.0`? | Call site(s) | Vertex AI location | Persisted model record | Key constraints |
| --- | --- | --- | --- | --- | --- |
| `[transcription].model` | Yes (when `enabled = true`) | `analyze/steps/analysis/transcript_steps.go` (`GenerateContent` with `AudioTranscriptionConfig`) | `global` (`NewCloudServiceClients` in `pkg/cloud/state.go`) | `model` field in `gs://<low_res>/_derived/transcripts/<file>.json` (`assembleAndSave` in `transcript_steps.go`) | Verbatim word timestamps; 15-min (900 s) cap per request (keep `max_chunk_seconds <= 840`); optional `diarization` and `language_codes`; shared capacity (429 risk). |
| `[agent_models.creative-flash]` | Yes | `CONTENT_TYPE_STEP_MODEL` (`analyze/steps/analysis/content_type_step.go`, first 30 s), `CONTENT_SUMMARY_STEP_MODEL` (`get_content_summary.go`, summary & windows), `SEGMENT_SUMMARY_STEP_MODEL` (`get_segment_summary.go`, per-segment descriptions) | `global` (`NewCloudServiceClients` in `pkg/cloud/state.go`) | **None** on `media_ds.media` | Video input with clipping offsets; structured JSON `ResponseSchema`; `max_tokens`, `temperature`, `top_p`, `top_k`. |
| `[agent_models.creative-pro]` | No (unused) | None in runtime Go code | `global` if called | — | Parsed into `Config.AgentModels`; changing it does not affect analysis or search. |
| `[agent_models.critical-flash]` | No (unused) | None in runtime Go code | `global` if called | — | Parsed into `Config.AgentModels`; changing it does not affect analysis or search. |
| `[agent_models.critical-pro]` | No (unused) | None in runtime Go code | `global` if called | — | Parsed into `Config.AgentModels`; changing it does not affect analysis or search. |
| `[embedding_models.multi-lingual]` | Yes | Indexing: `NewGenaiRunConfig` (`analyze/common/genai_run_config.go`), `generate_embeddings.go`. Querying: `InitState` (`web/apps/api_server/setup.go`), `FindSegments` (`pkg/services/search.go`). | `global` (`NewCloudServiceClients` in `pkg/cloud/state.go`) | `model_name` column (and vector length) in `media_ds.segment_embeddings` | `model` and `output_dimensionality` must match between index and query; `QrySequenceKnn` (`pkg/services/queries.go`) filters on both. Backfill required on change via `tools/reembed`. |
| `[embedding_models.en-us]` | No (unused) | None in runtime Go code | `global` if called | — | Parsed into `Config.EmbeddingModels`; changing it does not affect analysis or search. |

Notes on unused model fields in `v1.2.0`:

- `[agent_models.*].enable_google` is parsed into `VertexAiLLMModel.EnableGoogle` (`pkg/cloud/config.go`) but never wired into `genai.GenerateContentConfig` in `pkg/cloud/state.go`.
- `[agent_models.*].rate_limit` is passed as the **burst** argument to `rate.NewLimiter(rate.Every(time.Second/1), requestsPerSecond)` in `NewQuotaAwareModel` (`pkg/cloud/wrappers.go`) — 1 req/s refill, burst `rate_limit` — sleeping 5 s when denied.
- `[embedding_models.*].max_requests_per_minute` is parsed into `VertexAiEmbeddingModel.MaxRequestsPerMinute` (`pkg/cloud/config.go`) but not read by `generate_embeddings.go`. `tools/reembed` uses its own `-rpm` flag (default `100`).

## 2. Audited hard-coded sites outside `configs/.env.toml`

Run `bash .agents/skills/manage-models/scripts/list_models.sh` to inspect the exact literal values at these sites in the
current checkout:

| Location | Kind | What is hard-coded | Impact |
| --- | --- | --- | --- |
| `analyze/steps/analysis/windowed_summary.go` (`transcriptionDefaults`) | Runtime Go code | Default transcription model ID | Used only when `[transcription].model` is empty in config; keep `[transcription].model` set explicitly in `.env.toml` and update this fallback in a code PR if retiring it. |
| `tools/reembed/main.go` (`-model` flag) | Runtime Go CLI flag | Default `-model` flag value | Used when `-model` is omitted; always pass `-model` explicitly to match `[embedding_models.multi-lingual].model`. |
| `tools/reembed/main.go` (`-output-dimensionality` flag) | Runtime Go CLI flag | Default `-output-dimensionality` (`768`) | Used when `-output-dimensionality` is omitted; pass explicitly (or `0` for native default). |
| `pkg/cloud/state.go` (`NewCloudServiceClients`) | Runtime Go code | `Location: "global"` on `genai.ClientConfig` | Applies to every Vertex AI call in both `media-analysis-job` and `media-search`; ignores `[application].location` and Terraform `var.region`. |
| `tools/reembed/main.go` (`-location` flag) | Runtime Go CLI flag | Default `-location` (`"global"`) | Can be overridden with `-location=...` for backfills, though it should match the serving pipeline. |
| `analyze/steps/analysis/windowed_summary_test.go` (`TestTranscriptionDefaults`) | Go unit test | Expected default transcription model ID | Update alongside `transcriptionDefaults` if that fallback changes. |
| `analyze/steps/analysis/analysis_helpers_test.go` | Go test comment | Comment mentioning a model family member for `MM:SS` timestamps | Documentation only. |
| `pkg/cloud/config.go` (`VertexAiEmbeddingModel`, `Transcription`) and `tools/reembed/main.go` | Go comments | Example model names in struct/package comments | Documentation only. |
| `.agents/skills/evaluate-pipeline-quality/scripts/score_round.py` (`PRICES`) | Eval script | `PRICES` map (model ID -> USD per 1M input/output tokens) | Must be updated whenever a new model is introduced or list prices change; otherwise `score_round.py` outputs `usd: null` or stale costs. |
| `README.md`, `CHANGELOG.md` | Docs | Release notes and upgrade instructions | Update in release PRs when default models change. |

## 3. Reload behavior across components

| Component | When it reads `.env.toml` | Reloads on `ConfigTopic`? | What requires a restart/re-run |
| --- | --- | --- | --- |
| `media-analysis-job` | Once at execution startup (`analyze/common/genai_run_config.go`) | No | Nothing for new files; already-running executions finish with their startup config. Existing files are not re-analyzed automatically. |
| `media-search` | Once at startup (`InitState` in `web/apps/api_server/setup.go`), then on `ConfigTopic` (`listeners.go`) | Partial (`config.Replace` and `templateService.UpdateTemplates()`) | `searchService.ModelName`, `searchService.EmbedConfig` and `cloud.AgentModels` are **not** refreshed on reload; restart/update `media-search` in place after changing `[embedding_models.multi-lingual]`. |
| `tools/reembed` | Does not read `.env.toml` | No | Pass `-model`, `-output-dimensionality`, `-location`, `-dataset`, `-media-table`, `-embedding-table` explicitly. |

## 4. `score_round.py` pricing check

`evaluate-pipeline-quality/scripts/score_round.py` queries Cloud Monitoring metric
`aiplatform.googleapis.com/publisher/online_serving/token_count` grouped by `resource.labels.model_user_id` and
`metric.labels.type`, then multiplies by `PRICES[model] = (input_usd_per_1m, output_usd_per_1m)`. Keep `PRICES` and
`run_round.sh`'s `COST_PER_MEDIA_MIN` aligned with the official Vertex AI pricing page.
