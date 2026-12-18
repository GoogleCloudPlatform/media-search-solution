#!/usr/bin/env bash
#
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# get_open_corpus.sh: download the media-search open eval corpus (v1) and check every file against its pinned SHA-256,
# so every test bed runs on identical bytes. The files come from their original public sources (Internet Archive, NASA,
# Google Cloud sample data); nothing is re-hosted.
#
#   bash get_open_corpus.sh open_corpus_v1.csv                         # all 28 files (5.3 GiB) into ./open_corpus_v1/
#   SET=pr bash get_open_corpus.sh open_corpus_v1.csv                  # one set: smoke (1 file), pr (15) or release (28)
#   bash get_open_corpus.sh open_corpus_v1.csv gs://YOUR_BUCKET/open   # into your own bucket, streamed (Cloud Shell)
#   SOURCE=mirror MIRROR=gs://BUCKET/open bash get_open_corpus.sh open_corpus_v1.csv   # from a copy you can read
#
# Needs curl and python3 (macOS and Cloud Shell have both), plus gcloud for a gs:// destination or SOURCE=mirror.
# Safe to re-run: verified files are skipped, and local downloads resume. Archive.org can be slow; just run it again.
# Results go to get_open_corpus_log.tsv. Exits 1 if any file failed or doesn't match its SHA-256.
set -euo pipefail
LIST="${1:?usage: bash get_open_corpus.sh open_corpus_v1.csv [DEST]}"
DEST="${2:-$PWD/open_corpus_v1}"
SET="${SET:-release}"
SOURCE="${SOURCE:-origin}"   # origin: the public url in the list; mirror: a copy in a bucket you can read
MIRROR="${MIRROR:-}"
LOG="${LOG:-$PWD/get_open_corpus_log.tsv}"
if command -v sha256sum >/dev/null; then SHA="sha256sum"; else SHA="shasum -a 256"; fi
case "$SET" in smoke|pr|release) ;; *) echo "SET must be smoke, pr or release" >&2; exit 2 ;; esac
case "$SOURCE" in origin|mirror) ;; *) echo "SOURCE must be origin or mirror" >&2; exit 2 ;; esac
if [ "$SOURCE" = mirror ] && [ -z "$MIRROR" ]; then echo "SOURCE=mirror needs MIRROR=gs://..." >&2; exit 2; fi

TSV=$(mktemp)
TMP=$(mktemp -d)
trap 'rm -rf "$TSV" "$TMP"' EXIT
python3 - "$LIST" "$SET" > "$TSV" << 'EOF'
import csv, sys
for r in csv.DictReader(open(sys.argv[1], newline="", encoding="utf-8")):
    if sys.argv[2] in r["sets"].split(";"):
        print("\t".join([r["id"], r["file"], r["url"], r["sha256"].lower(), r["bytes"]]))
EOF
n=$(wc -l < "$TSV" | tr -d ' ')
[ "$n" -gt 0 ] || { echo "no files in set $SET" >&2; exit 2; }
echo "set $SET: $n files -> $DEST (source: $SOURCE)"
[ -f "$LOG" ] || printf 'id\tfile\tdest\tsha256_pinned\tstatus\tsha256_got\tbytes\tat_utc\n' > "$LOG"
[[ "$DEST" == gs://* ]] || mkdir -p "$DEST"

ok=0; skipped=0; bad=0
log() { printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" "$5" "$6" "$7" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >> "$LOG"; }

while IFS=$'\t' read -r id file url want bytes; do
  src="$url"
  [ "$SOURCE" = mirror ] && src="$MIRROR/$file"
  if [[ "$DEST" == gs://* ]]; then
    dst="$DEST/$file"
    if awk -F'\t' -v d="$dst" -v s="$want" '$3 == d && $4 == s && $5 == "ok" { f = 1 } END { exit !f }' "$LOG" &&
       gcloud storage objects describe "$dst" --format='value(size)' > /dev/null 2>&1; then
      echo "skip $id: already verified in $dst"; skipped=$((skipped + 1)); continue
    fi
    echo "== $id -> $dst"
    rm -f "$TMP/sha"
    if [[ "$src" == gs://* ]]; then
      gcloud storage cp "$src" "$dst" --no-user-output-enabled || { echo "   FAILED: copy"; log "$id" "$file" "$dst" "$want" FAILED "" ""; bad=$((bad + 1)); continue; }
      gcloud storage cat "$dst" | $SHA | cut -d' ' -f1 > "$TMP/sha"
    else
      if ! curl -fsSL --retry 5 --retry-delay 15 "$src" | tee >($SHA | cut -d' ' -f1 > "$TMP/sha") |
           gcloud storage cp - "$dst" --no-user-output-enabled; then
        echo "   FAILED: download or upload"; log "$id" "$file" "$dst" "$want" FAILED "" ""; bad=$((bad + 1)); continue
      fi
      for _ in $(seq 1 60); do [ -s "$TMP/sha" ] && break; sleep 1; done
    fi
    got=$(cat "$TMP/sha" 2> /dev/null || true)
    size=$(gcloud storage objects describe "$dst" --format='value(size)' 2> /dev/null || true)
    if [ "$got" = "$want" ]; then
      echo "   ok, $size bytes"; log "$id" "$file" "$dst" "$want" ok "$got" "$size"; ok=$((ok + 1))
    else
      echo "   MISMATCH: got ${got:-nothing}; the object is left in place but not marked verified"
      log "$id" "$file" "$dst" "$want" MISMATCH "$got" "$size"; bad=$((bad + 1))
    fi
  else
    out="$DEST/$file"
    if [ -s "$out" ] && [ "$($SHA < "$out" | cut -d' ' -f1)" = "$want" ]; then
      echo "skip $id: $out already verified"; skipped=$((skipped + 1)); continue
    fi
    echo "== $id -> $out"
    if [[ "$src" == gs://* ]]; then
      gcloud storage cp "$src" "$out.part" --no-user-output-enabled || { echo "   FAILED: copy"; log "$id" "$file" "$out" "$want" FAILED "" ""; bad=$((bad + 1)); continue; }
    else
      # -C - resumes a partial download left by an earlier run.
      curl -fSL --retry 5 --retry-delay 15 -C - -o "$out.part" "$src" || { echo "   FAILED: download (run again to resume)"; log "$id" "$file" "$out" "$want" FAILED "" ""; bad=$((bad + 1)); continue; }
    fi
    got=$($SHA < "$out.part" | cut -d' ' -f1)
    size=$(wc -c < "$out.part" | tr -d ' ')
    if [ "$got" = "$want" ]; then
      mv "$out.part" "$out"; echo "   ok, $size bytes"; log "$id" "$file" "$out" "$want" ok "$got" "$size"; ok=$((ok + 1))
    else
      rm -f "$out.part"; echo "   MISMATCH: got $got; deleted, so the next run fetches it again"
      log "$id" "$file" "$out" "$want" MISMATCH "$got" "$size"; bad=$((bad + 1))
    fi
  fi
done < "$TSV"

echo "done: $ok fetched, $skipped already there, $bad failed or mismatched (log: $LOG)"
[ "$bad" -eq 0 ]
