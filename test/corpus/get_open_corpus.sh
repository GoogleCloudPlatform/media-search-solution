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
# get_open_corpus.sh: download the media-search open eval corpus and check every file against its pinned SHA-256,
# so every test bed runs on identical bytes. The files come from their original public sources (Internet Archive, NASA,
# Google Cloud sample data); nothing is re-hosted.
#
#   bash get_open_corpus.sh open_corpus_v2.csv                        # all 30 files (12.6 GiB) into ./open_corpus_v2/
#   SET=pr bash get_open_corpus.sh open_corpus_v2.csv                 # one set: smoke (1 file), pr (15) or release (30)
#   bash get_open_corpus.sh open_corpus_v2.csv gs://YOUR_BUCKET/open_corpus_v2   # into your own bucket (Cloud Shell)
#   SOURCE=mirror MIRROR=gs://BUCKET/open bash get_open_corpus.sh open_corpus_v2.csv   # from a copy you can read
#   URL_OVERRIDES=/path/to/urls.tsv bash get_open_corpus.sh open_corpus_v1.csv         # local id<TAB>url overrides (untracked)
#   bash get_open_corpus.sh open_corpus_v1.csv                        # v1 (28 files) into ./open_corpus_v1/
#
# Into a bucket: the Internet Archive often drops long transfers part-way, and v2 has a 4.7 GB file, so each file is
# first downloaded to WORKDIR (default ${TMPDIR:-/tmp}/get_open_corpus_<user>), resuming after a drop (up to ATTEMPTS
# tries, default 10), then checked against its SHA-256, copied up with gcloud storage cp and deleted locally. WORKDIR
# needs room for the largest file in the set: 4.7 GB for release, 0.6 GB for pr. STREAM=1 streams straight into the
# bucket instead, as earlier versions did: no local disk, but a dropped transfer starts that file over on the next run.
# Downloads to a local folder resume the same way.
#
# Needs curl and python3 (macOS and Cloud Shell have both), plus gcloud for a gs:// destination or SOURCE=mirror.
# Safe to re-run: verified files are skipped, and downloads resume. Archive.org can be slow; just run it again.
# Results go to get_open_corpus_log.tsv. Exits 1 if any file failed or doesn't match its SHA-256.
set -euo pipefail
LIST="${1:?usage: bash get_open_corpus.sh open_corpus_v2.csv [DEST]}"
[ -f "$LIST" ] || { echo "manifest not found: $LIST" >&2; exit 2; }
DEST="${2:-$PWD/$(basename "$LIST" .csv)}"
DEST="${DEST%/}"
SET="${SET:-release}"
SOURCE="${SOURCE:-origin}"   # origin: the public url in the list; mirror: a copy in a bucket you can read
MIRROR="${MIRROR:-}"
MIRROR="${MIRROR%/}"
URL_OVERRIDES="${URL_OVERRIDES:-}"   # optional local TSV (id<TAB>url) for removed/private origin URLs
LOG="${LOG:-$PWD/get_open_corpus_log.tsv}"
STREAM="${STREAM:-0}"        # 1: stream into a gs:// destination with no local copy (no resume)
WORKDIR="${WORKDIR:-${TMPDIR:-/tmp}/get_open_corpus_${USER:-$(id -u)}}"   # local staging dir for gs:// uploads
ATTEMPTS="${ATTEMPTS:-10}"   # download attempts per file; each one resumes the partial file

if command -v sha256sum >/dev/null 2>&1; then
  SHA="sha256sum"
elif command -v shasum >/dev/null 2>&1; then
  SHA="shasum -a 256"
else
  echo "need sha256sum or shasum on PATH" >&2
  exit 2
fi
case "$SET" in smoke|pr|release) ;; *) echo "SET must be smoke, pr or release" >&2; exit 2 ;; esac
case "$SOURCE" in origin|mirror) ;; *) echo "SOURCE must be origin or mirror" >&2; exit 2 ;; esac
case "$STREAM" in 0|1) ;; *) echo "STREAM must be 0 or 1" >&2; exit 2 ;; esac
case "$ATTEMPTS" in ''|*[!0-9]*|0) echo "ATTEMPTS must be a positive number" >&2; exit 2 ;; esac
if [ "$SOURCE" = mirror ] && [ -z "$MIRROR" ]; then echo "SOURCE=mirror needs MIRROR=gs://..." >&2; exit 2; fi
if [ -n "$URL_OVERRIDES" ] && [ ! -f "$URL_OVERRIDES" ]; then echo "URL_OVERRIDES not found: $URL_OVERRIDES" >&2; exit 2; fi

ROWS=$(mktemp)
TMP=$(mktemp -d)
trap 'rm -rf "$ROWS" "$TMP"' EXIT
# Use ASCII Unit Separator (0x1f) so empty URL fields are never collapsed by bash IFS whitespace splitting.
python3 - "$LIST" "$SET" "$URL_OVERRIDES" > "$ROWS" << 'EOF'
import csv, sys
overrides = {}
if sys.argv[3]:
    with open(sys.argv[3], encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            parts = line.split("\t", 1)
            if len(parts) == 2 and parts[0] and parts[1]:
                overrides[parts[0].strip()] = parts[1].strip()
with open(sys.argv[1], newline="", encoding="utf-8") as fh:
    for r in csv.DictReader(fh):
        if sys.argv[2] in r["sets"].split(";"):
            url = overrides.get(r["id"], r["url"]).strip()
            print("\x1f".join([r["id"], r["file"], r["sha256"].lower(), r["bytes"], url]))
EOF
n=$(wc -l < "$ROWS" | tr -d ' ')
[ "$n" -gt 0 ] || { echo "no files in set $SET" >&2; exit 2; }
echo "set $SET: $n files -> $DEST (source: $SOURCE)"
[ -f "$LOG" ] || printf 'id\tfile\tdest\tsha256_pinned\tstatus\tsha256_got\tbytes\tat_utc\n' > "$LOG"
[[ "$DEST" == gs://* ]] || mkdir -p "$DEST"

ok=0; skipped=0; bad=0
log() { printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" "$5" "$6" "$7" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >> "$LOG"; }
size_of() { if [ -f "$1" ]; then wc -c < "$1" | tr -d ' '; else echo 0; fi; }

# download URL PART BYTES: fetch URL into PART, resuming a partial PART left by a dropped transfer or an earlier run.
# A PART that already has the pinned size is left as it is. Returns curl's exit code after the last attempt.
download() {
  local url="$1" part="$2" bytes="$3" try=1 rc have
  case "$bytes" in *[!0-9]*) bytes="" ;; esac   # no usable pinned size: rely on curl and the SHA-256 alone
  while :; do
    have=$(size_of "$part")
    if [ -n "$bytes" ] && [ "$have" = "$bytes" ]; then return 0; fi
    if [ -n "$bytes" ] && [ "$have" -gt "$bytes" ]; then rm -f "$part"; fi   # longer than pinned: start over
    rc=0
    curl -fSL --connect-timeout 30 --speed-limit 1000 --speed-time 300 -C - -o "$part" "$url" < /dev/null || rc=$?
    if [ "$rc" = 0 ]; then
      if [ -z "$bytes" ] || [ "$(size_of "$part")" -ge "$bytes" ]; then return 0; fi
      rc=18                                                # ended early without an error: resume it like a drop
    fi
    [ "$rc" = 23 ] && return "$rc"                         # can't write the file (disk full?): retrying won't help
    if [ "$rc" = 33 ] || [ "$rc" = 36 ]; then rm -f "$part"; fi   # the server can't resume: start over
    [ "$try" -ge "$ATTEMPTS" ] && return "$rc"
    echo "   attempt $try of $ATTEMPTS: curl exit $rc at $(size_of "$part") of ${bytes:-?} bytes; resuming in 15 s"
    try=$((try + 1))
    sleep 15
  done
}

while IFS=$'\x1f' read -r id file want bytes url <&3; do
  src="$url"
  [ "$SOURCE" = mirror ] && src="$MIRROR/$file"
  if [[ "$DEST" == gs://* ]]; then
    dst="$DEST/$file"
    if awk -F'\t' -v d="$dst" -v s="$want" '$3 == d && $4 == s && $5 == "ok" { f = 1 } END { exit !f }' "$LOG"; then
      remote_size=$(gcloud storage objects describe "$dst" --format='value(size)' 2>/dev/null || true)
      if [ -n "$remote_size" ] && { [ -z "$bytes" ] || [ "$remote_size" = "$bytes" ]; }; then
        echo "skip $id: already verified in $dst"; skipped=$((skipped + 1)); continue
      fi
    fi
    if [ -z "$src" ]; then
      echo "== $id -> $dst"
      echo "   NO_URL: no public origin URL for $id ($file); use open_corpus_v2.csv, SOURCE=mirror, or URL_OVERRIDES"
      log "$id" "$file" "$dst" "$want" NO_URL "" ""; bad=$((bad + 1)); continue
    fi
    echo "== $id -> $dst"
    rm -f "$TMP/sha"
    if [[ "$src" == gs://* ]]; then
      gcloud storage cp "$src" "$dst" --no-user-output-enabled < /dev/null || { echo "   FAILED: copy"; log "$id" "$file" "$dst" "$want" FAILED "" ""; bad=$((bad + 1)); continue; }
      gcloud storage cat "$dst" < /dev/null | $SHA | cut -d' ' -f1 > "$TMP/sha"
    elif [ "$STREAM" = 1 ]; then
      if ! curl -fsSL --retry 5 --retry-delay 15 "$src" < /dev/null | tee >($SHA | cut -d' ' -f1 > "$TMP/sha") |
           gcloud storage cp - "$dst" --no-user-output-enabled; then
        echo "   FAILED: download or upload"; log "$id" "$file" "$dst" "$want" FAILED "" ""; bad=$((bad + 1)); continue
      fi
      for _ in $(seq 1 60); do [ -s "$TMP/sha" ] && break; sleep 1; done
    else
      mkdir -p "$WORKDIR"
      chmod 700 "$WORKDIR" 2>/dev/null || true
      part="$WORKDIR/$file.part"
      free_kb=$(df -Pk "$WORKDIR" 2>/dev/null | awk 'NR == 2 && $4 ~ /^[0-9]+$/ { print $4 }')
      case "$bytes" in ''|*[!0-9]*) need_kb=0 ;; *) need_kb=$(( (bytes - $(size_of "$part")) / 1024 )) ;; esac
      if [ -n "$free_kb" ] && [ "$free_kb" -lt "$need_kb" ]; then
        echo "   WARNING: $WORKDIR has $((free_kb / 1024)) MiB free and this file needs $((need_kb / 1024)) MiB more;" \
             "set WORKDIR to a disk with more room, or STREAM=1"
      fi
      if ! download "$src" "$part" "$bytes"; then
        echo "   FAILED: download (run again to resume $part)"
        log "$id" "$file" "$dst" "$want" FAILED "" ""; bad=$((bad + 1)); continue
      fi
      $SHA < "$part" | cut -d' ' -f1 > "$TMP/sha"
      got=$(cat "$TMP/sha")
      if [ "$got" != "$want" ]; then
        size=$(size_of "$part")
        rm -f "$part"; echo "   MISMATCH: got $got; deleted before upload, so the next run fetches it again"
        log "$id" "$file" "$dst" "$want" MISMATCH "$got" "$size"; bad=$((bad + 1)); continue
      fi
      if ! gcloud storage cp "$part" "$dst" --no-user-output-enabled < /dev/null; then
        echo "   FAILED: upload (the checked file stays in $part; run again to upload it)"
        log "$id" "$file" "$dst" "$want" FAILED "" ""; bad=$((bad + 1)); continue
      fi
      rm -f "$part"
    fi
    got=$(cat "$TMP/sha" 2>/dev/null || true)
    size=$(gcloud storage objects describe "$dst" --format='value(size)' 2>/dev/null || true)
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
    if [ -z "$src" ]; then
      echo "== $id -> $out"
      echo "   NO_URL: no public origin URL for $id ($file); use open_corpus_v2.csv, SOURCE=mirror, or URL_OVERRIDES"
      log "$id" "$file" "$out" "$want" NO_URL "" ""; bad=$((bad + 1)); continue
    fi
    echo "== $id -> $out"
    if [[ "$src" == gs://* ]]; then
      gcloud storage cp "$src" "$out.part" --no-user-output-enabled < /dev/null || { echo "   FAILED: copy"; log "$id" "$file" "$out" "$want" FAILED "" ""; bad=$((bad + 1)); continue; }
    else
      # Resumes a partial download left by a dropped transfer or an earlier run.
      if ! download "$src" "$out.part" "$bytes"; then
        echo "   FAILED: download (run again to resume)"; log "$id" "$file" "$out" "$want" FAILED "" ""; bad=$((bad + 1)); continue
      fi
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
done 3< "$ROWS"

echo "done: $ok fetched, $skipped already there, $bad failed or mismatched (log: $LOG)"
[ "$bad" -eq 0 ]
