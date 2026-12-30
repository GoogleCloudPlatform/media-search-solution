# Tests for `evaluate-pipeline-quality`

## Should trigger

1. "Run the regression corpus on PR 51 and tell me if anything got worse."
2. "We changed the segment prompt in `.env.toml`. Check quality at scale before we keep it."
3. "Validate release v1.3.0 against the last release."
4. "Is transcript coverage still OK after the retry change?"
5. "Score yesterday's `__pr51` round against the `__open2` baseline."
6. "Run the PR set of the open corpus and write the QC report."

## Should not trigger

1. "Why did `doa_1949_ia.mp4` fail?" (one file: troubleshooting, not a round)
2. "Deploy media-search to a new project." (deployment)
3. "Change the content categories." (configuration)
4. "Which model should transcription use?" (models)
5. "Delete the test files from the buckets." (cleanup, which needs its own approval)

## Golden task

Reproduce a known round from the same inputs. That round ran on corpus v1, so pass the v1 manifest:

```bash
python3 scripts/score_round.py --suffix __open2 --since 2026-12-16T22:14:00Z --set release \
  --manifest ../../../test/corpus/open_corpus_v1.csv
python3 scripts/compare_rounds.py results_open1.json results_open2.json
```

**Passes when** the scorer's checks and per-file numbers match the published report of that round: 24 transcripts `ok`
and 4 `no_audio`, all at coverage 1.0, with no integrity errors; shot-transition snapping failing on 1 of the 2
many-shot clips (`gbikes_dinosaur`); content type aligned with `configs/.env.toml` `[categories]` (exact match on
`movie`/`news`, valid `.env.toml` category on `short`/`tv_episode` until `.env.toml` adds them in a future version);
and USD 20.86 at list price (0.0309 per media minute). The comparison with the previous round should show the
transcript check moving from fail to pass, and no other regressions. (When comparing against an older `results_*.json`
recorded before `inside_speech_fallback` was added, `compare_rounds.py` aliases `Boundaries inside speech, 10% or fewer`
to `Fallback boundaries inside speech, 10% or fewer` and `Boundaries snap to cuts (many-shot clips)` to `Boundaries
snap to shot transitions (many-shot clips)`, and falls back to `inside_own_utterance` for the regression gate.)

## Script tests

Run the offline unit test suite against the saved fixtures in `scripts/testdata/` (no cloud access required):

```bash
python3 -m unittest discover -s .agents/skills/evaluate-pipeline-quality/scripts -p 'test_*.py' -v
```

This tests input validation, newest-execution selection, log counting, batch object metadata parsing, Monitoring
pagination/lag-buffer/unpriced-model cost handling, every scorer check (`pass`, `fail`, `no data`, including total
transcript failure, `.env.toml` category alignment, `transition_share >= 0.5` across `cut`, `soft_cut`, `fade` and
`dissolve` variants on many-shot clips, and `inside_speech_transition` vs `inside_speech_fallback`),
`compare_rounds.py` regression logic (including check-name aliases and legacy `inside_own_utterance` fallback against
older `results_*.json` baselines), `run_round.sh plan`/suffix guards, and corpus CSV / `get_open_corpus.sh` integrity.
