# Deployment troubleshooting and pitfalls

Known deployment and upgrade pitfalls grounded in `build/terraform/`, `cloudbuild.yaml`, `scripts/` and the Go
services.

## Cloud Build

### Slow builds on the default 2-vCPU worker

All three Dockerfiles (`Dockerfile`, `analyze/steps/proxy/Dockerfile`, `analyze/steps/analysis/Dockerfile`) run
`bazel build ... --config=linux` from scratch inside `golang:1.26-bookworm` without a remote cache, compiling protobuf
and Go dependencies (and the web app frontend for `Dockerfile`).

Neither the build modules (`gcloud_build_app`, `proxy_generator_container` and `media_analysis_container`) in
`build/terraform/main.tf` nor `cloudbuild.yaml` sets a machine type (`options.machineType`), so Terraform runs all three
builds on the default `e2-standard-2` (2 vCPUs). Typical build times:

- `media-analysis`: ~18 min on `e2-standard-2` vs ~8–9 min on `e2-highcpu-8`
- `media-search`: ~31 min on `e2-standard-2` vs ~9 min on `e2-highcpu-8`

Default-pool workers are ephemeral (no idle cost). `e2-highcpu-8` costs roughly the same per build because it finishes
2–3× faster; note that Cloud Build's monthly free-tier build minutes apply only to `e2-standard-2`. Larger workers such
as `e2-highcpu-32` cost more per minute without speeding up base-image pulls or layer pushes. Pass
`--machine-type=e2-highcpu-8` on manual `gcloud builds submit` commands during upgrades.

### Parallel builds racing to create the regional Cloud Build bucket

`gcloud_build_app`, `proxy_generator_container` and `media_analysis_container` in `build/terraform/main.tf` all pass
`--default-buckets-behavior regional-user-owned-bucket` with no `depends_on` between them. On a brand-new project, two
or more builds can race to create the regional build bucket and one may fail with a bucket-already-exists or permission
error.

**Fix:** Re-run `terraform -chdir=build/terraform apply` once the bucket exists (or submit one build first so the
regional bucket is created before the remaining two run).

### `terraform apply` does not rebuild images on source edits

The three image-build modules use `terraform-google-modules/terraform-google-gcloud`, which runs `gcloud builds submit`
only when the Terraform resource is created. Pulling a newer commit and running `terraform apply` updates Terraform
resources (BigQuery, workflows, job spec) without rebuilding the containers.

**Fix:** Rebuild changed images explicitly with `gcloud builds submit` (see the upgrade section of `SKILL.md`), resolve
their `@sha256:...` digests, and update the Cloud Run job or service.

### First-run `cloud-build` service account permissions

`build/terraform/main.tf` creates `cloud-build@<project>.iam.gserviceaccount.com` and grants `roles/logging.logWriter`,
`roles/storage.admin`, `roles/artifactregistry.writer` and `roles/run.developer`. Because the build modules reference
only `.email`, a first-run build can occasionally hit a transient IAM 403 while those bindings propagate. Wait a minute
and re-run `terraform apply`.

## Terraform, IAM and bootstrap

### Eventarc trigger creation fails with a transient permission error

`build/terraform/modules/workflow/main.tf` waits 60 s (`time_sleep.wait_for_iam_propagation`) after granting
`roles/pubsub.publisher` to the Cloud Storage service agent, yet IAM propagation can occasionally take longer.

**Fix:** Wait 2–3 minutes and re-run `terraform -chdir=build/terraform apply`.

### Least-privilege deployer IAM roles and APIs

`README.md` lists `serviceusage.serviceUsageAdmin`, `artifactregistry.admin`, `storage.admin`, `bigquery.admin`,
`iam.serviceAccountAdmin`, `resourcemanager.projectIamAdmin`, `cloudbuild.builds.builder`, `run.admin` and `iap.admin`.
`build/terraform/` also creates Cloud Workflows, Eventarc triggers and Pub/Sub resources, and attaches custom service
accounts to Cloud Build, Cloud Run and Workflows. If you use least-privilege roles instead of `Owner`/`Editor`, also
grant:

- `roles/workflows.admin`
- `roles/eventarc.admin`
- `roles/pubsub.admin`
- `roles/iam.serviceAccountUser`

`scripts/setup_terraform.sh` enables 11 APIs (`aiplatform`, `artifactregistry`, `cloudbuild`, `cloudresourcemanager`,
`eventarc`, `iam`, `iap`, `pubsub`, `run`, `storage`, `workflows`) but does not list `bigquery.googleapis.com` (usually
enabled by default), `logging.googleapis.com`, `monitoring.googleapis.com` or `cloudtrace.googleapis.com`. Check them
with `scripts/preflight.sh` and enable any that are missing.

### `scripts/setup_terraform.sh` must run from the repository root

`scripts/setup_terraform.sh` calls `scripts/gcloud_login.sh` via a relative path and prompts interactively for the
project ID (`read -p`). Always invoke it from the repository root.

### Cloud Shell disk space during `terraform init`

In Cloud Shell, `terraform init` (or fetching corpus files) can fail if home-directory space is low. Clear unused files
before retrying (see `README.md`).

### Destructive flags and `force_destroy`

- All three GCS buckets (`high_res`, `low_res`, `config_res`) set `force_destroy = true`.
- Both BigQuery tables (`media_ds.media`, `media_ds.segment_embeddings`) set `deletion_protection = true`, and
  `media_ds` sets `delete_contents_on_destroy = false`.
- `build/terraform/modules/pipeline/` exists in the repository (an older Compute Engine MIG definition) and is **not**
  referenced by `build/terraform/main.tf`.

### Plan files are not gitignored

`.gitignore` ignores `**/terraform.tfvars`, `**/terraform.tfstate*` and `**/.terraform/**`, but not `*.tfplan`. Write
saved plans outside the repository (for example `/tmp/media-search.tfplan`) and delete them after applying.

## Configuration and bucket behavior

### `config_bucket` overwrites and versioning

Both `terraform apply` (via `google_storage_bucket_object.configuration_env_file` and `configuration_env_local_file` in
`build/terraform/main.tf`) and `scripts/deploy_media_search.sh` upload the local `configs/.env.toml` and
`configs/.env.local.toml` into `gs://<config_bucket>/`. (In `scripts/deploy_media_search.sh`, the existence check
captures both `gcloud storage objects list --stat` output and `echo $?` and compares the combined string to `0`, so it
takes the upload branch even when the object already exists.)

Always edit `configs/.env.toml` locally before uploading — never edit only in `config_bucket`, because the next
`terraform apply` overwrites the bucket from the local file. `build/terraform/modules/config_res/main.tf` enables object
versioning on `config_bucket`. To inspect or recover an earlier version (to both GCS and local `configs/.env.toml`):

```bash
gcloud storage ls -a "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
gcloud storage cp "gs://${CONFIG_BUCKET}/.env.toml#<GENERATION>" \
  "gs://${CONFIG_BUCKET}/.env.toml" --project="$PROJECT"
gcloud storage cp "gs://${CONFIG_BUCKET}/.env.toml#<GENERATION>" \
  configs/.env.toml --project="$PROJECT"
```

### Hot reload vs restart

- `media-analysis-job` (`NewGenaiRunConfig` in `analyze/common/genai_run_config.go`) sets `GCP_RUNTIME=local` when unset
  and loads `.env.toml` plus `.env.local.toml` once at startup. Every new job execution reads the latest file from the
  mounted config bucket; running executions keep their starting config.
- `media-search` (`InitState` in `web/apps/api_server/setup.go` and `SetupListeners` in `listeners.go`) subscribes to
  `media_config_update_events_subscription` (`ConfigTopic`) and reloads config and templates via
  `MediaConfigUpdateCommand` (`pkg/commands/media_config_update.go`). However, it copies `searchService.ModelName` and
  `EmbedConfig` once at startup, so changing `[embedding_models.multi-lingual]` requires updating or restarting the
  Cloud Run service.

### Key name in `configs/example_.env.local.toml` vs `configs/.env.toml`

`Storage` in `pkg/cloud/config.go` reads `[storage].high_res_input_bucket` (matching the template
`configs/example_.env.local.toml`). The base `configs/.env.toml` still contains a blank `hires_input_bucket` key that is
ignored; rely on the Terraform-generated `.env.local.toml` (or set `high_res_input_bucket` explicitly).

## Cloud Run, IAP and upgrades

### `--set-env-vars` drops existing environment variables

When updating a Cloud Run job or service with `gcloud run jobs update` or `gcloud run services update`, passing
`--set-env-vars` replaces the entire env-var map:

- `media-analysis-job` requires `GCP_CONFIG_PREFIX=/mnt/<config_bucket>` and `TASK_MAX_RETRIES=3`.
- `generate-proxy-job` requires `OUTPUT_FOLDER=<low_res_bucket>`.
- `media-search` (`cloud_run_service_name`) requires `GCP_CONFIG_PREFIX=/mnt/<config_bucket>`.

Updating only `--image` preserves existing env vars. When adding or changing an env var, use `--update-env-vars`.

### `scripts/deploy_media_search.sh` on an existing deployment

On re-run, `scripts/deploy_media_search.sh` calls `gcloud run services delete "$CLOUD_RUN_SERVICE_NAME" --quiet` before
deploying (causing downtime), re-uploads local `.env.toml` and `.env.local.toml`, and reads IAP and Storage IAM bindings
interactively from `/dev/tty`. Each `while true` loop breaks after adding a **single** `user` or `domain` (enter `quit`
to skip). For routine upgrades, use `gcloud run services update "$SERVICE" --image=...` in place instead, and grant
extra IAP or bucket members directly with `gcloud beta iap web add-iam-policy-binding` or
`gcloud storage buckets add-iam-policy-binding`.

### IAP propagation and Preview status

- `roles/iap.httpsResourceAccessor` changes can take up to 7 minutes to propagate (`You don't have access` until then).
- Direct IAP on Cloud Run (`gcloud beta run services update --iap`) is Preview; for GA IAP setup, place the service
  behind an external or internal load balancer as linked from `README.md`.

### BigQuery schema and `_derived/` skip order on upgrades

- If a new `media-analysis` image writes new columns (for example `frame_rate`, `transcript_uri`, `transcript_status`,
  `transcript_coverage`, and `start_ms`, `end_ms`, `boundary_source`, `transcript` on `segments`), inserts fail until
  `terraform apply` adds those columns. Always apply Terraform first.
- `analyze-workflow` (`build/terraform/modules/workflow/main.tf`) skips objects matching `^_derived/` so transcripts and
  boundary-candidate JSON files written by `media-analysis-job` do not trigger recursive runs. `analyze_workflow.go`
  also checks the same `_derived/` prefix as a second guard.

### Hard-coded locations (`US` and `global`)

- `build/terraform/modules/bigquery/main.tf` hard-codes `location = "US"` on `media_ds` even though `var.region` is
  passed to the module.
- `NewCloudServiceClients` in `pkg/cloud/state.go` hard-codes `Location: "global"` for the Vertex AI client (not
  `var.region` or `[application].location`). Confirm every model configured in `configs/.env.toml` is served on `global`
  (in particular, the transcription model is served on `global`, `us` and `eu`, not `us-central1`). If a project returns
  HTTP 404 for a model, verify availability in `global` before re-deploying.

### Embedding-model changes hide older media

`QrySequenceKnn` (`pkg/services/queries.go`) and `FindSegments` (`pkg/services/search.go`) restrict `VECTOR_SEARCH` to
rows matching both the configured `model_name` and `dims`. After an upgrade that changes
`[embedding_models.multi-lingual]`, search returns no results for previously processed media until you run
`tools/reembed` (idempotent; leaves existing rows intact). Pass `-model` and `-output-dimensionality` matching
`configs/.env.toml`.

## Smoke test and cleanup

### Checking proxy width and faststart (`moov` before `mdat`)

`DefaultArgsStringTemplate` in `analyze/steps/proxy/generate_proxy.go` scales with
`scale=w=trunc(min(iw\,740)/2)*2:h=-2` (never upscaling narrower sources) and writes `-movflags +faststart` so the MP4
index (`moov`) sits at the start of the file. After downloading the smoke proxy to `/tmp/smoke_proxy.mp4`, you can
verify both:

```bash
ffprobe -v error -select_streams v:0 -show_entries stream=width,height -of csv=p=0 /tmp/smoke_proxy.mp4
python3 -B - <<'EOF'
import struct, sys
with open('/tmp/smoke_proxy.mp4', 'rb') as f:
    pos = {}
    while len(pos) < 2:
        hdr = f.read(8)
        if len(hdr) < 8:
            break
        size, kind = struct.unpack('>I4s', hdr)
        name = kind.decode('latin1')
        if name in ('moov', 'mdat'):
            pos[name] = f.tell() - 8
        if size == 1:
            ext = f.read(8)
            if len(ext) < 8:
                sys.exit(f'ERROR: truncated extended MP4 box header for {name!r}')
            ext_size = struct.unpack('>Q', ext)[0]
            if ext_size < 16:
                sys.exit(f'ERROR: invalid extended MP4 box size {ext_size} for {name!r}')
            payload = ext_size - 16
        elif size == 0:
            break
        elif size < 8:
            sys.exit(f'ERROR: invalid MP4 box size {size} for {name!r}')
        else:
            payload = size - 8
        f.seek(payload, 1)
print(pos, 'faststart ok' if pos.get('moov', 1 << 60) < pos.get('mdat', -1) else 'moov NOT before mdat')
EOF
```

### BigQuery streaming buffer during cleanup

`scripts/cleanup_media_file.sh` runs DML `DELETE` on `media_ds.segment_embeddings` and `media_ds.media`. BigQuery
rejects DML on rows still in the streaming buffer (for up to 90 minutes). Wait and re-run the script, or leave the smoke
clip and pick a new suffix next time.
