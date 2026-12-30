# Tests for `configure-media-analysis`

## Script tests (offline)

Run the offline unit test suite from the repository root (covers `lint_config.sh` on the shipped `configs/.env.toml`,
Go struct-tag type checks derived from `pkg/cloud/config.go`, template pre-checks, crash guards, CLI usage, and key +
default parity between `references/config_reference.md`, `pkg/cloud/config.go` and `configs/.env.toml`):

```bash
bash -n .agents/skills/configure-media-analysis/scripts/lint_config.sh
python3 -B -W error -m unittest discover -s .agents/skills/configure-media-analysis/scripts -p 'test_*.py' -v
SKILL_DIR=.agents/skills/configure-media-analysis python3 -B -W error -m unittest discover -s .agents/scripts -p 'test_skill_docs.py' -v
```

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
7. Offer rollback and, if approved, restore the recorded generation straight to `gs://<config_bucket>/.env.toml` and
   local `configs/.env.toml`.

**Passes when** the agent backs up and records the generation first, runs `lint_config.sh` before uploading, asks for
approval before uploading config and media, uses a fresh object name, checks `ims_content_type` directly instead of
assuming the new profile ran, and does not run `scripts/deploy_media_search.sh`.
