---
name: configure-media-analysis
description: Edits prompt templates, content types, categories, transcription and segmentation settings in configs/.env.toml (and .env.local.toml layering), lints the result, uploads it to the versioned config bucket and verifies it on 1–2 clips under fresh object names. Use when tailoring what the analysis pipeline extracts or how it transcribes and segments media. Don't use to switch or evaluate models or update pricing (manage-models), deploy or upgrade infrastructure (deploy-media-search), debug a single failed file (operate-media-pipeline), or run a full corpus regression round (evaluate-pipeline-quality).
---

# Configure Media Analysis

Change what the media-analysis pipeline extracts — and how it transcribes and segments video — without breaking running
jobs or the web app.

This skill covers `configs/.env.toml` and `configs/.env.local.toml` (prompt templates, `[content_type]`, `[categories]`,
`[transcription]`, `[segmentation]`), uploading changes to the versioned configuration bucket, verifying them on 1–2
short clips from the open reference corpus under fresh object names, and rolling back if needed. It builds on
`docs/PromptConfiguration.md` and `pkg/model/schemas.go` rather than copying them.

## Before you start

- **A deployed pipeline.** Read `project_id`, `high_res_bucket`, `low_res_bucket`, `config_bucket` and
  `cloud_run_region` from `terraform -chdir=build/terraform output`, or from `PROJECT`, `HIRES`, `LOWRES`,
  `CONFIG_BUCKET` and `REGION` environment variables.
- **Tools:** `gcloud`, `bq` and `python3` (3.11 or newer for `tomllib` in `scripts/lint_config.sh`), authenticated to
  the target project.
- **Reference corpus (for verification):** `test/corpus/open_corpus_v2.csv` fetched with
  `test/corpus/get_open_corpus.sh` (fetch just the 1–2 clips you need if you do not already keep a copy in a bucket).

## How configuration is layered and applied

- **Two-file layering (`LoadConfig` in `pkg/cloud/utils.go`):** Decodes `<GCP_CONFIG_PREFIX>/.env.toml` first and then
  overlays `.env.<GCP_RUNTIME>.toml`. Both `analyze/common/genai_run_config.go` and `web/apps/api_server/setup.go`
  default `GCP_RUNTIME` to `local`, so `.env.local.toml` overrides `.env.toml`. Terraform writes `configs/.env.local.toml`
  from `configs/example_.env.local.toml` with `google_project_id`, `high_res_input_bucket` and `low_res_output_bucket`.
- **`media-analysis-job` reads once at startup:** It mounts `config_bucket` via GCS FUSE at `/mnt/<config_bucket>` and
  reads `.env.toml` plus `.env.local.toml` once per execution. It does **not** subscribe to `ConfigTopic`. New executions
  pick up an uploaded `.env.toml` automatically; already-running executions keep the config they started with.
- **`media-search` hot-reloads config and templates:** The web app subscribes to `ConfigTopic`
  (`media_config_update_events_subscription`) and runs `MediaConfigUpdateCommand`
  (`pkg/commands/media_config_update.go`), polling up to 5 times (10 s apart) for the mounted file's modification time
  to update, then calling `Config.Replace` and `TemplateService.UpdateTemplates`. Note that `pkg/cloud/templates.go`
  **panics** if a Go `text/template` fails to parse — always lint before uploading. (Also note `searchService.ModelName`
  and `EmbedConfig` are copied once at startup in `InitState`; use `manage-models` if you are changing embedding models.)
- **Bucket-key mismatch:** `configs/.env.toml` contains blank `hires_input_bucket` and `lowres_output_bucket` keys,
  while `Storage` in `pkg/cloud/config.go` binds `high_res_input_bucket` and `low_res_output_bucket` (the names used in
  `configs/example_.env.local.toml`). Set bucket names in `.env.local.toml` (via Terraform) using the `high_res_` /
  `low_res_` spelling, not the blank keys in `.env.toml`.
- **Terraform and deploy script:** Always edit `configs/.env.toml` locally, then upload it — never edit only in
  `config_bucket`, because `build/terraform/main.tf` manages both `.env.toml` and `.env.local.toml` as
  `google_storage_bucket_object` resources and the next `terraform apply` overwrites the bucket from the local file. Do
  **not** run `scripts/deploy_media_search.sh` to push config: it deletes and recreates `media-search` and always
  overwrites `.env.toml` and `.env.local.toml` with local files because its `gcloud storage objects list --stat`
  existence check captures stdout alongside `echo $?`.

## Procedure

Run repository commands from the repository root.

1. **Snapshot the live config and explain the change.** Download the live `gs://<config_bucket>/.env.toml` outside the
   repository, record its current object generation, and diff it against local `configs/.env.toml`:

   ```bash
   PROJECT="${PROJECT:-$(terraform -chdir=build/terraform output -raw project_id)}"
   CONFIG_BUCKET="${CONFIG_BUCKET:-$(terraform -chdir=build/terraform output -raw config_bucket)}"
   TS="$(date -u +%Y%m%d_%H%M%S)"
   BACKUP="/tmp/media-search.env.toml.${TS}"

   gcloud storage ls -a "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
   gcloud storage cp "gs://${CONFIG_BUCKET}/.env.toml" "$BACKUP" --project="$PROJECT"
   diff -u "$BACKUP" configs/.env.toml || true
   ```

   If the live file differs from local `configs/.env.toml`, stop and reconcile before editing so you don't silently undo
   an existing customization. Show the current values for the area being changed and explain what each key does (see
   `references/config_reference.md`).

2. **Edit locally and lint before upload.** Keep `.env.local.toml` for project/bucket overrides; edit `configs/.env.toml`
   for shared prompts, content types, categories, transcription and segmentation settings.

   - **When adding a content type:**
     1. Add the name to `[content_type].types`. Because `getContentTypLogicFunc` in
        `analyze/steps/analysis/content_type_step.go` matches via case-insensitive substring (`strings.Contains`) in
        list order, put more specific names before shorter prefixes (for example, `"news_report"` before `"news"`) or
        use distinct names.
     2. Add a matching `[prompt_templates.<type>]` table with `system_instructions`, `summary` and `segment`. If a name
        in `types` has no `[prompt_templates.<type>]` table, `GetTemplateBy` returns `nil` and the analysis job panics
        with a nil-pointer dereference.
     3. Ensure the prompts align with the JSON schemas in `pkg/model/schemas.go` and use only valid template variables
        (see `references/config_reference.md`).
     4. If you also want the name included in `{{ .CATEGORIES }}` for the `media.category` output field, add a
        `[categories.<type>]` table (and note that `TestConfig` in `test/cloud/config_test.go` asserts
        `len(config.Categories) == 5` if you commit the change).
   - **When editing prompts or parameters:** Do not edit `[agent_models.*].model`, `[embedding_models.*].model` or
     `[transcription].model` here — route model changes to `manage-models`.

   Run the read-only linter (pass `configs/.env.local.toml` as a second argument if present):

   ```bash
   bash .agents/skills/configure-media-analysis/scripts/lint_config.sh configs/.env.toml
   ```

   `lint_config.sh` derives expected field types directly from `pkg/cloud/config.go` and runs a template syntax
   **pre-check** (Go's `text/template` in `pkg/cloud/templates.go` is the real parser, and a template that passes lint
   can still fail at execution if it references fields or actions the code doesn't supply). Fix every `ERROR` and review
   every `WARN` before proceeding.

3. **Show the diff and ask for approval.** Print the unified diff against `$BACKUP` and call out any added/removed
   content types, template edits, or changes to transcription/segmentation limits. Wait for an explicit yes before
   uploading.

4. **Upload directly to the versioned config bucket.** `config_bucket` has object versioning enabled
   (`build/terraform/modules/config_res/main.tf`), so uploading creates a new generation without losing the prior one:

   ```bash
   gcloud storage cp configs/.env.toml "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
   gcloud storage ls -a "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
   ```

   Record the previous and new generation numbers. If `media-search` is running and you changed prompt templates, allow
   up to ~1 minute for the GCS FUSE mount and check its logs for reload issues.

5. **Verify on 1–2 clips under fresh object names.** Ask for explicit approval before uploading test media (note the
   estimated cost is a few cents per short clip at list price).

   **Always use a fresh object name** (for example `<stem>__cfg_<tag>_<utc>.<ext>`). Each pipeline step stores its
   completion state in GCS custom metadata on the low-res proxy, so reusing an existing object name skips finished steps
   and won't test your new config. (To keep the old name instead, clean it up first with `scripts/cleanup_media_file.sh`
   — see `operate-media-pipeline`.)

   Pick 1–2 short clips from `test/corpus/open_corpus_v2.csv` that exercise the changed setting:

   | What changed | Suggested open-corpus clip(s) |
   | --- | --- |
   | General prompt / summary / segment wording | `gs01` (`googlework_short.mp4`, 35 s), `gs10` (`jane_goodall.mp4`, 163 s) |
   | New news/sports content type | `ia10` (`universal_newsreel_1963_09_26_ia.mp4`, 359 s, news with a sports story) |
   | `scene_threshold` / cut snapping | `gs07` (`gbikes_dinosaur.mp4`, 43 s, many shots) |
   | `silence_noise_db` / `silence_min_ms` / no-speech | `gs04` (`cat.mp4`, 15 s, no audio), `bl01r` (`big_buck_bunny_2008_720p.avi`, 596 s, music/no speech) |

   Copy the chosen clip(s) into `high_res_bucket` (never move your source copy):

   ```bash
   HIRES="${HIRES:-$(terraform -chdir=build/terraform output -raw high_res_bucket)}"
   LOWRES="${LOWRES:-$(terraform -chdir=build/terraform output -raw low_res_bucket)}"
   REGION="${REGION:-$(terraform -chdir=build/terraform output -raw cloud_run_region)}"
   SUFFIX="__cfg_$(date -u +%Y%m%d_%H%M%S)"
   OBJ_MP4="googlework_short${SUFFIX}.mp4"

   gcloud storage cp "gs://<your-bucket>/open_corpus_v2/googlework_short.mp4" \
     "gs://${HIRES}/${OBJ_MP4}" --project="$PROJECT"
   ```

   For non-MP4 sources (such as `.avi` or `.webm`), keep the original extension on the high-res upload; the proxy and
   all BigQuery/derived outputs always use `<stem>${SUFFIX}.mp4`.

6. **Inspect and compare output fields.** Wait for the matching `media-analysis-job` execution to finish, then check
   which prompt profile ran and inspect the stored output:

   ```bash
   gcloud run jobs executions list --job=media-analysis-job --region="$REGION" --project="$PROJECT" --limit=10

   # Confirm which content type (prompt profile) was actually selected:
   gcloud storage objects describe "gs://${LOWRES}/${OBJ_MP4}" --project="$PROJECT" --format=json | \
     python3 -B -c 'import json,sys; o=json.load(sys.stdin); md=o.get("metadata") or o.get("custom_fields") or {}; print(md.get("ims_content_type"))'

   # Inspect the BigQuery media row and segment boundaries:
   bq query --project_id="$PROJECT" --use_legacy_sql=false \
     --parameter="suffix:STRING:/${OBJ_MP4}" \
     "SELECT id, title, category, length_in_seconds, transcript_status, transcript_coverage,
             ARRAY_LENGTH(segments) AS seg_count
      FROM \`${PROJECT}.media_ds.media\`
      WHERE ENDS_WITH(media_url, @suffix)"

   bq query --project_id="$PROJECT" --use_legacy_sql=false \
     --parameter="suffix:STRING:/${OBJ_MP4}" \
     "SELECT s.sequence, s.start_ms, s.end_ms, s.boundary_source, LEFT(s.script, 140) AS script_preview
      FROM \`${PROJECT}.media_ds.media\`, UNNEST(segments) AS s
      WHERE ENDS_WITH(media_url, @suffix)
      ORDER BY s.sequence"
   ```

   **Content-type detection caveat:** `content_type_step.go` inspects only the **first 30 seconds** of the video and
   auto-detection mismatches short or sample clips often (especially when only `trailer` and `sports` exist, or when a
   clip opens on titles/logos/narration). Always verify `ims_content_type` matched the prompt profile you edited before
   concluding whether a prompt edit worked; if it fell back to `default_type` or picked the wrong type, tune
   `[content_type].prompt_template` (or temporarily point `default_type` on a test deployment only, and restore it).

   When tuning transcription or segmentation, also inspect `gs://${LOWRES}/_derived/transcripts/${OBJ_MP4}.json` and
   `gs://${LOWRES}/_derived/boundaries/${OBJ_MP4}.json`. Compare the relevant output fields against a baseline run of
   the same clip (or note if no baseline exists).

7. **Decide: keep, expand or roll back.** Present the before/after comparison and explicitly offer to roll back to the
   previous config generation. If keeping a broad prompt or segmentation change, suggest validating it at scale with
   `evaluate-pipeline-quality` (`pr` set). Leave the verification clips in place unless the operator asks to remove them
   with `scripts/cleanup_media_file.sh`.

## Rollback

Always ask for explicit approval before rolling back. List generations on the versioned config bucket, then copy the
previous generation straight back to `gs://${CONFIG_BUCKET}/.env.toml` and locally to `configs/.env.toml` so Terraform
does not re-apply the reverted change later (do not rely on a temporary `$BACKUP` file still existing):

```bash
gcloud storage ls -a "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
gcloud storage cp "gs://${CONFIG_BUCKET}/.env.toml#<PREV_GENERATION>" \
  "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
gcloud storage cp "gs://${CONFIG_BUCKET}/.env.toml#<PREV_GENERATION>" \
  configs/.env.toml --project="$PROJECT"
```

New `media-analysis-job` executions immediately use the restored file; `media-search` hot-reloads via `ConfigTopic`.

## Pitfalls

See `references/config_reference.md` for full details. The main traps:

- **Content-type auto-detection only reads the first 30 seconds** and frequently mismatches short/sample clips; always
  check `ims_content_type` before judging a prompt edit.
- **Missing `[prompt_templates.<type>]` panics** when `types` includes a name without a matching template table.
- **Invalid Go template syntax panics** in `pkg/cloud/templates.go` both at job startup and during `media-search` hot
  reload.
- **`content_type.types` matches by substring in list order** (`strings.Contains`), not exact equality.
- **`[content_type]` and `[categories]` are separate:** `[content_type]` picks the prompt profile
  (`[prompt_templates.<type>]`); `[categories]` only populates `{{ .CATEGORIES }}` in the summary prompt (used for
  `media.category`).
- **Content-type system instructions come from `[agent_models.creative-flash]`**, whereas summary and segment steps use
  `[prompt_templates.<type>].system_instructions` (and missing/empty `creative-flash` system instructions panic at
  runtime).
- **Existing media is not re-analyzed** after uploading `.env.toml`; re-ingest under a fresh name (or clean up first).
- **Silent fallbacks:** `[segmentation].silence_noise_db >= 0` silently becomes `-35`; any `[segmentation].mode` other
  than `"windowed"` runs legacy chunked mode; invalid `scene_threshold` falls back to `"0.3"`.
- **Unused keys:** `hires_input_bucket`, `lowres_output_bucket`, `[categories.*].{system_instructions,summary,segment}`,
  `[application].location`, `[application].thread_pool_size`, `[agent_models.*].enable_google` and
  `[embedding_models.*].max_requests_per_minute` are not read by the Go code.
- **Avoid `scripts/deploy_media_search.sh`:** it deletes/recreates `media-search` and overwrites `.env.toml` and
  `.env.local.toml` on every run due to a stdout capture bug.

## Output

Write a short summary containing:

- The backup path and the previous and new `gs://<config_bucket>/.env.toml` generation numbers.
- The `lint_config.sh` output (0 errors, plus any warnings and why they were accepted).
- The unified diff applied to `.env.toml` and confirmation of approval.
- The verification clip(s) uploaded (exact object names and suffix), `ims_content_type` observed, and before/after
  comparison of the changed fields.
- Whether the change was kept or rolled back, plus the exact rollback command (or generation restored).

## Done when

`lint_config.sh` passes with zero errors, the upload and verification clips ran only after explicit approval,
`ims_content_type` confirmed the intended prompt profile ran on the sample clip, before/after fields are reported from
actual BigQuery/GCS output, and the rollback generation is recorded (or rollback was executed and verified).
