---
name: deploy-media-search
description: Stands up, upgrades and smoke-tests a Media Search Solution deployment on Google Cloud (Terraform, Cloud Build images, Cloud Run jobs and web app, and config upload). Use when deploying the pipeline to a project, upgrading an existing deployment to a new release, or checking that a deployment is healthy. Don't use for editing prompts or analysis settings, switching or evaluating models, debugging a single failed file, or running a full corpus evaluation round.
---

# Deploy Media Search

Stand up a new deployment of the media-search pipeline, or upgrade an existing one to a new release, and prove it works
end to end with a single smoke clip.

This skill covers the Terraform stack under `build/terraform/`, the three container images (`media-search`,
`proxy-generator` and `media-analysis`), the two Cloud Run jobs and Cloud Workflows, the Cloud Run web app, and
uploading `configs/.env.toml` and `configs/.env.local.toml`. It follows the repository's `README.md` (Deployment Guide
and sections 5–7) rather than copying it.

## Before you start

- **A Google Cloud project with billing enabled.**
- **Tools:** `git`, `gcloud` (with the `beta` component for `services identity create`, IAP enablement and IAP IAM
  bindings), `terraform`, `bq`, `python3` and `curl` (to fetch the smoke clip). `ffprobe` is optional, for checking the
  generated proxy's width and MP4 `moov` atom.
- **IAM on the deployer account:** `roles/owner` or `roles/editor`, or least-privilege roles. Start from the list in
  `README.md` (`serviceusage.serviceUsageAdmin`, `artifactregistry.admin`, `storage.admin`, `bigquery.admin`,
  `iam.serviceAccountAdmin`, `resourcemanager.projectIamAdmin`, `cloudbuild.builds.builder`, `run.admin`, `iap.admin`).
  Because `build/terraform/` also creates Cloud Workflows, Eventarc triggers and Pub/Sub resources and attaches custom
  service accounts, least-privilege deployers also need `roles/workflows.admin`, `roles/eventarc.admin`,
  `roles/pubsub.admin` and `roles/iam.serviceAccountUser`.
- **APIs and service agents:** `scripts/setup_terraform.sh` enables 11 APIs (`aiplatform`, `artifactregistry`,
  `cloudbuild`, `cloudresourcemanager`, `eventarc`, `iam`, `iap`, `pubsub`, `run`, `storage`, `workflows`), creates the
  service agents for `aiplatform`, `workflows` and `eventarc`, waits 60 s, and grants them their roles. Also ensure
  `bigquery.googleapis.com` is enabled (usually enabled by default), along with `logging.googleapis.com`,
  `monitoring.googleapis.com` and `cloudtrace.googleapis.com`.
- **Configured models:** Read the active model IDs from `configs/.env.toml` (and, on an existing deployment,
  `gs://<config_bucket>/.env.toml`) under `[transcription]`, `[agent_models.*]` and `[embedding_models.*]`. Do not
  assume or hard-code model versions. `NewCloudServiceClients` in `pkg/cloud/state.go` calls Vertex AI on the `global`
  location (not `var.region` or `[application].location`); confirm each configured model is available on `global` in the
  target project before deploying.
- **Fixed locations to note upfront:** `build/terraform/modules/bigquery/main.tf` sets the `media_ds` dataset location
  to `US` regardless of `var.region`, and `pkg/cloud/state.go` calls Vertex AI on `global`.
- **Config editing rule:** Always edit `configs/.env.toml` locally, then upload it. Never edit only in `config_bucket`,
  because `build/terraform/main.tf` manages `.env.toml` as `google_storage_bucket_object.configuration_env_file` and the
  next `terraform apply` overwrites the bucket from the local file.
- **Cloud Build machine size:** Neither `gcloud_build_app`, `proxy_generator_container` and `media_analysis_container`
  in `build/terraform/main.tf` nor `cloudbuild.yaml` sets a machine type, so Terraform submits all three Bazel-based
  Docker builds on the default `e2-standard-2` (2 vCPUs) workers, where compiling protobuf and Go dependencies from
  scratch takes roughly 18–31 minutes per image. When running manual `gcloud builds submit` calls, pass
  `--machine-type=e2-highcpu-8` (about 2–3× faster at roughly the same cost per build; free-tier build minutes apply
  only to `e2-standard-2`). See `references/troubleshooting.md`.

## Fresh deployment

Run every repository command from the repository root.

1. **Run preflight (read-only).** Run:

   ```bash
   bash .agents/skills/deploy-media-search/scripts/preflight.sh
   ```

   Pass `config` to run the offline checks only (tools, `terraform.tfvars`, and configured model roles in
   `configs/.env.toml`). Fix any missing tool, auth, or API before proceeding.

2. **Bootstrap a fresh project (if needed).** If the APIs, service agents, or `build/terraform/terraform.tfvars` are not
   ready yet, have the operator run:

   ```bash
   chmod +x scripts/*.sh
   scripts/setup_terraform.sh
   ```

   Run it from the repository root (it invokes `scripts/gcloud_login.sh` by relative path) and note that it is
   interactive (it prompts for the project ID and may open a login flow). Then re-run `scripts/preflight.sh` to confirm.

3. **Set Terraform variables.** In `build/terraform/terraform.tfvars` (copied from
   `build/terraform/terraform.tfvars.example`, and gitignored), set:

   | Variable | Requirement |
   | --- | --- |
   | `project_id` | Target Google Cloud project ID |
   | `high_res_bucket` | Globally unique bucket name for uploaded high-res media |
   | `low_res_bucket` | Globally unique bucket name for generated proxies and `_derived/` outputs |
   | `config_bucket` | Globally unique bucket name for `.env.toml` and `.env.local.toml` |
   | `region` | Optional; defaults to `us-central1` |

   Leave `media_low_res_schema_name` at its default (`media_low_res_schema`) unless needed.

4. **Initialize and plan Terraform.** Write the plan file outside the repository (`.gitignore` does not ignore
   `*.tfplan`):

   ```bash
   terraform -chdir=build/terraform init
   terraform -chdir=build/terraform plan -out=/tmp/media-search.tfplan
   ```

   Show the plan summary (adds, changes, destroys) to the operator. Call out **every destroy or replacement on its own
   line**. Note explicitly that all three Cloud Storage buckets set `force_destroy = true`, while the BigQuery tables
   (`media_ds.media` and `media_ds.segment_embeddings`) set `deletion_protection = true` and `media_ds` sets
   `delete_contents_on_destroy = false`. Also call out any overwrite of `.env.toml` or `.env.local.toml` in
   `config_bucket`.

5. **Ask for explicit approval.** Wait for a clear yes before running `terraform apply`. Never apply unasked.

6. **Apply Terraform.**

   ```bash
   terraform -chdir=build/terraform apply /tmp/media-search.tfplan
   rm -f /tmp/media-search.tfplan
   ```

   Expect roughly 30 minutes on default `e2-standard-2` workers. If Eventarc triggers fail with a transient permission
   error (even with the 60 s `time_sleep.wait_for_iam_propagation` in `build/terraform/modules/workflow/main.tf`) or if
   the three parallel builds race to create the regional Cloud Build bucket on the first run, follow
   `references/troubleshooting.md` and re-run `terraform apply`.

   Verify that `configs/.env.local.toml` was written with `google_project_id`, `high_res_input_bucket` and
   `low_res_output_bucket`, and that both `.env.toml` and `.env.local.toml` are in `gs://<config_bucket>/`.

7. **Deploy the web app (`media-search`).** Ask for explicit approval first, then run from the repository root:

   ```bash
   scripts/deploy_media_search.sh
   ```

   Warn the operator before running it: the script **deletes and recreates** any existing Cloud Run service
   (`cloud_run_service_name`), re-uploads local `configs/.env.toml` and `configs/.env.local.toml`, enables IAP on Cloud
   Run (Preview; see `README.md` for the load-balancer alternative), and prompts interactively via `/dev/tty` for IAP and
   bucket IAM bindings (each loop adds at most one `user` or `domain`, or `quit` to skip). Note that IAP permission
   changes can take up to 7 minutes to propagate.

8. **Record deployed versions.** Save the Terraform outputs, the Cloud Run service URL and active revision, and the
   Artifact Registry digests (`@sha256:...`) for all three images (`$SERVICE`, `proxy-generator`, `media-analysis`)
   under `${REGION}-docker.pkg.dev/${PROJECT}/media-search-repo/`:

   ```bash
   PROJECT="${PROJECT:-$(terraform -chdir=build/terraform output -raw project_id)}"
   REGION="${REGION:-$(terraform -chdir=build/terraform output -raw cloud_run_region 2>/dev/null || echo us-central1)}"
   SERVICE="${SERVICE:-$(terraform -chdir=build/terraform output -raw cloud_run_service_name 2>/dev/null || echo media-search)}"

   for img in "$SERVICE" proxy-generator media-analysis; do
     echo "$img $(gcloud artifacts docker images describe \
       "${REGION}-docker.pkg.dev/${PROJECT}/media-search-repo/${img}:latest" \
       --project="$PROJECT" --format='value(image_summary.digest)')"
   done
   ```

9. **Run the smoke test** (below).

## Upgrading an existing deployment

1. **Read release notes and snapshot current state.** Check `CHANGELOG.md` and `README.md` section 7 for the target
   release. Resolve `PROJECT`, `REGION` and `SERVICE` from Terraform outputs (`cloud_run_region`,
   `cloud_run_service_name`). Record the current image digests, the active `$SERVICE` revision, the current env vars on
   `media-analysis-job` (`GCP_CONFIG_PREFIX`, `TASK_MAX_RETRIES`), `generate-proxy-job` (`OUTPUT_FOLDER`), and
   `$SERVICE` (`GCP_CONFIG_PREFIX`). Download a local backup of `gs://<config_bucket>/.env.toml` (outside the repo) and
   diff it against `configs/.env.toml`.

2. **Plan and apply Terraform first.** Always apply infrastructure changes **before** pointing `media-analysis-job` at a
   newer image: an updated analysis image cannot write to a `media` table missing new columns (adding nullable columns
   does not alter existing rows), and `analyze-workflow` must keep the `^_derived/` skip rule and updated job
   retry/timeout settings (`max_retries = 3`, `TASK_MAX_RETRIES`, `timeout = 10800s`).

   When #49, #52, #54–#60 merge, run `terraform apply` before updating images. Those PRs add BigQuery tables and columns
   (`segments.shots`, `shot_embeddings`, per-shot transcript fields, the `ontology` dataset, `asset_profile.run_id`, the
   `asset_concepts` view) and a `_derived/clips/` lifecycle rule. All of it is additive, so rolling images back
   afterwards is safe.

   Run `terraform -chdir=build/terraform plan -out=/tmp/media-search.tfplan`, call out any destroys/replacements and any
   `google_storage_bucket_object` overwrite of `.env.toml` (reconcile live customizations first; `config_bucket` also
   has versioning enabled), obtain **explicit approval**, and run `terraform apply`.

   Note: `gcloud_build_app`, `proxy_generator_container` and `media_analysis_container` use `terraform-google-gcloud`,
   so `terraform apply` does **not** rebuild images on source edits alone.

3. **Rebuild changed images with `e2-highcpu-8`.** Ask for explicit approval before starting builds, and rebuild only
   the images whose code changed. Read `PROJECT`, `REGION` and `SERVICE` from `terraform -chdir=build/terraform output`
   (or the environment), and reuse the Terraform-managed Cloud Build service account
   (`cloud-build@${PROJECT}.iam.gserviceaccount.com`) and `--default-buckets-behavior=regional-user-owned-bucket`:

   ```bash
   PROJECT="${PROJECT:-$(terraform -chdir=build/terraform output -raw project_id)}"
   REGION="${REGION:-$(terraform -chdir=build/terraform output -raw cloud_run_region 2>/dev/null || echo us-central1)}"
   SERVICE="${SERVICE:-$(terraform -chdir=build/terraform output -raw cloud_run_service_name 2>/dev/null || echo media-search)}"
   CB_SA="projects/${PROJECT}/serviceAccounts/cloud-build@${PROJECT}.iam.gserviceaccount.com"

   # Analysis job (analyze/steps/analysis/Dockerfile)
   gcloud builds submit . \
     --project="$PROJECT" --region="$REGION" \
     --machine-type=e2-highcpu-8 \
     --default-buckets-behavior=regional-user-owned-bucket \
     --service-account="$CB_SA" \
     --config=cloudbuild.yaml \
     --substitutions="_REGION=${REGION},_DOCKER_REPO=media-search-repo,_DOCKER_FILE=analyze/steps/analysis/Dockerfile,_CONTAINER_NAME=media-analysis"

   # Proxy generator (analyze/steps/proxy/Dockerfile)
   gcloud builds submit . \
     --project="$PROJECT" --region="$REGION" \
     --machine-type=e2-highcpu-8 \
     --default-buckets-behavior=regional-user-owned-bucket \
     --service-account="$CB_SA" \
     --config=cloudbuild.yaml \
     --substitutions="_REGION=${REGION},_DOCKER_REPO=media-search-repo,_DOCKER_FILE=analyze/steps/proxy/Dockerfile,_CONTAINER_NAME=proxy-generator"

   # Web app (root Dockerfile)
   gcloud builds submit . \
     --project="$PROJECT" --region="$REGION" \
     --machine-type=e2-highcpu-8 \
     --default-buckets-behavior=regional-user-owned-bucket \
     --service-account="$CB_SA" \
     --tag="${REGION}-docker.pkg.dev/${PROJECT}/media-search-repo/${SERVICE}"
   ```

   Resolve and record the pushed `@sha256:...` digest for each rebuilt image using
   `gcloud artifacts docker images describe`.

4. **Update Cloud Run resources in place.** Ask for **explicit approval**, showing the exact old and new image digests.
   Prefer `gcloud run jobs update` and `gcloud run services update` over re-running `scripts/deploy_media_search.sh` so
   the live web app isn't deleted and recreated:

   ```bash
   REPO="${REGION}-docker.pkg.dev/${PROJECT}/media-search-repo"
   gcloud run jobs update media-analysis-job \
     --project="$PROJECT" --region="$REGION" --image="${REPO}/media-analysis@${ANALYSIS_DIGEST}"

   gcloud run jobs update generate-proxy-job \
     --project="$PROJECT" --region="$REGION" --image="${REPO}/proxy-generator@${PROXY_DIGEST}"

   gcloud run services update "$SERVICE" \
     --project="$PROJECT" --region="$REGION" --image="${REPO}/${SERVICE}@${APP_DIGEST}"
   ```

   Updating `--image` alone keeps existing env vars, mounts, IAP and IAM. If you also need to adjust an env var, use
   `--update-env-vars` — **never** `--set-env-vars` without listing every existing variable, or `GCP_CONFIG_PREFIX`,
   `TASK_MAX_RETRIES` or `OUTPUT_FOLDER` will be dropped.

5. **Upload `.env.toml` (if changed outside Terraform).** Edit `configs/.env.toml` locally first (never edit only in
   `config_bucket`, because the next `terraform apply` overwrites the bucket from the local file), then upload after
   approval:

   ```bash
   CONFIG_BUCKET="${CONFIG_BUCKET:-$(terraform -chdir=build/terraform output -raw config_bucket)}"
   gcloud storage cp configs/.env.toml "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
   ```

   `media-analysis-job` reads `.env.toml` and `.env.local.toml` once at startup, so new executions pick up changes
   automatically. `$SERVICE` subscribes to `media_config_update_events_subscription` and reloads config and templates,
   **except** `searchService.ModelName` and `EmbedConfig`, which are read once at startup (`InitState` in
   `web/apps/api_server/setup.go`); if `[embedding_models.multi-lingual]` changed, also update or restart `$SERVICE`.

6. **Backfill embeddings if the embedding model or dimensionality changed.** `QrySequenceKnn` (`pkg/services/queries.go`)
   and `FindSegments` (`pkg/services/search.go`) filter `VECTOR_SEARCH` by both `model_name` and `dims`, so previously
   processed media won't appear in search until re-embedded. Check `README.md` section 7 and (after explicit approval)
   run:

   ```bash
   go run ./tools/reembed -project="$PROJECT" -dry-run \
     -model="$EMBED_MODEL" -output-dimensionality="$EMBED_DIMS"
   go run ./tools/reembed -project="$PROJECT" \
     -model="$EMBED_MODEL" -output-dimensionality="$EMBED_DIMS"
   ```

   Read `EMBED_MODEL` and `EMBED_DIMS` from `[embedding_models.multi-lingual]` in `configs/.env.toml`. (If the task is
   evaluating or choosing a new model rather than applying a release upgrade, stop and use `manage-models` instead.)

7. **Run the smoke test** (below). Confirm existing BigQuery rows were untouched.

## Smoke test

Use the 1-clip `smoke` set from the open reference corpus (`test/corpus/open_corpus_v2.csv`: `gs01`,
`googlework_short.mp4`, 35 s, 1.49 MB, low resolution, short speech; costs cents). Confirm approval before uploading.

1. **Fetch the clip (verified against SHA-256):**

   ```bash
   SET=smoke bash test/corpus/get_open_corpus.sh test/corpus/open_corpus_v2.csv /tmp/open_corpus_smoke
   ```

2. **Upload under a fresh object name.** Step state is stored on GCS object metadata, so reusing a name skips finished
   steps.

   ```bash
   HIRES="${HIRES:-$(terraform -chdir=build/terraform output -raw high_res_bucket)}"
   LOWRES="${LOWRES:-$(terraform -chdir=build/terraform output -raw low_res_bucket)}"
   OBJ="googlework_short__smoke_$(date -u +%Y%m%d_%H%M%S).mp4"
   gcloud storage cp /tmp/open_corpus_smoke/googlework_short.mp4 "gs://${HIRES}/${OBJ}" --project="$PROJECT"
   ```

3. **Verify each hop and record the evidence:**

   - **Proxy (`generate-proxy-job`):** Wait for `gs://${LOWRES}/${OBJ}` to appear and confirm the `generate-proxy-job`
     execution for `INPUT_FILE=${HIRES}/${OBJ}` succeeded:

     ```bash
     gcloud storage objects describe "gs://${LOWRES}/${OBJ}" --project="$PROJECT" --format='value(name,size,updated)'
     gcloud run jobs executions list --job=generate-proxy-job --region="$REGION" --project="$PROJECT" --limit=10
     ```

     Optionally verify the proxy is not upscaled (width `<= 740` px and matching the low-res source) and has its `moov`
     atom before `mdat` (faststart; see `references/troubleshooting.md`).

   - **Analysis (`media-analysis-job`) and `_derived/` skip:** Wait for `media-analysis-job` execution matching
     `INPUT_FILE=${LOWRES}/${OBJ}` to succeed, confirm `gs://${LOWRES}/_derived/transcripts/${OBJ}.json` exists (when
     `[transcription].enabled = true`), and verify `analyze-workflow` did not launch jobs for `_derived/` objects:

     ```bash
     gcloud run jobs executions list --job=media-analysis-job --region="$REGION" --project="$PROJECT" --limit=10
     gcloud storage objects describe "gs://${LOWRES}/_derived/transcripts/${OBJ}.json" \
       --project="$PROJECT" --format='value(name,size)'
     gcloud workflows executions list analyze-workflow --location="$REGION" --project="$PROJECT" --limit=10
     ```

   - **BigQuery (`media_ds.media` and `media_ds.segment_embeddings`):** Confirm the media row has segments and the
     embeddings match `[embedding_models.multi-lingual].model`:

     ```bash
     bq query --project_id="$PROJECT" --use_legacy_sql=false \
       --parameter="suffix:STRING:/${OBJ}" \
       "SELECT id, title, category, length_in_seconds, frame_rate, transcript_status, transcript_coverage,
               ARRAY_LENGTH(segments) AS seg_count
        FROM \`${PROJECT}.media_ds.media\`
        WHERE ENDS_WITH(media_url, @suffix)"

     bq query --project_id="$PROJECT" --use_legacy_sql=false \
       --parameter="suffix:STRING:/${OBJ}" \
       "SELECT e.model_name, COUNT(*) AS embed_rows, ARRAY_LENGTH(ANY_VALUE(e.embeddings)) AS dims
        FROM \`${PROJECT}.media_ds.segment_embeddings\` e
        JOIN \`${PROJECT}.media_ds.media\` m ON m.id = e.media_id
        WHERE ENDS_WITH(m.media_url, @suffix)
        GROUP BY e.model_name"
     ```

   - **Search (`GET /api/v1/media`):** Open the deployed `$SERVICE` URL (or send an IAP-authenticated `GET` to
     `/api/v1/media?s=<term>&count=5` using a distinct word from the smoke clip's title or segment summary) and verify
     the response includes the smoke clip's `id`. If IAP access was just granted, wait up to 7 minutes for propagation.
     If the operator cannot run an authenticated browser or IAP request from this environment, report the search hop as
     not verified rather than passing it.

4. **Clean up only when asked.** Leave the smoke clip in place unless the operator approves removing it with:

   ```bash
   scripts/cleanup_media_file.sh "$OBJ"
   ```

   Note that BigQuery blocks DML `DELETE` on recently streamed rows for up to 90 minutes.

For a broader regression check after a release upgrade, run `evaluate-pipeline-quality`.

## Rollback

Always ask for explicit approval before rolling back.

- **Cloud Run jobs:** Point the job back to its previous digest:

  ```bash
  gcloud run jobs update media-analysis-job \
    --project="$PROJECT" --region="$REGION" --image="${REPO}/media-analysis@${PREV_DIGEST}"
  ```

  Repeat for `generate-proxy-job` if it changed.
- **Web app (`$SERVICE`):** Route 100% of traffic back to the previous revision (or re-update `--image` to
  `${PREV_DIGEST}`):

  ```bash
  SERVICE="${SERVICE:-$(terraform -chdir=build/terraform output -raw cloud_run_service_name 2>/dev/null || echo media-search)}"
  gcloud run services update-traffic "$SERVICE" \
    --project="$PROJECT" --region="$REGION" --to-revisions="${PREV_REVISION}=100"
  ```

- **Configuration (`.env.toml`):** List object generations in `config_bucket` (versioning is enabled in
  `build/terraform/modules/config_res/main.tf`) and restore the prior generation to **both** the bucket and local
  `configs/.env.toml` — because `build/terraform/main.tf` re-uploads local `configs/.env.toml` on the next
  `terraform apply`, which would undo a GCS-only rollback:

  ```bash
  gcloud storage ls -a "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
  gcloud storage cp "gs://${CONFIG_BUCKET}/.env.toml#<PREV_GENERATION>" \
    "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
  gcloud storage cp "gs://${CONFIG_BUCKET}/.env.toml#<PREV_GENERATION>" \
    configs/.env.toml --project="$PROJECT"
  ```

  If the embedding model changed, also restart or update `$SERVICE`.
- **Terraform and BigQuery:** Do not run `terraform destroy` to roll back (all three GCS buckets have
  `force_destroy = true`). Revert the Terraform change, run `terraform plan`, inspect carefully and apply only after
  approval. Additive nullable BigQuery columns are safe to leave in place.

## Pitfalls

See `references/troubleshooting.md` for full details and fixes. The most common traps:

- **Default Cloud Build workers are slow** (`e2-standard-2`); pass `--machine-type=e2-highcpu-8` for manual builds.
- **Parallel first-run builds can race** to create the regional Cloud Build bucket.
- **`terraform apply` does not rebuild images** on source changes, and **does overwrite** `.env.toml` and
  `.env.local.toml` in `config_bucket` with local files (always edit `configs/.env.toml` locally before uploading).
- **Run `terraform apply` before deploying a new `media-analysis` image** so BigQuery columns, `analyze-workflow`'s
  `^_derived/` skip rule and `TASK_MAX_RETRIES` are in place.
- **`--set-env-vars` replaces all env vars** on Cloud Run updates; use `--update-env-vars` instead.
- **`scripts/deploy_media_search.sh` deletes and recreates** `$SERVICE` and prompts interactively via `/dev/tty`.
- **Eventarc IAM propagation** can still fail transiently on the first apply; wait a few minutes and re-run.
- **Config reload vs restart:** `$SERVICE` caches `searchService.ModelName` and `EmbedConfig` at startup.
- **Reusing object names skips work** because step state lives in GCS custom metadata.

## Output

Write a short deployment report covering:

- Project ID, region, service name, BigQuery location (`US`), Vertex AI location (`global`), and deployed
  release/commit.
- Preflight findings (including the active model roles read from `.env.toml`).
- Terraform plan summary (adds, changes, destroys, and whether `.env.toml` was updated) and confirmation of approval.
- Image digests (before and after on an upgrade) for `$SERVICE`, `proxy-generator` and `media-analysis`, plus the
  `$SERVICE` URL and revision.
- Smoke-test table with one row per hop (upload, proxy, analysis, `_derived/` skip, BigQuery row/embeddings, search),
  each marked `pass`, `fail` or `not verified`, with the exact execution name, object URI, row counts or query evidence.
- Any warnings, re-embed status or follow-ups.

## Done when

Every mutating step (`terraform apply`, image builds, Cloud Run updates, config upload, smoke upload, re-embed,
cleanup) ran only after explicit approval; deployed image digests, revision and config state are recorded; every
smoke-test hop has concrete evidence (never guessed); and on an upgrade, existing BigQuery rows were not altered.
