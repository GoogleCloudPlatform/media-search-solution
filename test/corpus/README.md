# Open reference corpus (v1)

A fixed set of public test media for regression rounds of the pipeline
(`.agents/skills/evaluate-pipeline-quality`). Every file is fetched from its original public source and checked
against a pinned SHA-256, so every test bed runs on identical bytes. Nothing is re-hosted here.

| File | What it is |
| --- | --- |
| `open_corpus_v1.csv` | 28 files, 11.25 h: Google Cloud sample clips; public-domain films, TV episodes and newsreels from the Internet Archive; NASA footage; the Blender open films. Per file: sets, category, source URL, size, duration, SHA-256, source page, rights basis, frame rate, audio and the hard cases it covers |
| `get_open_corpus.sh` | Downloads a set to a local folder or streams it into your own bucket, checking every SHA-256 |
| `search_probes_open_v1.csv` | 21 search queries with known answers on this corpus. Status `confirmed` was checked by eye; `draft` still needs checking |

## Sets

| Set | Files | Media | Use |
| --- | --- | --- | --- |
| `smoke` | 1 | 35 s | After a deploy |
| `pr` | 15 short files | 44 min | Every PR or configuration change |
| `release` | all 28 | 11.25 h | Releases and model changes |

## Fetch

```bash
# Into your own bucket (from Cloud Shell or any machine with gcloud):
SET=pr bash test/corpus/get_open_corpus.sh test/corpus/open_corpus_v1.csv gs://YOUR_BUCKET/open_corpus_v1
# Or to a local folder:
SET=release bash test/corpus/get_open_corpus.sh test/corpus/open_corpus_v1.csv
```

It's safe to re-run: verified files are skipped, and local downloads resume. The Internet Archive can be slow; run it
again if a download fails.

## Rights

Each row records its rights basis (public domain, CC BY, US government work, or Google sample media) and the source
page it was checked against. If you find a problem with any file, open an issue and we'll replace it in the next
version. Rounds are only compared within one corpus version.
