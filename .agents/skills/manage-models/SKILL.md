---
name: manage-models
description: Inventories, evaluates, canaries, switches and rolls back the Vertex AI models behind each role in configs/.env.toml (transcription, Gemini Flash/Pro video analysis, and text embeddings), including embedding backfills via tools/reembed, media-search restarts, and keeping score_round.py PRICES in sync. Use when evaluating a new model, responding to deprecations or "model not found" (404) errors, changing embedding dimensions, or updating model list prices. Don't use for editing prompt wording or segmentation thresholds (configure-media-analysis), deploying or upgrading a release (deploy-media-search), debugging a single failed file (operate-media-pipeline), or running a general corpus regression without changing models (evaluate-pipeline-quality).
---

# Manage Models

Keep the pipeline's models current without breaking quality, cost, location availability or the search index.

Refer to models by **role** (for example `creative-flash`, `multi-lingual`, `[transcription].model`) and read the active
model IDs from `configs/.env.toml` and `gs://<config_bucket>/.env.toml` at run time. Do not rely on memorized model
versions, availability or retirement dates.

## Before you start

- **A deployed pipeline.** Read `project_id`, `high_res_bucket`, `low_res_bucket`, `config_bucket`,
  `cloud_run_service_name` and `cloud_run_region` from `terraform -chdir=build/terraform output`, or from `PROJECT`,
  `HIRES`, `LOWRES`, `CONFIG_BUCKET`, `SERVICE` and `REGION` environment variables.
- **Tools:** `gcloud`, `bq`, `python3` (3.11 or newer for `tomllib` in `scripts/list_models.sh`), and `go` (only when
  running `tools/reembed` for an embedding-model change).
- **Reference corpus & baseline:** For canarying a switch, use `evaluate-pipeline-quality` with a baseline round of the
  same corpus version (`test/corpus/open_corpus_v2.csv`).
- **Role map:** See `references/model_roles.md` for every role's Go call sites, unused roles, reload behavior and
  audited hard-coded defaults.

## Procedure

Run repository commands from the repository root.

### 1. Inventory configured roles and hard-coded literals (read-only)

Run the offline inventory script to print every configured model role, whether Go code references it, any hard-coded
model or Vertex AI location literals in the repository, and whether each configured model has an entry in
`score_round.py`'s `PRICES` table:

```bash
bash .agents/skills/manage-models/scripts/list_models.sh
```

Back up the live config outside the repository, record its current generation, and check for drift against local
`configs/.env.toml`:

```bash
PROJECT="${PROJECT:-$(terraform -chdir=build/terraform output -raw project_id)}"
CONFIG_BUCKET="${CONFIG_BUCKET:-$(terraform -chdir=build/terraform output -raw config_bucket)}"
TS="$(date -u +%Y%m%d_%H%M%S)"
BACKUP="/tmp/media-search.env.toml.${TS}"

gcloud storage ls -a "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
gcloud storage cp "gs://${CONFIG_BUCKET}/.env.toml" "$BACKUP" --project="$PROJECT"
diff -u "$BACKUP" configs/.env.toml || true
```

Also inspect what is currently stored in BigQuery's `segment_embeddings` table when planning an embedding change:

```bash
bq query --project_id="$PROJECT" --use_legacy_sql=false \
  "SELECT model_name, ARRAY_LENGTH(embeddings) AS dims, COUNT(*) AS rows
   FROM \`${PROJECT}.media_ds.segment_embeddings\`
   GROUP BY model_name, dims
   ORDER BY model_name, dims"
```

### 2. Check location, availability, capabilities and lifecycle

- **Hard-coded `global` location caveat:** `NewCloudServiceClients` in `pkg/cloud/state.go` hard-codes
  `Location: "global"` on `genai.ClientConfig` (ignoring Terraform's `var.region` and `[application].location`), and
  `tools/reembed/main.go` also defaults `-location` to `"global"`. Every model you configure **must** be served on
  `global` in the target project. Moving to a regional-only model (or enforcing regional data residency) requires a Go
  code change rather than a config edit alone.
- **Check live documentation and project access:** At run time, check the official Vertex AI model availability,
  deprecation/retirement dates and pricing pages for each active and candidate model, and report exact dates with their
  sources. For `404` / "model not found" errors, verify both the exact model ID string and whether the model is enabled
  on `global` in the target project.
- **Match role capabilities:**
  - **Transcription (`[transcription].model`):** Requires `AudioTranscriptionConfig` with verbatim word timestamps over
    `GenerateContent` (`analyze/steps/analysis/transcript_steps.go`). Word timestamps enforce a 15-minute (900 s) audio
    request cap, so keep `[transcription].max_chunk_seconds <= 840` unless the candidate documents a different limit.
  - **Video analysis (`[agent_models.creative-flash]`):** Used by content type, content summary and segment summary.
    Requires video input with clipping offsets, structured JSON `ResponseSchema`, and sufficient `max_tokens`.
  - **Text embeddings (`[embedding_models.multi-lingual]`):** Requires `EmbedContent` on text and, when
    `output_dimensionality` is set, support for truncating output dimensions (omit or set `0` for native default).
  - **Unused roles:** `creative-pro`, `critical-flash`, `critical-pro` and `en-us` are not referenced by the pipeline's
    runtime Go code (see `references/model_roles.md`). Report them as unused rather than claiming a change to them
    affects analysis or search.

### 3. Canary an analysis or transcription model (one role at a time)

Change **one** role per canary so quality, latency and cost deltas stay attributable:

1. Edit `configs/.env.toml` for the single target role (keep `output_format = "application/json"` on agent roles, and do
   not mix prompt edits into the same switch).
   - If a hard-coded fallback or flag default (`transcriptionDefaults` in `analyze/steps/analysis/windowed_summary.go`
     for an empty `[transcription].model`, or `-model` / `-output-dimensionality` in `tools/reembed/main.go`) points at
     a retiring model, flag it as a follow-up code change instead of relying on defaults.
2. Show `diff -u "$BACKUP" configs/.env.toml` and ask for **explicit approval** before uploading.
3. Upload directly to the versioned config bucket (do **not** run `scripts/deploy_media_search.sh`, which deletes and
   recreates the Cloud Run service and overwrites `.env.toml` and `.env.local.toml` on every run due to its
   `gcloud storage objects list --stat` stdout capture bug):

   ```bash
   gcloud storage cp configs/.env.toml "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
   gcloud storage ls -a "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
   ```

   `media-analysis-job` reads `.env.toml` once at startup, so new executions pick up the change automatically without a
   job restart.
4. Test first on 1–2 short clips under **fresh object names** (step state lives in GCS custom metadata on the low-res
   proxy; reusing a name skips finished steps). Confirm there are no `404`s, schema validation failures, or unexpected
   429 bursts.
5. Run a canary round with `evaluate-pipeline-quality` (typically the `pr` set for a `Gemini Flash` / `Gemini Pro`
   analysis swap; include long files or the `release` set when changing the transcription model or checking 429
   behavior). Compare transcript coverage, segment integrity, boundary snapping, 429s, runtime and cost per media minute
   against the baseline.

### 4. Switch an embedding model or dimensionality (backfill first)

Embedding changes affect every already-indexed video and **must** follow this order to avoid hiding existing media from
search. `QrySequenceKnn` (`pkg/services/queries.go`) and `FindSegments` (`pkg/services/search.go`) filter
`VECTOR_SEARCH` on **both** `model_name` and `ARRAY_LENGTH(embeddings) = @dims`. Furthermore, `InitState` in
`web/apps/api_server/setup.go` copies `searchService.ModelName` and `EmbedConfig` **once at startup** — `media-search`
does **not** reload them when `.env.toml` changes on `ConfigTopic`.

*Changes when #56 and #59 merge:* also refresh shot embeddings (`tools/reembed -target=shots` for text; re-run analysis
for frame embeddings), and reload ontology concepts with `msctl ontology load -replace` so concept vectors match the new
model and dimensionality. #56 also raises the default `max_requests_per_minute` and `-rpm` to 300.

Read the target `NEW_EMBED_MODEL` and `NEW_EMBED_DIMS` (`0` for native default when `output_dimensionality` is omitted),
and pass them explicitly to `tools/reembed` (because `-model` and `-output-dimensionality` in `tools/reembed/main.go`
carry hard-coded defaults):

1. **Dry-run the backfill** to see how many segments need new embeddings and estimate runtime (`segments / rpm`, default
   `-rpm=100`):

   ```bash
   go run ./tools/reembed -project="$PROJECT" -dry-run \
     -model="$NEW_EMBED_MODEL" -output-dimensionality="$NEW_EMBED_DIMS"
   ```

2. **Ask for explicit approval**, then run the backfill (safe to interrupt with Ctrl-C and safe to re-run; it flushes
   batches of 100 rows and leaves existing rows for the old model untouched):

   ```bash
   go run ./tools/reembed -project="$PROJECT" \
     -model="$NEW_EMBED_MODEL" -output-dimensionality="$NEW_EMBED_DIMS"
   ```

   If the old model is still configured in `media-search`, live search keeps serving existing vectors uninterrupted
   while the backfill runs.

3. **Update `[embedding_models.multi-lingual]` in `configs/.env.toml` and upload** (show `diff -u` and ask for
   **explicit approval** first). Set `model` and `output_dimensionality` (or remove `output_dimensionality` to use the
   model's native default; optionally keep `[embedding_models.en-us]` aligned to avoid confusion, noting it is unused in
   code). Upload via `gcloud storage cp configs/.env.toml "gs://${CONFIG_BUCKET}/.env.toml"`. New `media-analysis-job`
   executions now write vectors for the new model and dimensionality.

4. **Catch-up backfill** (after approval) for any segments ingested while step 2–3 ran:

   ```bash
   go run ./tools/reembed -project="$PROJECT" \
     -model="$NEW_EMBED_MODEL" -output-dimensionality="$NEW_EMBED_DIMS"
   ```

5. **Restart the web service in place** (after **explicit approval**) so it re-reads `ModelName` and `EmbedConfig` at
   startup. Keep existing env vars, mounts and IAP intact — update with a harmless label rather than `--set-env-vars` or
   `scripts/deploy_media_search.sh`:

   ```bash
   SERVICE="${SERVICE:-$(terraform -chdir=build/terraform output -raw cloud_run_service_name 2>/dev/null || echo media-search)}"
   REGION="${REGION:-$(terraform -chdir=build/terraform output -raw cloud_run_region 2>/dev/null || echo us-central1)}"
   gcloud run services update "$SERVICE" \
     --project="$PROJECT" --region="$REGION" \
     --update-labels="config-reloaded=$(date -u +%Y%m%d-%H%M%S)"
   ```

6. **Verify:** Confirm `media_ds.segment_embeddings` has matching `model_name` and `dims` counts for all expected
   segments, verify search returns both a previously indexed video and a newly ingested fresh-name clip (if you cannot
   send an IAP-authenticated request from this environment, report the search hop as `not verified` rather than passing
   it).

### 5. Keep pricing tables in sync

Whenever you add a model or when Vertex AI list prices change, update:

- `PRICES` in `.agents/skills/evaluate-pipeline-quality/scripts/score_round.py` (USD per million input and output
  tokens). Without a matching key, `score_round.py` reports `usd: null` (`"no price in PRICES"`).
- `COST_PER_MEDIA_MIN` in `.agents/skills/evaluate-pipeline-quality/scripts/run_round.sh`, if a release-set canary
  shifts the measured cost per media minute materially.

Re-run `bash .agents/skills/manage-models/scripts/list_models.sh` to confirm every configured model appears in `PRICES`.
Always confirm prices against the official Vertex AI pricing page or Cloud Billing before quoting totals.

### 6. Record the decision and keep Terraform aligned

- `media_ds.segment_embeddings` stores `model_name` and `_derived/transcripts/<file>.json` stores `model`, **but
  `media_ds.media` has no column for the analysis model**. Record the switch date, previous and new `.env.toml`
  generations, and canary report in the PR or release notes.
- **Always edit `configs/.env.toml` locally, then upload it.** Never edit only in `config_bucket`, because
  `build/terraform/main.tf` manages `.env.toml` as a `google_storage_bucket_object` and the next `terraform apply`
  overwrites the bucket from the local file.
- If you add or remove a role table under `[agent_models]` or `[embedding_models]`, check `test/cloud/config_test.go`
  (it asserts exact table counts).

## Rollback

Always ask for explicit approval before rolling back. List generations on the versioned config bucket, then copy the
previous generation straight back to `gs://${CONFIG_BUCKET}/.env.toml` and locally to `configs/.env.toml` (do not rely
on a temporary `$BACKUP` file still existing):

```bash
gcloud storage ls -a "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
gcloud storage cp "gs://${CONFIG_BUCKET}/.env.toml#<PREV_GENERATION>" \
  "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
gcloud storage cp "gs://${CONFIG_BUCKET}/.env.toml#<PREV_GENERATION>" \
  configs/.env.toml --project="$PROJECT"
```

- **Analysis or transcription rollback:** New `media-analysis-job` executions immediately use the restored model.
- **Embedding rollback:** Also restart `$SERVICE` (using the in-place `gcloud run services update` command above) so it
  reloads the previous `ModelName` and `EmbedConfig`. Previously indexed rows for the old model remain intact in
  `segment_embeddings`; any files ingested while the new model was active will need `tools/reembed` run with the old
  `-model` and `-output-dimensionality` to become searchable under it.

## Pitfalls

- **`Location: "global"` is hard-coded** in `NewCloudServiceClients` (`pkg/cloud/state.go`), and `tools/reembed`
  defaults `-location` to `"global"`. Setting `[application].location` or `var.region` does not change the Vertex AI
  endpoint.
- **`media-search` caches `ModelName` and `EmbedConfig` at startup** (`InitState` in `web/apps/api_server/setup.go`);
  uploading `.env.toml` alone updates `media-analysis-job` for new files while leaving search queries on the old model.
- **Restarting `media-search` before `tools/reembed` finishes hides existing media** because `QrySequenceKnn` filters on
  both `model_name` and `ARRAY_LENGTH(embeddings) = @dims`.
- **Hard-coded defaults in code:** `transcriptionDefaults` (`analyze/steps/analysis/windowed_summary.go`) supplies a
  fallback if `[transcription].model` is empty, and `tools/reembed/main.go` supplies default `-model` and
  `-output-dimensionality`. Always pass those flags explicitly.
- **Rate-limit config quirks:** `NewQuotaAwareModel` (`pkg/cloud/wrappers.go`) passes `rate_limit` as the burst size to
  a 1 req/s limiter (not requests-per-second refill), and `[embedding_models.*].max_requests_per_minute` is not read by
  `generate_embeddings.go`.
- **Unused roles:** `creative-pro`, `critical-flash`, `critical-pro` and `en-us` have no runtime callers.
- **No analysis model column on `media_ds.media`:** Record switches externally; existing rows are not automatically
  re-analyzed.
- **Stale `PRICES`:** Update `PRICES` in `score_round.py` when adding a model or when list prices change.
- **Avoid `scripts/deploy_media_search.sh`:** It deletes/recreates the Cloud Run service and overwrites `.env.toml` and
  `.env.local.toml` on every run due to its stdout capture bug.
- **Fresh object names:** Step state is stored in GCS metadata; reuse skips finished steps.

## Output

Write a short model-change report containing:

- Current inventory from `scripts/list_models.sh` (active vs unused roles, any hard-coded literals, `PRICES` status).
- Candidate model(s), target role(s), capability check, `global` availability, and deprecation/retirement dates with
  sources.
- Canary results (link/summary from `evaluate-pipeline-quality`) or `tools/reembed` dry-run and backfill counts.
- Previous and new `gs://<config_bucket>/.env.toml` generations, whether `media-search` was restarted, and whether
  `score_round.py` `PRICES` was updated.
- Exact rollback command (and whether a rollback was performed).

## Done when

Every configured role is read from `configs/.env.toml` (not guessed), `scripts/list_models.sh` ran, every mutating or
costly step (`tools/reembed`, config upload, `media-search` update, canary/smoke uploads, rollback) had explicit
approval, embedding swaps ran backfill-before-restart, `PRICES` is in sync (or flagged if pending), and the rollback
generation is recorded.
