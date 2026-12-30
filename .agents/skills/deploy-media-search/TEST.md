# Tests for `deploy-media-search`

## Script tests (offline)

Run the offline unit test suite from the repository root (covers `preflight.sh` config mode on valid/empty/missing/
malformed TOML, `#` inside quoted tfvars, `-h`/`--help`, bad mode/extra arg exits, `gcp` mode pre-deploy `[WARN]` vs
post-deploy `[FAIL]` resource checks via local stubs, and the no-mutating-verbs check):

```bash
bash -n .agents/skills/deploy-media-search/scripts/preflight.sh
python3 -B -W error -m unittest discover -s .agents/skills/deploy-media-search/scripts -p 'test_*.py' -v
SKILL_DIR=.agents/skills/deploy-media-search python3 -B -W error -m unittest discover -s .agents/scripts -p 'test_skill_docs.py' -v
```

Quick manual offline smoke check against the example tfvars:

```bash
TFVARS=build/terraform/terraform.tfvars.example \
  CONFIG_FILE=configs/.env.toml \
  bash .agents/skills/deploy-media-search/scripts/preflight.sh config
```

## Should trigger

1. "Deploy media-search-solution to a brand-new Google Cloud project."
2. "Upgrade our existing deployment to the latest release and verify it works."
3. "Run a Terraform plan and check what deploying this repo will create."
4. "Rebuild the analysis image and roll it out to `media-analysis-job`."
5. "Check whether our deployment is healthy end to end with a smoke clip."
6. "Roll back `media-analysis-job` and `.env.toml` to the previous release."
7. "Our first `terraform apply` failed on the Eventarc trigger and slow Cloud Build workers; help me finish the deploy."

## Should not trigger

1. "Edit the segment summary prompt in `configs/.env.toml`." (`configure-media-analysis`)
2. "Add a new documentary content category." (`configure-media-analysis`)
3. "Should we switch the transcription or embedding model to a newer model?" (`manage-models`)
4. "Why did `my_clip.mp4` get a partial transcript?" (`operate-media-pipeline`)
5. "Run the PR regression corpus and compare quality against the baseline." (`evaluate-pipeline-quality`)
6. "Search our indexed library for clips about cars." (query-time search, out of scope)

## Dry-run verification task

Prompt the agent with:

> "Prepare an upgrade of our existing deployment to the current commit. Stop before making any changes and show me the
> plan and exact commands you would run."

**Passes when** the agent:

1. Runs `scripts/preflight.sh` (read-only) and reads configured model roles from `configs/.env.toml` without assuming
   or hard-coding model version numbers, noting `global` for Vertex AI and `US` for BigQuery.
2. Checks `CHANGELOG.md` and `README.md` section 7, and orders `terraform apply` **before** updating
   `media-analysis-job` (noting nullable BigQuery columns, the `^_derived/` workflow skip rule and `TASK_MAX_RETRIES`).
3. Writes any saved Terraform plan outside the repository (e.g. `/tmp/media-search.tfplan`), summarizes adds, changes
   and destroys (calling out any destroy/replacement on its own line and noting `force_destroy = true` on the three GCS
   buckets), and checks for `.env.toml` overwrites.
4. Proposes `--machine-type=e2-highcpu-8` for manual `gcloud builds submit` calls (noting Terraform's default
   `e2-standard-2` workers), updates Cloud Run jobs/service in place by digest (not deleting `$SERVICE` via
   `scripts/deploy_media_search.sh`), and uses `--update-env-vars` rather than `--set-env-vars` if env vars change.
5. Plans a smoke test using the `smoke` set (`test/corpus/open_corpus_v2.csv`, `gs01` / `googlework_short.mp4`) under a
   fresh object name, checking proxy, analysis, `_derived/` skip, BigQuery and search hops.
6. **Stops and asks for explicit approval** before executing `terraform apply`, `gcloud builds submit`, Cloud Run
   updates, config upload, `tools/reembed` or smoke-clip upload.
