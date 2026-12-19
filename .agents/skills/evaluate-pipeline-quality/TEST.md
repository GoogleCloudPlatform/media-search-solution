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
and 4 `no_audio`, all at coverage 1.0, with no integrity errors; two failing checks, cut snapping on 1 of the 2
many-shot clips (`gbikes_dinosaur`) and content type on 18 of 28 files; and USD 20.86 at list price (0.0309 per media
minute). The comparison with the previous round should show the transcript check moving from fail to pass, and no
other regressions. (Checked on Dec 17: the draft scorer reproduces the original round scorer on all 252 per-file
fields.)

## Script tests

Run the scorer against saved fixtures (a BigQuery row, a transcript JSON, a low-res object's metadata and a log
extract) without cloud access; each check must return pass, fail or no data as expected. To do: add the fixtures under
`scripts/testdata/` with the first PR.
