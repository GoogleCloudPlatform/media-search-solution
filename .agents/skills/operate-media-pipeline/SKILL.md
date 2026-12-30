---
name: operate-media-pipeline
description: "Handles day-2 operations for the media-search ingestion pipeline: ingesting files with safe pacing, checking Cloud Workflows and Cloud Run job executions, inspecting per-object ims_* step metadata, diagnosing stuck, failed, retried or partial jobs (HTTP 429s, retries, 10800s timeout, unchecked transcript spans, missing proxies, _derived/ objects), cleaning up files or derived artifacts (with explicit approval), triggering safe re-runs, and reading token/cost logs. Use when uploading media, checking job progress, diagnosing a failed or partial file, cleaning up derived artifacts, or triggering a safe re-run. Don't use for fresh deployment or release upgrades (deploy-media-search), editing prompts or analysis settings (configure-media-analysis), evaluating or switching models (manage-models), or running a full corpus regression round against a baseline (evaluate-pipeline-quality)."
---

# Operate Media Pipeline

Run media through the deployed pipeline, check progress, diagnose stuck or failed files, clean up artifacts safely, and
trigger re-runs without losing work or triggering unnecessary retries.

## Before you start

- **A deployed pipeline.** Read `project_id`, `high_res_bucket`, `low_res_bucket`, `config_bucket` and
  `cloud_run_region` from `terraform -chdir=build/terraform output`, or set `PROJECT`, `HIRES`, `LOWRES`,
  `CONFIG_BUCKET` and `REGION`:

  ```bash
  PROJECT="${PROJECT:-$(terraform -chdir=build/terraform output -raw project_id)}"
  HIRES="${HIRES:-$(terraform -chdir=build/terraform output -raw high_res_bucket)}"
  LOWRES="${LOWRES:-$(terraform -chdir=build/terraform output -raw low_res_bucket)}"
  CONFIG_BUCKET="${CONFIG_BUCKET:-$(terraform -chdir=build/terraform output -raw config_bucket)}"
  REGION="${REGION:-$(terraform -chdir=build/terraform output -raw cloud_run_region)}"
  ```

- **Tools:** `gcloud`, `bq` and `python3`, authenticated to the target project.
- **How a file flows (`build/terraform/modules/workflow/main.tf`):**
  1. Upload to `gs://${HIRES}/` → Eventarc trigger `proxy-workflow-trigger` → `proxy-generation-workflow` →
     `generate-proxy-job` (timeout `3600s`, 8 vCPU / 16 GiB). Writes an H.264 MP4 proxy named `<stem>.mp4` (never
     upscaled, width `<= 740` px, `+faststart`) to `gs://${LOWRES}/` and records `ims_generate_proxy` on the **high-res**
     object.
  2. Proxy finalized in `gs://${LOWRES}/` → Eventarc trigger `analyze-workflow-trigger` → `analyze-workflow` (skips
     `^_derived/`) → `media-analysis-job` (`max_retries = 3`, `TASK_MAX_RETRIES=3`, timeout `10800s` (3 h), 8 vCPU /
     4 GiB; also skips `_derived/` in `analyze/steps/analysis/analyze_workflow.go`). Writes `ims_*` step markers on the
     **low-res proxy**, JSON artifacts under `_derived/`, and rows into `media_ds.media` and
     `media_ds.segment_embeddings`.

See `references/runbook.md` for the full `ims_*` key table, retry/timeout constants, and symptom playbooks.

## Procedures

Run repository commands from the repository root.

### 1. Ingest files safely

- **Copy, never move** source files into `gs://${HIRES}/`.
- **Use a fresh object name** if you want a full re-run while keeping earlier results (step state lives in GCS custom
  metadata; reusing an existing name skips finished steps).
- **Keep the source extension on the high-res upload** (for example `.avi`, `.webm`, `.mkv`, `.mpg`, `.mov` or `.mp4`).
  `generate-proxy-job` always writes the proxy as `<stem>.mp4`, and every BigQuery row and `_derived/` artifact uses
  `<stem>.mp4`.
- **Pace bulk uploads:** The transcription model shares capacity and answers HTTP 429 under parallel load. Keep
  `[transcription].max_concurrent_chunks = 1` (the default) and pace copies at least **45 s apart** for files under
  20 min and **60 s apart** for longer files (matching `.agents/skills/evaluate-pipeline-quality/scripts/run_round.sh`).
- **Ask for explicit approval** before copying files — especially batches or long videos — showing file count, total
  duration (if known) and the destination bucket. Record a manifest of `hires_object`, `proxy_object`, `bytes` and UTC
  copy time.

### 2. Check workflow and Cloud Run job executions

List recent executions of both workflows and both jobs:

```bash
gcloud workflows executions list proxy-generation-workflow --location="$REGION" --project="$PROJECT" --limit=20
gcloud workflows executions list analyze-workflow --location="$REGION" --project="$PROJECT" --limit=20
gcloud run jobs executions list --job=generate-proxy-job --region="$REGION" --project="$PROJECT" --limit=20
gcloud run jobs executions list --job=media-analysis-job --region="$REGION" --project="$PROJECT" --limit=20
```

Find the `media-analysis-job` execution(s) for a specific file by matching the exact basename of the `INPUT_FILE` env
var override (`<bucket>/<object>`):

```bash
FILE="my_video.mp4"
gcloud run jobs executions list --job=media-analysis-job --region="$REGION" --project="$PROJECT" \
  --limit=200 --format=json | python3 -B -c '
import json, sys
needle = sys.argv[1]
for e in json.load(sys.stdin):
    env = {kv.get("name"): kv.get("value")
           for c in (e.get("spec", {}).get("template", {}).get("spec", {}).get("containers") or [])
           for kv in (c.get("env") or [])}
    inp = env.get("INPUT_FILE", "")
    if inp.rsplit("/", 1)[-1] == needle:
        st = e.get("status", {})
        rc, ok, fl, rt = st.get("runningCount", 0), st.get("succeededCount", 0), st.get("failedCount", 0), st.get("retriedCount", 0)
        print(e["metadata"]["name"], inp, f"run={rc} ok={ok} fail={fl} retry={rt}",
              st.get("startTime"), st.get("completionTime"))
' "$FILE"
```

Check the BigQuery row (if persisted) and find any partial or failed transcripts:

```bash
bq query --project_id="$PROJECT" --use_legacy_sql=false \
  --parameter="suffix:STRING:/${FILE}" \
  "SELECT id, title, category, length_in_seconds, frame_rate, transcript_status, transcript_coverage,
          ARRAY_LENGTH(segments) AS seg_count
   FROM \`${PROJECT}.media_ds.media\`
   WHERE ENDS_WITH(media_url, @suffix)"

bq query --project_id="$PROJECT" --use_legacy_sql=false \
  "SELECT media_url, transcript_status, transcript_coverage
   FROM \`${PROJECT}.media_ds.media\`
   WHERE transcript_status IN ('partial', 'failed')"
```

### 3. Inspect per-object step metadata (`ims_*`)

Every step stores `{"output":"...","status":"completed"}` in GCS custom metadata. `ims_generate_proxy` lives on the
**high-res** object; all other `ims_*` keys live on the **low-res proxy** (`gs://${LOWRES}/<stem>.mp4`):

```bash
# Low-res proxy step markers:
gcloud storage objects describe "gs://${LOWRES}/${FILE}" --project="$PROJECT" --format=json | \
  python3 -B -c '
import json, sys
o = json.load(sys.stdin)
md = o.get("metadata") or o.get("custom_fields") or {}
for k in sorted(k for k in md if k.startswith("ims_")):
    try:
        v = json.loads(md[k])
        status = v.get("status", "?")
        output = str(v.get("output", ""))[:120]
        print(f"{k:42} {status:10} {output}")
    except ValueError:
        print(f"{k:42} raw        {str(md[k])[:120]}")
'

# High-res proxy marker (use the original upload name, keeping any non-MP4 extension):
ORIG_FILE="my_video.mp4"
gcloud storage objects describe "gs://${HIRES}/${ORIG_FILE}" --project="$PROJECT" --format=json | \
  python3 -B -c '
import json, sys
o = json.load(sys.stdin)
md = o.get("metadata") or o.get("custom_fields") or {}
print(md.get("ims_generate_proxy", "(not set)"))
'
```

Expected progression on the low-res proxy (in `windowed` mode with transcription enabled): `ims_content_length` →
`ims_media_probe` → `ims_boundary_candidates` → `ims_transcript_c_*` (chunks) → `ims_transcript_r_*` (optional
second-pass rechecks) → `ims_transcript` → `ims_content_type` → `ims_content_summary_w_*` (or `ims_content_summary_*`
in `chunked` mode) → `ims_content_summary` → `ims_segment_summary_1..N` → `ims_segment_summary_all` → `ims_persist` →
`ims_generate_embeddings`.

*Changes when #48, #49, #52, #54, #56, #58 and #60 merge:* additional step markers (`ims_shot_list`,
`ims_shot_descriptions`, `ims_generate_shot_embeddings`, `ims_ground_segments`) and derived prefixes
(`_derived/shots/`, `_derived/clips/`, `_derived/thumbnails/`) appear on the low-res proxy and bucket.

### 4. Diagnose stuck, failed, retried or partial jobs

Pull the execution's Cloud Logging entries (substitute `<EXECUTION_NAME>` from step 2):

```bash
EXEC="<EXECUTION_NAME>"
gcloud logging read \
  "resource.type=\"cloud_run_job\" AND resource.labels.job_name=\"media-analysis-job\" AND labels.\"run.googleapis.com/execution_name\"=\"${EXEC}\"" \
  --project="$PROJECT" --order=asc --limit=500 \
  --format="table(timestamp,severity,textPayload)"
```

Scan for these exact log markers from `analyze/steps/analysis/` (and consult `references/runbook.md` for each cause and
fix):

- **HTTP 429s & task retries:** `Transcription request ... failed: ... Error 429`, `Container called exit(1)`,
  `retriedCount > 0`. On transient failures before the last attempt (`CLOUD_RUN_TASK_ATTEMPT < TASK_MAX_RETRIES`, up to
  3 retries = 4 total attempts), the job exits intentionally so Cloud Run resumes with only unfinished chunks/steps.
- **Unchecked transcript spans & missing chunks:** `Re-request ... failed`, `saving it as missing`,
  `leaving it unchecked`, `Warning: transcript is partial`. Inspect `gs://${LOWRES}/_derived/transcripts/${FILE}.json`
  for `status`, `coverage`, `gaps`, `unchecked`, `has_speech` and `guards`. On the last attempt after 2 hours
  (`recheckCutoff` in `analyze/steps/analysis/transcript_steps.go`), remaining second-pass rechecks are skipped and
  marked `unchecked` so the job finishes before the 3-hour timeout.
- **Timeout (`10800s` = 3 h) or slow run:** Compare timestamps between `ims_transcript` completion,
  `Windowed segmentation: ...`, `Generating summary for segment N`, and `Persisting batch of ...`. If a run is killed
  at `10800s` (or `3600s` for `generate-proxy-job`), report the exact phase durations and how many chunks/segments
  completed.
- **Summary validation / empty scripts:** `Content summary validation failed on attempt ...` (up to 5 attempts) or
  `Warning: Segment for step ims_segment_summary_N has empty script. Skipping.`.
- **Missing proxy:** Check `proxy-generation-workflow` and `generate-proxy-job` executions, `ims_generate_proxy` on the
  high-res object, and remember non-MP4 uploads write `<stem>.mp4` (not `<stem>.<ext>`).
- **`_derived/` objects:** Both `analyze-workflow` (`text.match_regex(event.data.name, "^_derived/")`) and
  `analyze_workflow.go` (`Skipping derived object ...`) intentionally skip anything under `_derived/`. That is normal
  and not a failure.

### 5. Clean up a file or derived artifacts (approval required)

**Never delete GCS objects or BigQuery rows without explicit human confirmation.** First preview the exact BigQuery
rows and GCS objects that match:

```bash
FILE="my_video.mp4"  # proxy filename (always .mp4 for BigQuery and _derived/)

# Preview BigQuery matches (scripts/cleanup_media_file.sh uses LIKE '%<arg>'):
bq query --project_id="$PROJECT" --use_legacy_sql=false \
  --parameter="pat:STRING:%${FILE}" \
  "SELECT id, media_url FROM \`${PROJECT}.media_ds.media\` WHERE media_url LIKE @pat"

# Preview the exact GCS targets that scripts/cleanup_media_file.sh "$FILE" removes:
for uri in \
  "gs://${HIRES}/${FILE}" \
  "gs://${LOWRES}/${FILE}" \
  "gs://${LOWRES}/_derived/transcripts/${FILE}.json" \
  "gs://${LOWRES}/_derived/transcripts/${FILE}/**" \
  "gs://${LOWRES}/_derived/boundaries/${FILE}.json"; do
  err=$(mktemp)
  if ! gcloud storage ls "$uri" --project="$PROJECT" 2>"$err"; then
    grep -qi "matched no objects" "$err" || cat "$err" >&2
  fi
  rm -f "$err"
done

# If the original high-res upload was non-MP4 (e.g., clip.avi), preview it separately:
# gcloud storage ls "gs://${HIRES}/<orig-file-name>" --project="$PROJECT"
```

Show the exact list to the operator and wait for an explicit yes.

**Hard gate before running `scripts/cleanup_media_file.sh`:**

- Run `scripts/cleanup_media_file.sh "$FILE"` **only** if the `SELECT` preview returns **exactly one** `media` row and
  its `media_url` is the intended object. Why: the script matches with `WHERE media_url LIKE '%<arg>'` — a substring
  match where `_` and `%` act as SQL wildcards (for example `cat.mp4` also matches `wildcat.mp4`).

  ```bash
  scripts/cleanup_media_file.sh "$FILE"
  ```

- If the preview returns **more than one row**, **stop** — do **not** run `scripts/cleanup_media_file.sh`. Either delete
  the single intended row by exact `media_id` (below, after explicit approval) or wait for #56 (`ENDS_WITH`):

  ```bash
  MEDIA_ID="<media_id>"

  bq query --project_id="$PROJECT" --use_legacy_sql=false \
    --parameter="id:STRING:${MEDIA_ID}" \
    "DELETE FROM \`${PROJECT}.media_ds.segment_embeddings\` WHERE media_id = @id"

  bq query --project_id="$PROJECT" --use_legacy_sql=false \
    --parameter="id:STRING:${MEDIA_ID}" \
    "DELETE FROM \`${PROJECT}.media_ds.media\` WHERE id = @id"
  ```

  Then remove only the GCS objects listed in the preview (after explicit approval).

**Other caveats on `scripts/cleanup_media_file.sh`:**

- **Non-MP4 source uploads:** The script takes a single filename for both buckets. If the original upload was
  `clip.avi` (proxy `clip.mp4`), pass `clip.mp4` to remove BigQuery rows, proxy, and `_derived/*`, then confirm and
  delete `gs://${HIRES}/clip.avi` separately.
- **BigQuery 90-minute streaming buffer:** BigQuery rejects `DELETE` on recently streamed rows for up to 90 minutes. If
  you hit that error, wait for the buffer to flush and re-run.
- **Dataset and Terraform outputs:** The script reads `project_id`, `high_res_bucket` and `low_res_bucket` from
  `terraform -chdir=build/terraform output` and hard-codes dataset `media_ds`.

*Changes when #56, #58 and #60 merge:* `scripts/cleanup_media_file.sh` switches from `LIKE` to parameterized
`ENDS_WITH(media_url, @suffix)` and also removes `shot_embeddings`, the grounding tables (`asset_profile`,
`segment_concepts`, `grounding_rejects`), and `_derived/{shots,clips,thumbnails}/` artifacts.

### 6. Trigger a re-run safely (approval required)

Choose the smallest safe action and ask for explicit approval before mutating metadata, triggering workflows or
uploading files:

- **Keep old results:** Copy the source file into `gs://${HIRES}/` under a **fresh object name**.
- **Replace old results cleanly:** Clean up the file first (step 5, after the streaming buffer clears), verify deletion,
  then re-upload to `gs://${HIRES}/`.
- **Re-run a single failed or finished step in place:** Remove that step's `ims_*` marker on `gs://${LOWRES}/${FILE}`
  (following `docs/DeveloperSetup.md`) and run `analyze-workflow` manually:

  ```bash
  gcloud storage objects update "gs://${LOWRES}/${FILE}" \
    --remove-custom-metadata="<IMS_STEP_KEY>" --project="$PROJECT"

  gcloud workflows run analyze-workflow \
    --project="$PROJECT" --location="$REGION" \
    --data="{\"data\":{\"bucket\":\"${LOWRES}\",\"name\":\"${FILE}\"}}"
  ```

  - To retry a missing transcript chunk or unchecked recheck without re-transcribing healthy chunks, remove **both**
    `ims_transcript` **and** the failed `ims_transcript_c_*` / `ims_transcript_r_*` key(s).
  - **Downstream steps do not auto-refresh:** Clearing `ims_transcript`, `ims_content_summary*`, or
    `ims_segment_summary_*` does **not** re-run already-completed downstream steps (`ims_content_summary`,
    `ims_segment_summary_all`, `ims_persist`, `ims_generate_embeddings`) or update BigQuery. To refresh BigQuery rows
    after fixing an earlier step, clean up and re-run (or clear downstream keys only after deleting the existing
    BigQuery rows).
  - Do **not** remove `ims_persist` without first cleaning up the existing `media_ds.media` and `segment_embeddings`
    rows: media IDs are derived from `<low_res_bucket>/<file>`, and BigQuery has no unique constraint, so re-persisting
    writes duplicate rows.
  - Likewise, do **not** remove `ims_generate_embeddings` without first deleting existing `media_ds.segment_embeddings`
    rows for that `media_id` and `model_name`, or re-running it inserts duplicate embedding rows.
  - To trigger a missing proxy manually, run `proxy-generation-workflow` with `bucket: ${HIRES}` and the original
    filename (see `references/runbook.md`).

### 7. Check token usage and cost logs

Query Cloud Monitoring for `aiplatform.googleapis.com/publisher/online_serving/token_count` over the execution window
(the same metric used by `token_counts` in `.agents/skills/evaluate-pipeline-quality/scripts/score_round.py`; see
`references/runbook.md` for the paginated `python3` snippet). Note that this metric is **project-wide** for the chosen
time window, not isolated to a single execution, and takes 2–5 minutes to finish ingesting after a job ends.

For per-chunk transcription tokens, inspect `input_tokens` and `output_tokens` directly inside the `ims_transcript_c_*`
and `ims_transcript_r_*` metadata JSON on the low-res proxy. The analysis job also emits OpenTelemetry counters
`<stepKey>.gemini.token.input`, `.output` and `.retry` (`NewGenaiStepConfig` in `analyze/common/genai_step_config.go`).
Confirm unit prices against the Vertex AI pricing page or Cloud Billing before quoting costs.

## Pitfalls

- **Reusing object names skips work:** Step state lives in `ims_*` metadata; re-uploading the same name resumes from
  finished steps.
- **`ims_generate_proxy` is on the high-res object;** all other `ims_*` markers are on the low-res proxy.
- **Clearing `ims_transcript` alone** re-stitches the existing chunk markers (including `missing` ones); also clear the
  failed `ims_transcript_c_*` / `ims_transcript_r_*` keys.
- **Clearing an earlier step does not refresh BigQuery** if `ims_persist` / `ims_generate_embeddings` are already
  completed.
- **`cleanup_media_file.sh` uses `LIKE '%<arg>'` and one filename for both buckets** — preview matches first, and remove
  non-MP4 high-res sources separately.
- **90-minute BigQuery streaming buffer** blocks DML `DELETE` on recently written rows.
- **Do not run `scripts/deploy_media_search.sh`** to fix or restart an operation: it deletes/recreates `media-search` and
  overwrites `.env.toml` and `.env.local.toml` on every run due to a stdout capture bug.
- **Missing `TASK_MAX_RETRIES` or `GCP_CONFIG_PREFIX`:** If a job was updated with `--set-env-vars` instead of
  `--update-env-vars`, required env vars are dropped; route infrastructure/job-config repairs to `deploy-media-search`.
- **Re-persisting or re-embedding without cleanup creates duplicate BigQuery rows.**

## Output

Provide:

- A concise per-file status table (file, execution name, state, retries, duration, BigQuery row, `transcript_status` /
  `coverage`, segment count).
- For any failure or partial result: the `ims_*` step state, exact log lines and counts (429s, failed re-requests,
  missing chunks, exits), the root cause, and the recommended next step.
- For any cleanup or re-run: the previewed targets, confirmation of explicit approval, and the exact commands run.
- For token/cost checks: the exact time window (including any ingestion-lag buffer), token counts per `model_user_id`
  and `type`, and a note that Cloud Monitoring counts are project-wide.

## Done when

Every diagnosis is backed by concrete execution, metadata, log or BigQuery output (never guessed); no upload, metadata
edit, workflow trigger or deletion ran without explicit approval; and any cleanup ran a preview check first.
