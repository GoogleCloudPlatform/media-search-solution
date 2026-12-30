# Open reference corpus (v2)

A fixed set of public test media for regression rounds of the pipeline
(`.agents/skills/evaluate-pipeline-quality`). Every file is fetched from its original public source and checked
against a pinned SHA-256, so every test bed runs on identical bytes. Nothing is re-hosted here.

| File | What it is |
| --- | --- |
| `open_corpus_v2.csv` | The current list, 30 files and 11.56 h: Google Cloud sample clips; public-domain films, TV episodes and newsreels from the Internet Archive; NASA footage; the Blender open films. Per file: sets, category, source URL, size, duration, SHA-256, source page, rights basis, frame rate, audio, the hard cases it covers, tier, twin and the v1 file it replaces |
| `get_open_corpus.sh` | Downloads a set to a local folder or into your own bucket, checking every SHA-256 |
| `search_probes_open_v2.csv` | 19 search queries with known answers on v2. Status `confirmed` was checked by eye; `draft` still needs checking |
| `open_corpus_v1.csv`, `search_probes_open_v1.csv` | The first version (28 files, 11.25 h, 21 probes), kept so earlier published rounds can still be re-scored. The public download/details URLs for `ia05` (*Charade*) are removed (rights unclear), while its pinned SHA-256 and metadata remain |

## Sets

| Set | Files | Media | Size | Use |
| --- | --- | --- | --- | --- |
| `smoke` | 1 | 35 s | 1.5 MB | After a deploy |
| `pr` | 15 short files | 44 min | 1.2 GB | Every PR or configuration change |
| `release` | all 30 | 11.56 h | 13.6 GB | Releases and model changes |

## Tiers

The `tier` column separates fair copies of their source from copies kept for a known defect.

- **`clean`** (23 files): the Google samples (gs01-gs11), *Scarlet Street* (ia03), *The Stranger* in 720p (ia04r),
  Dragnet "The Big Seventeen" (ia06b), *The Beverly Hillbillies* (ia07), two newsreels (ia10, ia11), the three NASA
  files (na01, na02l, na03r) and the three Blender films (bl01r, bl02r, bl03).
- **`hard_case`** (7 files): copies with a known defect, kept to test how the pipeline copes with it. The defect is
  also named in the file's `hard_cases`.

| id | Title | Defect |
| --- | --- | --- |
| ia01 | *D.O.A.* (1949) | A blended frame (a double exposure of both shots) at most cuts; one repeated frame in five (24 fps film in a 29.97 fps file) |
| ia02 | *Detour* (1945) | Soft, flat picture; one repeated frame in five |
| ia04 | *The Stranger* (1946), the v1 copy | Repeated frames (24 fps film in a 29.97 fps file), and a shortened edit: about 225 s shorter than ia04r, with footage missing at several points |
| ia06 | Dragnet: "The Big Sorrow" (1952) | Clipped highlights and halos; blended frames at some cuts |
| ia09 | Universal Newsreel, Nov 28, 1963 | Blended frames at about a third of the cuts |
| ia12, ia12r | Universal Newsreel, Jun 28, 1962 | Blended frames at about half the cuts |

**Twin:** ia12r (`twin_of` = ia12) is the 1280x720 upload of the same newsreel transfer as ia12, on the same timeline
(zero offset, the same 10,906 frames). The pair tests resolution and bitrate on identical content, and answers on ia12
carry over to ia12r unchanged. ia04 and ia04r are not twins: they are different edits.

## Changes from v1

| v2 | v1 | Why |
| --- | --- | --- |
| na02l | na02 | NASA's `~large` rendition of the same Apollo 11 transfer, at its native 59.94 fps (na02 keeps every other frame); the same moments are 0.05 s earlier |
| na03r | na03 | NASA's `~orig` rendition of KSC 69-71212: native 24 fps without repeated frames, at 1812x1812 |
| bl01r | bl01 | The official 2008 720p AVI of *Big Buck Bunny* instead of a 640x360 copy, with the same frames |
| bl02r | bl02 | The official 1080p WebM of *Tears of Steel* instead of an 862x360 copy, on the same timeline |
| ia04r | (new) | *The Stranger* at its native 23.976 fps, without repeated frames, in the full-length edit; ia04 stays as a hard case |
| ia06b | (new) | A clean Dragnet episode, "The Big Seventeen", from a rerun print that keeps its sponsor ads |
| ia12r | (new) | The 720p twin of ia12 |
| (removed) | ia05 | *Charade* (1963): the rights of its score and of the story it is based on are unclear |

**Containers:** v1 was all MP4. v2 adds AVI (bl01r, MPEG-4 Part 2 video), WebM (bl02r, VP8 and Vorbis), MKV (ia04r),
an MPEG-2 program stream (ia06b) and MOV (ia12r). The pipeline's proxy is always `.mp4`, whatever the source's
container. bl01r and ia04r carry AC-3 5.1 audio, which exercises the downmix for transcription, and na02l runs at
59.94 fps.

## Fetch

```bash
# Into your own bucket (from Cloud Shell or any machine with gcloud):
SET=pr bash test/corpus/get_open_corpus.sh test/corpus/open_corpus_v2.csv gs://YOUR_BUCKET/open_corpus_v2
# Or to a local folder (./open_corpus_v2):
SET=release bash test/corpus/get_open_corpus.sh test/corpus/open_corpus_v2.csv
```

For a bucket, each file is downloaded to a local working folder first (`WORKDIR`, default
`${TMPDIR:-/tmp}/get_open_corpus_<user>`), checked, copied up and then deleted, because the Internet Archive often drops long
transfers part-way. The folder needs room for the largest file in the set: 4.7 GB for `release`, 0.6 GB for `pr`.
`STREAM=1` streams straight into the bucket instead, with no local copy and no resume.

It's safe to re-run: verified files are skipped, and downloads resume where they stopped. The Internet Archive can be
slow; run it again if a download still fails.

For v1, pass its list instead (it goes to `./open_corpus_v1` by default), and pass the v1 manifest to the skill's
scripts (`MANIFEST=` for `run_round.sh`, `--manifest` for `score_round.py`). Because `ia05`'s public URL was removed
from `open_corpus_v1.csv`, fetching all 28 v1 files requires either a private mirror (`SOURCE=mirror MIRROR=gs://...`)
or a local, untracked `id<TAB>url` override file (`URL_OVERRIDES=/path/to/urls.local.tsv`); either path still checks
the pinned SHA-256.

**Categories note:** `open_corpus_v2.csv` labels files as `movie`, `news`, `short` or `tv_episode`. Because
`configs/.env.toml` currently configures only `trailer`, `trailer_comp`, `movie`, `news` and `sports`,
`score_round.py` aligns its content-type check with `configs/.env.toml` until `short` and `tv_episode` are added in
future versions.

## Search probes

`search_probes_open_v2.csv` is the v1 list without the two probes whose answer is the film *Charade*
(`open_cary_grant_cross` and `open_regina_lampert`); the negative control no longer lists *Charade*'s ski scenes as near
misses. The Apollo 11 line (`open_lunar_window`) is 0.05 s earlier, to match na02l; the *Tears of Steel* line is
unchanged. Probes on the Jun 28, 1962 newsreel hold for both ia12 and ia12r.

## Rights

Each row records its rights basis (public domain, CC BY, US government work, or Google sample media) and the source
page it was checked against. In particular:

- **Google Cloud sample clips** (gs01-gs11): published by Google for its Cloud documentation. `animals.mp4` (gs08)
  includes excerpts of third-party studio animation, so treat it as a test input only: don't redistribute it or publish
  clips, frames or descriptions derived from it.
- **Blender films** (bl01r, bl02r, bl03): CC BY 3.0. Credit the Blender Foundation wherever they are shown.
- **NASA footage** (na01, na02l, na03r): US government works, but NASA's media guidelines don't allow any use that
  implies NASA's endorsement.
- **Universal Newsreels** (ia09-ia12, ia12r): Universal deeded its newsreel library to the US Government in 1974, and
  the films are held by the National Archives, which cautions that they can contain third-party music and acquired
  footage. ia12 and ia12r include 1937 footage of the Hindenburg disaster and of the Louis vs Braddock fight.
- **Dragnet** (ia06, ia06b): the theme music may still be protected. ia06b keeps the sponsor ads of a 1958 rerun print
  (cigarettes, a denture toothpaste and a car), and the renewal of its 1952 copyright hasn't been checked.
- ***The Beverly Hillbillies*** (ia07): the theme song is protected.
- ***The Stranger*** (ia04, ia04r): contains documentary footage of concentration camps.

If you find a problem with any file, open an issue and we'll replace it in the next version. Rounds are only compared
within one corpus version.
