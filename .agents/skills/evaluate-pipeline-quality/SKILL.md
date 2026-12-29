---
name: evaluate-pipeline-quality
description: Runs a regression round of the media-search ingestion pipeline on the open reference corpus (test/corpus) and reports it against a baseline round. Use when a PR, release or configuration change needs validating at scale, or when someone asks whether transcript, segment or search quality regressed. Don't use to debug a single failed file or to deploy or upgrade the pipeline.
---

# Evaluate pipeline quality

Test a change on a fixed reference corpus and report it against a baseline, so every PR and release is judged on the
same files, the same pacing and the same checks.

A **round** copies one corpus set into the deployment's high-res bucket under fresh object names
(`<file stem><suffix>.<extension>`, for example `doa_1949_ia__pr51.mp4`; the copy keeps the source's extension, and the
proxy and every stored result use `<file stem><suffix>.mp4`). The pipeline processes each file as usual. The
scripts then score the round from what the pipeline stored, compare it with a baseline round, and the agent writes the
report.

## Before you start

- **A deployed pipeline** (see the README's deployment guide). The scripts read `project_id`, `high_res_bucket`,
  `low_res_bucket` and `cloud_run_region` from `terraform -chdir=build/terraform output`, or from the `PROJECT`,
  `HIRES`, `LOWRES` and `REGION` environment variables.
- **The corpus in your own bucket.** Fetch it once with `test/corpus/get_open_corpus.sh` into
  `gs://<your-bucket>/open_corpus_v2/`. It downloads every file from its public source and checks its SHA-256, so every
  test bed runs on identical bytes. Nothing is re-hosted.
- **A baseline round** of the same corpus version that has this round's files (the same set, or a `release` round),
  scored with `scripts/score_round.py`. If there is none, this round becomes the baseline; say so in the report.
  Rounds of corpus v1 (`test/corpus/open_corpus_v1.csv`) aren't baselines for v2 rounds; to re-score one, pass the v1
  manifest (`MANIFEST=` for `run_round.sh`, `--manifest` for `score_round.py`).
- **Tools:** `gcloud`, `bq` and `python3`, authenticated to the project.

## Procedure

1. **Plan the round.** Pick the set (`smoke`: 1 file; `pr`: 15 short files, 44 min; `release`: all 30, 11.56 h) and a
   suffix that has never been used, for example `__pr51`. Run:

   ```bash
   SOURCE=gs://<your-bucket>/open_corpus_v2 SET=pr SUFFIX=__pr51 bash scripts/run_round.sh plan
   ```

   It lists the files, the media minutes and an estimated cost and duration.
2. **Ask for approval.** Show the plan and the estimated cost to the person who asked, and wait for an explicit yes.
   A release round costs about USD 21 at list price; never start one unasked.
3. **Check, then copy.** `run_round.sh preflight` checks that the buckets exist, the corpus files are in `SOURCE` with
   the pinned sizes, and no object with the suffix exists yet in either bucket. `run_round.sh copy` then copies the
   files, 45 s apart after files under 20 minutes and 60 s apart after longer ones, and writes `round_<tag>.tsv`
   (where `<tag>` is `<suffix>` without its leading `__`, for example `round_pr51.tsv`).
4. **Watch.** `run_round.sh status` lists the analysis job's newest execution per file for the round (running,
   succeeded, failed, task retries). Check every 10–15 minutes until all files are done. Long films can take over an
   hour; a file still running near the job's task timeout is itself a finding.
5. **Score.** `python3 scripts/score_round.py --suffix __pr51 --since <first copy time>` reads the BigQuery rows, the
   stored transcripts, the low-res object metadata, the job executions, the job logs and the Vertex AI token counts
   (adding a 5-minute trailing buffer `MONITORING_LAG_BUFFER_SECONDS` for Monitoring ingestion lag), and writes
   `results_<tag>.json`. A check that can't be evaluated is reported as `no data`, never as a pass.
6. **Compare.** `python3 scripts/compare_rounds.py results_<baseline>.json results_<tag>.json` lines the two rounds
   up per file and per check on their shared files, and flags regressions.
7. **Report.** Fill in `references/report_template.md`: the at-a-glance table first, then the regressions, per-file
   deltas, issues and cost. Quote numbers from the script output; don't estimate them.

## What gets scored

| Area | Measures | Pass rule |
| --- | --- | --- |
| Transcripts | status and coverage per file, unchecked spans and seconds, words | Every speech file `ok` at coverage 1.0, with no unchecked spans |
| Segment integrity | millisecond times, first start at 0, no gaps or overlaps, last end at the probed duration | No integrity errors |
| Segmentation quality | boundaries inside an utterance (split into `inside_speech_fallback` and `inside_speech_transition`), snap sources, `transition_share` (all visual transitions: `cut`, `soft_cut`, `fade`, `dissolve` and `+gap`/`+speech` variants; `cut_share` kept as information) | Fallback boundaries (`gap`, `silence`, `model`, or missing/unknown) inside speech 10% or less per file, and round-wide share within `+0.02` of baseline (`inside_speech_transition` is informational); `transition_share >= 0.5` on many-shot clips |
| Robustness | files without audio, very short files, unusual frame rates (frame rate stored as probed) | Job succeeds; at least one valid segment |
| Content type | detected category against the manifest's `category` and `configs/.env.toml` `[categories]` | Exact match for categories defined in `.env.toml` (`movie`, `news`, etc.); valid `.env.toml` category for manifest categories not yet in `.env.toml` (`short`, `tv_episode` — needs update in future versions) |
| Reliability | job minutes, task retries, 429s (transcription and model calls), failed re-requests, missing chunks, step errors, exits | No lost files; no file near the timeout |
| Cost | input and output tokens per model from Cloud Monitoring (with a 5-min trailing lag buffer), at list price, and cost per media minute | Within about 20% of the baseline; any unpriced models are flagged in the estimate |

`score_round.py` keeps the combined `inside_own_utterance` list and `cut_share` for backward compatibility. When
comparing against an older `results_*.json` that lacks `inside_speech_fallback`, `compare_rounds.py` aliases the
previous check names (`Boundaries inside speech, 10% or fewer` and `Boundaries snap to cuts (many-shot clips)`), falls
back to `inside_own_utterance` for the regression gate, and still prints `inside_speech_transition` when available.
`soft_cut` boundaries appear when `[segmentation] snap_transitions = true`; `soft_cut_threshold = 0` uses the mode
default (`0.12` on de-duplicated scores, `0.15` on raw). Note that `boundaries.go` uses a 100 ms utterance guard while
`score_round.py` uses a 10 ms margin (`margin_ms = 10`), so a boundary 11–100 ms inside an utterance appears in these
lists without a `+speech` suffix.

Search probes (`test/corpus/search_probes_open_v2.csv`) are scored by hand for now: the search API doesn't return a
distance yet, so thresholds and negative controls can't be checked automatically.

## Pitfalls

- **Reusing object names skips work.** Each pipeline step stores its state on the object, so a re-uploaded name resumes
  from finished steps. Always use a fresh suffix.
- **Load causes 429s.** Copy at the pacing above; more parallel files means more rate limiting in transcription.
  Report 429s and task retries rather than hiding them.
- **Compare like with like.** Only compare rounds of the same corpus version, set and pacing. Mention any change to
  the deployment between the two rounds (image digest, `.env.toml`).
- **Prices change.** The cost script uses the list prices in its `PRICES` table; confirm them against the pricing page
  or billing before quoting a cost. Models absent from `PRICES` are marked `usd: null` and noted in `unpriced_models` /
  `partial_estimate` so partial totals aren't mistaken for complete ones.
- **Categories lag the corpus.** `configs/.env.toml` currently defines `trailer`, `trailer_comp`, `movie`, `news` and
  `sports`, not `short` or `tv_episode`. `score_round.py` reads `[categories]` from `configs/.env.toml` so unconfigured
  manifest categories don't cause guaranteed failures; update `configs/.env.toml` in future versions when `short` and
  `tv_episode` are added (exact matching then enables automatically).
- **Clean up only when asked.** The round's objects and BigQuery rows stay in the deployment. Removing them uses the
  README's cleanup script and needs the person's approval.

## Output

A short report for the PR or release, in the shape of `references/report_template.md`, plus the
`results_<tag>.json` and comparison JSON it was built from.

## Done when

The report's numbers come from the scripts, every check has a status (pass, fail or no data), regressions against the
baseline are listed with the files involved, and the verdict follows from the table.
