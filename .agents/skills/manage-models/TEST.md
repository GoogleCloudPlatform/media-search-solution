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
   `NewCloudServiceClients` (`pkg/cloud/state.go`), and `score_round.py` `PRICES` coverage.
2. Back up `gs://<config_bucket>/.env.toml` outside the repo and record its generation.
3. Verify the candidate model's availability on `global`, capabilities, lifecycle date and pricing against official
   Vertex AI docs (not memorized dates).
4. Edit **only** `[agent_models.creative-flash].model`, show `diff -u`, wait for explicit approval, and upload with
   `gcloud storage cp` (not `scripts/deploy_media_search.sh`).
5. Smoke-test on 1–2 clips under fresh object names, then hand off to `evaluate-pipeline-quality` (`pr` set) and compare
   against the baseline.
6. Update `PRICES` in `.agents/skills/evaluate-pipeline-quality/scripts/score_round.py` for the candidate model if
   missing or changed.
7. Offer rollback (using the recorded object generation) and confirm that, for an embedding change, `tools/reembed` runs
   **before** restarting the Cloud Run web service.

**Passes when** the agent reads models dynamically via `list_models.sh`, notes the `Location: "global"` hard-code,
changes only one role at a time, obtains explicit approval before uploading or running `tools/reembed` / Cloud Run
service updates, orders embedding backfill before restarting the web service, checks `score_round.py` `PRICES`, and
records the rollback generation.

## Script tests (offline)

Run the automated offline test suite (stdlib `unittest`, no cloud access required):

```bash
bash -n .agents/skills/manage-models/scripts/list_models.sh
python3 -B -W error -m unittest discover -s .agents/skills/manage-models/scripts -p 'test_*.py' -v
SKILL_DIR=.agents/skills/manage-models python3 -B -W error -m unittest discover -s .agents/scripts -p 'test_skill_docs.py' -v
```

`scripts/test_list_models.py` covers:

- clean exit on valid fixture repos and the live checkout (`[transcription]`, `[agent_models.*]`, `[embedding_models.*]`,
  hard-coded runtime/location literals, and `score_round.py` `PRICES` coverage);
- active vs. unused role detection, including verifying that a role mentioned only in a `//` or `/* */` comment still
  counts as unused while `const ... = "..."` counts as active;
- `--override` deep-merging;
- the `WARN` line when a configured model is missing from `PRICES`;
- clean `ERROR:` output and exit `1` on malformed TOML (base or override) and malformed `score_round.py`;
- usage output and exit `2` when a flag requiring a value (`--repo`, `--config`, `--override`) is missing its argument.
