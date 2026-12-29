# Round report: `<suffix>` against `<baseline suffix>`

- **Change under test:** <PR number and title, release tag, or the config change>
- **Deployment:** <project>; analysis image `<digest>`; `.env.toml` changed: <yes/no and what>
- **Corpus:** open corpus `<v2>`, set `<smoke | pr | release>` (<n> files, <media minutes> min); pacing 45 s / 60 s
- **Rounds:** baseline `<suffix>` (<date>), this round `<suffix>` (<first copy time> to <last completion>)

## At a glance

| Area | Headline | Pass rule | Result |
| --- | --- | --- | --- |
| Transcripts | Files `ok` / `partial` / `failed`; lowest coverage; unchecked seconds | Every speech file `ok` at 1.0; no new gaps | <pass/fail/no data + numbers> |
| Segments | Integrity errors; fallback vs transition boundaries inside speech; `transition_share` and `cut_share` | No integrity errors; fallback inside-speech 10% or less per file (round-wide within `+0.02` of baseline); transition inside-speech is informational; `transition_share >= 0.5` on many-shot clips | |
| Robustness | No-audio and very short files; frame rates stored as probed | Job succeeds; valid segments | |
| Content type | Files whose detected category differs from the manifest | All match | |
| Reliability | 429s, failed re-requests, task retries, slowest file against the task timeout | No lost files; no file near the timeout | |
| Cost | Total, per model and per media minute, at list price | Within about 20% of the baseline | |
| **Verdict** | LGTM, LGTM with follow-ups, or blocked | Follows from the rows above | |

## Regressions

<From compare_rounds.py. One line each, with the files involved. "None" if there are none.>

## Per-file changes

<Only the files whose numbers changed: job minutes, transcript status and coverage, words, segments, fallback and
transition boundaries inside speech, `transition_share` / `cut_share`, category. Link the clip time codes a reviewer
should look at.>

## Issues and follow-ups

<Anything the checks found that the change didn't cause, so it isn't mistaken for a regression next time.>

## Cost

| Model | Input tokens | Output tokens | USD |
| --- | --- | --- | --- |
| <model> | | | |
| **Total** | | | **<total> (<per media minute> per media minute)** |

Prices are list prices from the scorer's `PRICES` table, confirmed against <pricing page or billing> on <date>.
