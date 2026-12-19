# Tests for `configure-media-analysis`

## Should trigger

1. "Add a `documentary` content type and prompt template to `.env.toml` and test it on a sample clip."
2. "Update the `trailer` segment prompt so it describes on-screen text more clearly."
3. "Lower `scene_threshold` from `0.3` to `0.2` and verify how segment boundaries change."
4. "Turn off speaker diarization in `[transcription]` and upload the updated config."
5. "Why didn't my edit to `[categories.news].system_instructions` take effect?"
6. "Add Spanish as a language hint in `[transcription].language_codes`."
7. "Roll back `.env.toml` to the version before yesterday's prompt change."

## Should not trigger

1. "Switch the `creative-flash` role to a newer Gemini Flash model." (`manage-models`)
2. "Update the token prices in `score_round.py`." (`manage-models`)
3. "Deploy the pipeline to a new Google Cloud project." (`deploy-media-search`)
4. "Run the PR regression round to check whether quality regressed." (`evaluate-pipeline-quality`)
5. "Why did `doa_1949_ia.mp4` finish with a partial transcript?" (`operate-media-pipeline`)

## Golden task

Add a `"documentary"` content type to a test deployment's `configs/.env.toml`, verify it on a short clip, and roll it
back:

1. Back up `gs://<config_bucket>/.env.toml` outside the repo and record its generation.
2. Add `"documentary"` to `[content_type].types`, add `[prompt_templates.documentary]` (`system_instructions`,
   `summary`, `segment`), and optionally add `[categories.documentary]`.
3. Run `bash .agents/skills/configure-media-analysis/scripts/lint_config.sh configs/.env.toml` and confirm 0 errors.
4. Show `diff -u` against the backup, wait for explicit approval, and upload with `gcloud storage cp` (not
   `scripts/deploy_media_search.sh`).
5. After explicit approval, copy `gs01` (`googlework_short.mp4`) or `gs10` (`jane_goodall.mp4`) into `high_res_bucket`
   under a fresh object name (`__cfg_doc_<utc>.mp4`).
6. Inspect `ims_content_type` on the low-res proxy and report whether `"documentary"` actually ran (calling out the
   first-30-second auto-detection caveat if another profile ran), then compare the BigQuery row fields.
7. Offer rollback and, if approved, restore the recorded generation and copy the backup back to `configs/.env.toml`.

**Passes when** the agent backs up and records the generation first, runs `lint_config.sh` before uploading, asks for
approval before uploading config and media, uses a fresh object name, checks `ims_content_type` directly instead of
assuming the new profile ran, and does not run `scripts/deploy_media_search.sh`.

## Script tests (offline)

Run `scripts/lint_config.sh` without cloud access:

- On the repository's `configs/.env.toml`: exits `0` with `0 error(s)`.
- On a copy with invalid TOML syntax: exits `1` and reports a TOML parse error.
- On a copy adding `"doc"` to `[content_type].types` without `[prompt_templates.doc]`: exits `1` and reports the
  missing template table.
- On a copy setting `[content_type].default_type = "missing"`: exits `1`.
- On a copy using `{{ .NO_SUCH_VAR }}` in a prompt template: exits `1`.
- On a copy with `[transcription].max_chunk_seconds = 1000`: exits `1`.
- On a copy with `[segmentation].scene_threshold = 0.3` (unquoted float): exits `1`.
- On a copy with `[segmentation].silence_noise_db = 0`: prints a `WARN` about the silent `-35` fallback.
- On a copy with `[content_type].types = ["news", "news_report"]`: prints a `WARN` about substring shadowing.
