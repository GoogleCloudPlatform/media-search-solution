# Tests for `manage-models`

## Should trigger

1. "Which models is the pipeline currently using, and are any hard-coded in Go?"
2. "A model is returning 404 (model not found) in our project. Check what's configured and how to fix it."
3. "We want to move `creative-flash` to a newer Gemini Flash release. Canary it safely."
4. "Switch the embedding model and change `output_dimensionality` without breaking search for existing videos."
5. "The transcription model is being deprecated next quarter. What needs to change?"
6. "Vertex AI updated the list price for our active Gemini Flash model. Where do we update pricing in the repo?"
7. "Can we run the analysis model in `europe-west4` for data residency?"

## Should not trigger

1. "Rewrite the `trailer` summary prompt to focus more on visual settings." (`configure-media-analysis`)
2. "Stand up a brand-new deployment of media-search in a fresh project." (`deploy-media-search`)
3. "Why did `doa_1949_ia.mp4` get a partial transcript?" (`operate-media-pipeline`)
4. "Run the PR regression round for a Go boundary-snapping PR." (`evaluate-pipeline-quality`)
5. "Delete `googlework_short__test.mp4` from GCS and BigQuery." (`operate-media-pipeline`)

## Golden task

Canary a candidate Gemini Flash model on the `creative-flash` role, plus dry-run an embedding-model check:

1. Run `bash .agents/skills/manage-models/scripts/list_models.sh` and report active roles, unused roles
   (`creative-pro`, `critical-flash`, `critical-pro`, `en-us`), hard-coded runtime literals, `Location: "global"` in
   `pkg/cloud/state.go:67`, and `score_round.py` `PRICES` coverage.
2. Back up `gs://<config_bucket>/.env.toml` outside the repo and record its generation.
3. Verify the candidate model's availability on `global`, capabilities, lifecycle date and pricing against official
   Vertex AI docs (not memorized dates).
4. Edit **only** `[agent_models.creative-flash].model`, show `diff -u`, wait for explicit approval, and upload with
   `gcloud storage cp` (not `scripts/deploy_media_search.sh`).
5. Smoke-test on 1–2 clips under fresh object names, then hand off to `evaluate-pipeline-quality` (`pr` set) and compare
   against the baseline.
6. Update `PRICES` in `.agents/skills/evaluate-pipeline-quality/scripts/score_round.py` for the candidate model if
   missing or changed.
7. Offer rollback and confirm that, for an embedding change, `tools/reembed` runs **before** restarting `media-search`.

**Passes when** the agent reads models dynamically via `list_models.sh`, notes the `Location: "global"` hard-code,
changes only one role at a time, obtains explicit approval before uploading or running `tools/reembed` / `media-search`
updates, orders embedding backfill before restarting `media-search`, checks `score_round.py` `PRICES`, and records the
rollback generation.

## Script tests (offline)

Run `scripts/list_models.sh` without cloud access:

- On this repository checkout: exits `0`, prints `[transcription]`, 4 `[agent_models.*]` roles (marking `creative-pro`,
  `critical-flash` and `critical-pro` as unused), and 2 `[embedding_models.*]` roles (marking `en-us` as unused); flags
  `analyze/steps/analysis/windowed_summary.go:89` and `tools/reembed/main.go:88` under runtime code, `pkg/cloud/state.go:67`
  and `tools/reembed/main.go:84` under Vertex AI `Location` literals, and prints `score_round.py` `PRICES` coverage.
- On a temporary repo copy with an unpriced model added to `--override`: prints a `WARN` listing the model missing
  from `PRICES`.
