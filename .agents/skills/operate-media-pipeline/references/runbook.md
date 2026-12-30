# Media Pipeline Operations Runbook

Verified against `v1.2.0` (`92a8cdd`). Use alongside `README.md` (sections 2.3, 2.4, 5, 6) and `docs/DeveloperSetup.md`.

## 1. Per-object `ims_*` metadata keys

Each step writes `{"output":"...","status":"completed"}` (`BasicStepConfig.RunStep` in
`analyze/common/basic_step_config.go`, step key constants in `analyze/common/common.go`).

| Metadata key pattern | Object where stored | Written by (`symbol` in `path`) | Meaning | Notes on clearing |
| --- | --- | --- | --- | --- |
| `ims_generate_proxy` | `gs://${HIRES}/<orig>` | `main` / `NewProxyCommandConfig` (`analyze/steps/proxy/generate_proxy.go`) | Output proxy path `<low_res>/<stem>.mp4` | Clear before re-running `proxy-generation-workflow` for the same high-res object. |
| `ims_content_length` | `gs://${LOWRES}/<stem>.mp4` | `get_content_length` (`analyze/steps/analysis/get_content_length.go`) | Duration in whole seconds | Safe to leave unless proxy changed. |
| `ims_media_probe` | `gs://${LOWRES}/<stem>.mp4` | `get_media_probe` (`analyze/steps/analysis/transcript_steps.go`) | JSON `{duration_ms, frame_rate, has_audio}` | Written when `mode == "windowed"` or `transcription.enabled`. |
| `ims_boundary_candidates` | `gs://${LOWRES}/<stem>.mp4` | `get_boundary_candidates` (`analyze/steps/analysis/transcript_steps.go`) | JSON `{uri, cuts, silences}`; writes `_derived/boundaries/<file>.json` | Clear if re-running after changing `scene_threshold`, `silence_noise_db` or `silence_min_ms`. |
| `ims_transcript_c_<startMs>_<endMs>` | `gs://${LOWRES}/<stem>.mp4` | `chunkStepKey` / `get_transcript` (`analyze/steps/analysis/transcript_steps.go`) | Per-chunk JSON (`status`: `ok` or `missing`, `uri`, `words`, `finish_reason`, `rerequests`, `input_tokens`, `output_tokens`, `unchecked`, `error`); writes `_derived/transcripts/<file>/chunk_<sMs>_<eMs>.json` | Clear failed (`missing`) chunk keys together with `ims_transcript` to retry only those chunks. |
| `ims_transcript_r_<startMs>_<endMs>` | `gs://${LOWRES}/<stem>.mp4` | `recheckStepKey` / `get_transcript` (`analyze/steps/analysis/transcript_steps.go`) | Second-pass recheck JSON (`status`: `ok`, `non_speech` or `unchecked`, `words`, tokens, `error`); writes `_derived/transcripts/<file>/recheck_<sMs>_<eMs>.json` | Clear failed (`unchecked`) recheck keys together with `ims_transcript` to retry. |
| `ims_transcript` | `gs://${LOWRES}/<stem>.mp4` | `get_transcript` / `assembleAndSave` (`analyze/steps/analysis/transcript_steps.go`) | Summary JSON (`status`: `ok`/`partial`/`failed`/`no_audio`, `coverage`, `gaps`, `unchecked`, `uri`, `words`, `utterances`, `has_speech`, `guards`); writes `_derived/transcripts/<file>.json` (unless `failed`) | Clearing alone only re-stitches existing chunk markers, and does not refresh already-completed downstream summary or BigQuery steps. |
| `ims_content_type` | `gs://${LOWRES}/<stem>.mp4` | `get_content_type` (`analyze/steps/analysis/content_type_step.go`) | Selected `[content_type].types` entry (first 30 s only) | Clear with downstream summary/segment keys if re-classifying. |
| `ims_content_summary_w_<start>_<end>` | `gs://${LOWRES}/<stem>.mp4` | `WindowConfig.getStepKey` (`analyze/steps/analysis/windowed_summary.go`) | Per-window summary in `windowed` mode (seconds) | Clear together with `ims_content_summary` (downstream steps will not re-run unless cleared after BigQuery cleanup). |
| `ims_content_summary_<start>_<end>` | `gs://${LOWRES}/<stem>.mp4` | `ChunkConfig.getStepKey` (`analyze/steps/analysis/get_content_summary.go`) | Per-chunk summary in legacy `chunked` mode (seconds) | Clear together with `ims_content_summary` (downstream steps will not re-run unless cleared after BigQuery cleanup). |
| `ims_content_summary` | `gs://${LOWRES}/<stem>.mp4` | `get_content_summary` / `get_content_summary_windowed` (`analyze/steps/analysis/get_content_summary.go`, `windowed_summary.go`) | Consolidated `MediaSummary` JSON with `segment_time_stamps` | Downstream segments read from this key; clearing does not refresh already-completed `ims_segment_summary_*` or `ims_persist`. |
| `ims_segment_summary_<1..N>` | `gs://${LOWRES}/<stem>.mp4` | `getSegmentSummaryStepKey` / `get_segment_summaries` (`analyze/steps/analysis/get_segment_summary.go`, `get_segment_summaries.go`) | 1-based per-segment JSON (`sequence`, `start`, `end`, `script`) | Flushed in batches of 5 or every 30 s. Clear with `ims_segment_summary_all` to regenerate a segment; BigQuery will not update while `ims_persist` is completed. |
| `ims_segment_summary_all` | `gs://${LOWRES}/<stem>.mp4` | `get_segment_summaries` (`analyze/steps/analysis/get_segment_summaries.go`) | Marker that all `1..N` segment summaries completed | Required before `ims_persist` runs. |
| `ims_persist` | `gs://${LOWRES}/<stem>.mp4` | `persist_analysis_result` (`analyze/steps/analysis/persist.go`) | Generated BigQuery `media.id` (derived from `<bucket>/<file>`) | **Do not clear without deleting existing BigQuery rows first** (avoids duplicates). |
| `ims_generate_embeddings` | `gs://${LOWRES}/<stem>.mp4` | `generate_embeddings` (`analyze/steps/analysis/generate_embeddings.go`) | Count of embedded segments persisted to `segment_embeddings` | **Do not clear without deleting existing `segment_embeddings` rows** for that `media_id` and `model_name` (avoids duplicates). |
| `ims_genai_cache_*` | `gs://${LOWRES}/<stem>.mp4` | `getContentCacheMetaDataKey` / `getContentCacheMetaDataKeyWithChunk` (`analyze/common/genai_step_config.go`) | Vertex AI cached-content handle (when used) | Safe to clear if cache expired. |

Note: GCS enforces a metadata update rate limit per object; `BasicStepConfig.UpdateGCSObjectMetadata`
(`analyze/common/basic_step_config.go`) retries up to 5 times with exponential backoff (1 s, 2 s, 4 s, 8 s).

## 2. Timeouts, retries and concurrency (`v1.2.0`)

| Setting | Value | Source |
| --- | --- | --- |
| `generate-proxy-job` timeout / resources | `3600s` (1 h), 8 vCPU, 16 GiB | `google_cloud_run_v2_job.generate_proxy_job` (`build/terraform/modules/workflow/main.tf`) |
| `media-analysis-job` timeout / resources | `10800s` (3 h), 8 vCPU, 4 GiB | `google_cloud_run_v2_job.media_analysis_job` (`build/terraform/modules/workflow/main.tf`) |
| `media-analysis-job` `max_retries` / `TASK_MAX_RETRIES` | `3` (4 total attempts: `CLOUD_RUN_TASK_ATTEMPT` 0–3) | `local.analysis_job_max_retries` (`build/terraform/modules/workflow/main.tf`), `lastTaskAttempt` (`analyze/steps/analysis/transcript_steps.go`) |
| Single transcription call timeout (`transcribeCallTimeout`) | `5m` | `transcribeCallTimeout` (`analyze/steps/analysis/transcript_steps.go`) |
| Main transcription retry policy (`transcribeRetryPolicy`) | Initial `30s`, max wait `2m`, budget `10m`, max `10` attempts (jittered) | `transcribeRetryPolicy` (`analyze/steps/analysis/transcript_steps.go`), `RetryPolicy` (`pkg/cloud/retry.go`) |
| Inline re-request retry policy (`quickRetryPolicy`) | Initial `5s`, max `3` attempts | `quickRetryPolicy` (`analyze/steps/analysis/transcript_steps.go`), `RetryPolicy` (`pkg/cloud/retry.go`) |
| Second-pass recheck cutoff (`recheckCutoff`) | `2h` since task start (applies on last attempt only) | `recheckCutoff` (`analyze/steps/analysis/transcript_steps.go`) |
| Unexplained silence gap threshold (`completenessGapMs`) | `60000 ms` (60 s; re-requested if silences cover `< 50%`) | `completenessGapMs` / `explainedBySilence` (`analyze/steps/analysis/transcript.go`) |
| Minimum re-request span (`minRerequestMs`) | `2000 ms` (2 s) | `minRerequestMs` (`analyze/steps/analysis/transcript.go`) |
| Default `RetryPolicy` (`GenerateMultiModalResponse`) | Initial `5s`, max `2m`, budget `5m`, max `10` attempts; retries HTTP 408, 429, 5xx, timeouts, network errors, `ErrEmptyResponse` | `RetryPolicy` / `Retryable` (`pkg/cloud/retry.go`) |
| Windowed summary concurrency | `4` goroutines | `get_content_summary_windowed` (`analyze/steps/analysis/windowed_summary.go`) |
| Content summary validation retries (`maxRetries`) | `5` | `maxRetries` (`analyze/steps/analysis/get_content_summary.go`) |
| Segment summary concurrency / metadata flush | `10` goroutines; flush every `5` segments or `30s` | `getSegmentSummariesLogicFunc` (`analyze/steps/analysis/get_segment_summaries.go`) |
| BigQuery embedding insert batch size (`insertBatchSize`) | `100` rows (streaming insert) | `insertBatchSize` (`analyze/steps/analysis/generate_embeddings.go`) |

## 3. Symptom playbooks

### Missing proxy in `low_res_bucket`

1. Check the exact upload filename and extension in `gs://${HIRES}/`. Remember non-MP4 files produce `<stem>.mp4`.
2. Inspect `proxy-generation-workflow` executions and describe the latest execution to see `argument` (`event.data.name`)
   and any `error`. If no workflow fired, check Eventarc trigger `proxy-workflow-trigger` (route IAM/trigger fixes to
   `deploy-media-search`).
3. Check `generate-proxy-job` execution logs (`ffprobe`/`ffmpeg` errors or `3600s` timeout) and check
   `ims_generate_proxy` on the high-res object. If `ims_generate_proxy` is set (`completed`) but the proxy is missing
   (for example deleted manually), clear `ims_generate_proxy` on the high-res object and trigger
   `proxy-generation-workflow` (after approval).

### Workflow ran, but no `media-analysis-job` launched (`_derived/`)

Describe the `analyze-workflow` execution:

```bash
gcloud workflows executions describe "<WORKFLOW_EXEC_ID>" \
  --workflow=analyze-workflow --location="$REGION" --project="$PROJECT"
```

If `result` is `"skipped derived object"`, the trigger fired on a file under `_derived/` (transcripts or boundary
candidates written by the analysis job itself) and skipped it intentionally. Do not manually invoke analysis on
`_derived/` objects.

### HTTP 429s and task retries

- `media-analysis-job` runs up to 4 attempts (`max_retries = 3`). Each attempt waits up to 10 min per transcription
  chunk, so 4 attempts absorb roughly 40 min of shared-capacity 429s.
- Before the last attempt, a rate-limited chunk returns an error and the task exits (`Container called exit(1)`); Cloud
  Run retries and resumes from already-completed `ims_transcript_c_*` keys.
- If 429s happen frequently: verify `[transcription].max_concurrent_chunks = 1` and space out uploads (45 s short / 60 s
  long).

### Partial transcript (`gaps` vs. `unchecked`)

Download and inspect `gs://${LOWRES}/_derived/transcripts/${FILE}.json`:

```bash
gcloud storage cp "gs://${LOWRES}/_derived/transcripts/${FILE}.json" "/tmp/${FILE}.transcript.json" --project="$PROJECT"
python3 -B -c '
import json, sys
t = json.load(open(sys.argv[1]))
print({k: t.get(k) for k in ("model","status","coverage","has_speech","gaps","unchecked","guards")})
print("words:", len(t.get("words") or []), "utterances:", len(t.get("utterances") or []))
' "/tmp/${FILE}.transcript.json"
```

- **`gaps`:** One or more chunks were saved as `missing` (either permanent API error such as HTTP 400, or transient error
  exhausting all attempts including the last one). Check `ims_transcript_c_*` for `"status":"missing"` and its `error`.
- **`unchecked`:** A chunk completed, had a `> 60 s` unexplained gap or non-`STOP` finish reason, failed its inline
  re-request, and then either failed its second-pass recheck on the last attempt (or permanent error) or was skipped
  because the task passed `recheckCutoff` (2 h). Check `ims_transcript_r_*` for `"status":"unchecked"` and `error`.
- **Fix:** Wait until 429 pressure subsides, then either clean up and re-upload (or copy under a fresh name), or clear
  `ims_transcript` plus only the failed `ims_transcript_c_*` / `ims_transcript_r_*` keys and trigger `analyze-workflow`
  (note: if downstream `ims_content_summary` / `ims_segment_summary_*` / `ims_persist` already ran without that text,
  you must also clean up and re-run to refresh summaries and BigQuery rows).

### `no_audio` vs. `has_speech: false` vs. `failed`

- **`no_audio`:** `ffprobe` reported no audio stream (`ims_media_probe.has_audio == false`). Expected for silent video;
  transcription is skipped cleanly.
- **`has_speech: false`:** Audio stream exists, but the model returned no words (music/ambience) or the transcript guard
  flagged too little text. Not an error.
- **`failed`:** Every chunk failed (`assembleAndSave` in `analyze/steps/analysis/transcript_steps.go`); no
  `_derived/transcripts/<file>.json` file is written.

### Slow run or `10800s` timeout

Inspect phase timestamps in Cloud Logging for the execution to separate transcription wait time from window summaries
and segment summaries:

```bash
gcloud logging read \
  "resource.type=\"cloud_run_job\" AND resource.labels.job_name=\"media-analysis-job\" AND labels.\"run.googleapis.com/execution_name\"=\"${EXEC}\" AND (textPayload:\"Transcription request\" OR textPayload:\"Windowed segmentation:\" OR textPayload:\"Generating summary for segment\" OR textPayload:\"Persisting batch of\" OR textPayload:\"Skipping\" OR textPayload:\"exit(1)\")" \
  --project="$PROJECT" --order=asc --limit=500 --format="table(timestamp,textPayload)"
```

Because `generate-proxy-job` outputs an MP4 at most 740 px wide with `+faststart`, verify oversized or legacy proxies
weren't uploaded directly (Gemini call latency scales with proxy bytes). For very long films (> 90 min), also check
`README.md` section 2.3 (recommends 45–60 min where possible) and check `retriedCount`.

### Content summary validation failure or empty segment scripts

- `Content summary validation failed on attempt N` (`doSummaryGeneration` / `validateContentSummary` in
  `analyze/steps/analysis/get_content_summary.go`): model returned empty `segment_time_stamps`, start `> 1 s`, end more
  than `1 s` off the window/video duration, `start >= end`, or a gap `> 1 s` between consecutive segments. After 5
  attempts the step fails. If it repeats across files after a prompt or model edit, route to `configure-media-analysis`
  or `manage-models`.
- `Warning: Segment for step ims_segment_summary_N has empty script. Skipping.` (`getInputObjects` in
  `analyze/steps/analysis/persist.go`): that segment was dropped before writing BigQuery. Check the
  `ims_segment_summary_N` metadata output.

### Finished file does not appear in search

1. Confirm `media_ds.media` has a row and `media_ds.segment_embeddings` has rows for that `media_id`.
2. Compare `model_name` and `ARRAY_LENGTH(embeddings)` on those rows against `[embedding_models.multi-lingual]` in
   `gs://${CONFIG_BUCKET}/.env.toml`. `QrySequenceKnn` (`pkg/services/queries.go`) filters on both `model_name` and
   `dims`, and `media-search` caches them at startup (`InitState` in `web/apps/api_server/setup.go`). If they mismatch,
   route to `manage-models`.
3. If `media-search` returns access denied, remember IAP permission changes can take up to 7 minutes to propagate.

## 4. Manual workflow triggers (approval required)

From `docs/DeveloperSetup.md`:

```bash
# Proxy generation (pass original filename in high_res_bucket):
gcloud workflows run proxy-generation-workflow \
  --project="$PROJECT" --location="$REGION" \
  --data="{\"data\":{\"bucket\":\"${HIRES}\",\"name\":\"<orig-file-name>\"}}"

# Analysis (pass proxy .mp4 filename in low_res_bucket):
gcloud workflows run analyze-workflow \
  --project="$PROJECT" --location="$REGION" \
  --data="{\"data\":{\"bucket\":\"${LOWRES}\",\"name\":\"<proxy-file-name>.mp4\"}}"
```

## 5. Project-wide token counts (Cloud Monitoring)

Same metric, pagination and grouping as `token_counts` and `parse_token_pages` in
`.agents/skills/evaluate-pipeline-quality/scripts/score_round.py` (counts cover **all** Vertex AI online-serving traffic
in `PROJECT` between `START` and `END`, RFC 3339 UTC). Cloud Monitoring metrics typically lag by 2–5 minutes after a job
completes, so extend `END` by at least 5 minutes past completion (matching `MONITORING_LAG_BUFFER_SECONDS` in
`score_round.py`) before trusting totals:

```bash
START="2026-12-18T00:00:00Z"
END="2026-12-18T01:05:00Z"
python3 -B - "$PROJECT" "$START" "$END" <<'EOF'
import collections, json, subprocess, sys, urllib.parse, urllib.request
from datetime import datetime

project, start, end = sys.argv[1:4]
token = subprocess.check_output(["gcloud", "auth", "print-access-token"], text=True).strip()
secs = max(60, int((datetime.fromisoformat(end.replace("Z", "+00:00")) -
                    datetime.fromisoformat(start.replace("Z", "+00:00"))).total_seconds()))
base_params = [
    ("filter", 'metric.type="aiplatform.googleapis.com/publisher/online_serving/token_count"'),
    ("interval.startTime", start),
    ("interval.endTime", end),
    ("aggregation.alignmentPeriod", f"{secs}s"),
    ("aggregation.perSeriesAligner", "ALIGN_SUM"),
    ("aggregation.crossSeriesReducer", "REDUCE_SUM"),
    ("aggregation.groupByFields", "resource.labels.model_user_id"),
    ("aggregation.groupByFields", "metric.labels.type"),
]
tok = collections.defaultdict(lambda: collections.defaultdict(float))
page_token = None
while True:
    params = base_params + ([("pageToken", page_token)] if page_token else [])
    url = f"https://monitoring.googleapis.com/v3/projects/{project}/timeSeries?" + urllib.parse.urlencode(params)
    req = urllib.request.Request(url, headers={"Authorization": f"Bearer {token}", "x-goog-user-project": project})
    with urllib.request.urlopen(req, timeout=60) as resp:
        data = json.load(resp)
    for s in data.get("timeSeries", []):
        lab = {**s.get("resource", {}).get("labels", {}), **s.get("metric", {}).get("labels", {})}
        tot = sum(int(p["value"].get("int64Value", 0)) or float(p["value"].get("doubleValue", 0)) for p in s.get("points", []))
        tok[lab.get("model_user_id")][lab.get("type")] += tot
    page_token = data.get("nextPageToken")
    if not page_token:
        break
out = {m: {t: int(v) for t, v in sorted(types.items())} for m, types in sorted(tok.items())}
print(json.dumps(out, indent=2, sort_keys=True))
EOF
```
