#!/usr/bin/env bash
# Copyright 2026 Google, LLC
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

set -euo pipefail

# Pinned upstream GitHub commit SHAs (verified 2026-12-19).
# Always fetch GitHub repositories by immutable commit SHA; never scrape
# iabtechlab.com or fetch mutable draft branches.
# Per-file SHA-256 checksums are computed and written to <output-dir>/MANIFEST.txt
# on every run; pass --verify-sha256 <checksums-file> to verify downloaded files
# against pinned checksums from a previously verified download.
MOVIELABS_OMC_COMMIT="dd047298c7aaebf42b71f78f5208a8d872c182ca"
# InteractiveAdvertisingBureau/Taxonomies main (Content 3.1, Ad Product 2.0,
# Audience 1.1, CTV Genre Mapping 3.1). Draft specifications (e.g., develop /
# Content Taxonomy 3.2-draft, public comment open through Jan 8, 2027) are
# intentionally omitted because IAB Tech Lab IPR patent commitments attach only
# to Final Specifications.
IAB_TAXONOMIES_COMMIT="0fa1a8b3d7b6a94d245ee858d936dcfe021ca2c5"

usage() {
  cat <<'EOF'
Usage: scripts/fetch_taxonomies.sh [OPTIONS] <output-dir>

Downloads external controlled vocabularies into <output-dir> (which MUST lie
outside this git repository) and writes a MANIFEST.txt with timestamps, pinned
git commit SHAs, and per-file SHA-256 digests.

Default downloads (Tier 1):
  - IPTC Media Topics JSON-LD (CC BY 4.0)
  - IPTC Genre JSON-LD (CC BY 4.0)

Options:
  --include-ebu-sa         Also fetch Tier 2 EBU RoleCodeCS & IntendedAudienceCS
                           XML (CC BY-SA 3.0 embedded XML headers; share-alike)
                           into tier2/ebu_cs/. Requires both --ebu-cs-sha
                           <40-hex-commit-sha> and --accept-tier2-license. Load
                           only into ontology_restricted via msctl -include-tier2.
                           Note: ebu_ContentGenreCS.xml (CC BY-NC-SA 3.0) is
                           intentionally omitted due to its non-commercial
                           license restriction.
  --ebu-cs-sha <sha>       Immutable 40-hex commit SHA of ebu/ebu_cs to fetch
                           with --include-ebu-sa (never fetches unpinned main).
  --include-movielabs-omc  Fetch MovieLabs/OMC (Apache-2.0) at its pinned commit
                           SHA. Note that the 11 OMC vocabulary CSV exports
                           (CC BY 4.0) are downloaded separately from
                           https://mc.movielabs.com/.
  --include-tier2          Also fetch Tier 2 IAB Tech Lab taxonomies from the
                           pinned main commit on GitHub (never develop or
                           3.2-draft, and never scraping iabtechlab.com).
                           Requires --accept-tier2-license. Load only into the
                           ontology_restricted dataset; never commit to git.
  --include-iab            Alias for --include-tier2.
  --accept-tier2-license   Confirm you have reviewed and accepted the upstream
                           Tier 2 license, terms of use, and IPR policy.
  --verify-sha256 <file>   Verify downloaded files (and any recorded git commit
                           SHAs) against a sha256sum-style checksums file such
                           as a previously verified MANIFEST.txt. Fails closed
                           on any missing file or digest mismatch.
  -h, --help               Show this help message.
EOF
}

INCLUDE_EBU_SA=false
EBU_CS_COMMIT=""
INCLUDE_OMC=false
INCLUDE_TIER2=false
ACCEPT_TIER2=false
CHECKSUMS_FILE=""
OUT_DIR=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --include-ebu-sa)
      INCLUDE_EBU_SA=true
      shift
      ;;
    --ebu-cs-sha)
      if [[ $# -lt 2 ]]; then
        echo "error: --ebu-cs-sha requires a 40-hex commit SHA" >&2
        usage >&2
        exit 2
      fi
      EBU_CS_COMMIT="$2"
      shift 2
      ;;
    --include-movielabs-omc)
      INCLUDE_OMC=true
      shift
      ;;
    --include-tier2|--include-iab)
      INCLUDE_TIER2=true
      shift
      ;;
    --accept-tier2-license)
      ACCEPT_TIER2=true
      shift
      ;;
    --verify-sha256)
      if [[ $# -lt 2 ]]; then
        echo "error: --verify-sha256 requires a checksums file path" >&2
        usage >&2
        exit 2
      fi
      CHECKSUMS_FILE="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    -*)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
    *)
      if [[ -n "$OUT_DIR" ]]; then
        echo "error: multiple output directories given: $OUT_DIR and $1" >&2
        usage >&2
        exit 2
      fi
      OUT_DIR="$1"
      shift
      ;;
  esac
done

if [[ -z "$OUT_DIR" ]]; then
  echo "error: <output-dir> is required" >&2
  usage >&2
  exit 2
fi

if [[ "$INCLUDE_EBU_SA" == true ]]; then
  if [[ ! "$EBU_CS_COMMIT" =~ ^[0-9a-fA-F]{40}$ ]]; then
    echo "error: --include-ebu-sa requires --ebu-cs-sha with a full 40-hex commit SHA for ebu/ebu_cs." >&2
    exit 2
  fi
  if [[ "$ACCEPT_TIER2" != true ]]; then
    echo "error: --include-ebu-sa requires --accept-tier2-license after reviewing the EBU CC BY-SA 3.0 share-alike license." >&2
    exit 2
  fi
fi

if [[ "$INCLUDE_TIER2" == true && "$ACCEPT_TIER2" != true ]]; then
  echo "error: --include-tier2 requires --accept-tier2-license after reviewing upstream IAB Tech Lab license, terms of use, and IPR policy." >&2
  exit 2
fi

if [[ -n "$CHECKSUMS_FILE" && ! -f "$CHECKSUMS_FILE" ]]; then
  echo "error: checksums file not found: $CHECKSUMS_FILE" >&2
  exit 2
fi

resolve_abs() {
  local target="$1"
  if command -v realpath >/dev/null 2>&1 && realpath -m / >/dev/null 2>&1; then
    realpath -m -- "$target"
    return
  fi
  if command -v python3 >/dev/null 2>&1; then
    python3 -c 'import os, sys; print(os.path.realpath(sys.argv[1]))' "$target"
    return
  fi
  # Pure-bash fallback: make absolute, collapse "." and ".." segments lexically,
  # and resolve symlinks on the deepest existing ancestor.
  if [[ "$target" != /* ]]; then
    target="$(pwd -P)/$target"
  fi
  local -a parts=()
  local seg
  local IFS='/'
  for seg in $target; do
    case "$seg" in
      ""|".") ;;
      "..")
        if (( ${#parts[@]} > 1 )); then
          parts=("${parts[@]:0:${#parts[@]}-1}")
        else
          parts=()
        fi
        ;;
      *) parts+=("$seg") ;;
    esac
  done
  local norm="/"
  if (( ${#parts[@]} > 0 )); then
    norm="/${parts[*]}"
  fi
  local existing="$norm"
  local suffix=""
  while [[ ! -d "$existing" ]]; do
    local base parent
    base="$(basename "$existing")"
    parent="$(dirname "$existing")"
    if [[ "$parent" == "$existing" ]]; then
      break
    fi
    suffix="/${base}${suffix}"
    existing="$parent"
  done
  local root
  root="$(cd "$existing" && pwd -P)"
  if [[ "$root" == "/" ]]; then
    printf '%s\n' "${suffix:-/}"
  else
    printf '%s%s\n' "$root" "$suffix"
  fi
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
REPO_ROOT="$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel 2>/dev/null || true)"
ABS_OUT="$(resolve_abs "$OUT_DIR")"

if [[ -n "$REPO_ROOT" ]]; then
  ABS_REPO="$(cd "$REPO_ROOT" && pwd -P)"
  if [[ "$ABS_OUT" == "$ABS_REPO" || "$ABS_OUT" == "$ABS_REPO/"* ]]; then
    echo "error: refusing to write fetched taxonomies inside git repository ($ABS_REPO)." >&2
    exit 1
  fi
fi

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    echo "unavailable"
  fi
}

clone_pinned() {
  local repo_url="$1"
  local commit_sha="$2"
  local dest_dir="$3"
  rm -rf "$dest_dir"
  git init -q "$dest_dir"
  git -C "$dest_dir" remote add origin "$repo_url"
  git -C "$dest_dir" fetch --depth 1 origin "$commit_sha"
  git -C "$dest_dir" checkout -q --detach FETCH_HEAD
  local actual_sha
  actual_sha="$(git -C "$dest_dir" rev-parse HEAD)"
  if [[ "$actual_sha" != "$commit_sha" ]]; then
    echo "error: commit SHA mismatch for $repo_url: got $actual_sha, expected $commit_sha" >&2
    exit 1
  fi
}

verify_checksums() {
  local file="$1"
  local checked=0
  local line
  while IFS= read -r line || [[ -n "$line" ]]; do
    [[ -z "$line" || "$line" == \#* || "$line" == fetched_at_utc=* ]] && continue
    if [[ "$line" =~ ^git[[:space:]]+([^[:space:]]+)[[:space:]]+([0-9a-fA-F]{40})$ ]]; then
      local rel="${BASH_REMATCH[1]}"
      local want_sha="${BASH_REMATCH[2]}"
      if [[ "$rel" == /* || "$rel" == *".."* ]]; then
        echo "error: unsafe path in checksums file: $rel" >&2
        exit 1
      fi
      if [[ ! -d "$ABS_OUT/$rel/.git" ]]; then
        echo "error: expected git checkout missing during verification: $rel" >&2
        exit 1
      fi
      local got_sha
      got_sha="$(git -C "$ABS_OUT/$rel" rev-parse HEAD)"
      local got_lc want_lc
      got_lc="$(printf '%s' "$got_sha" | tr '[:upper:]' '[:lower:]')"
      want_lc="$(printf '%s' "$want_sha" | tr '[:upper:]' '[:lower:]')"
      if [[ "$got_lc" != "$want_lc" ]]; then
        echo "error: git SHA mismatch for $rel: got $got_sha, expected $want_sha" >&2
        exit 1
      fi
      checked=$((checked + 1))
      continue
    fi
    if [[ "$line" =~ ^([0-9a-fA-F]{64})[[:space:]]+(.+)$ ]]; then
      local want="${BASH_REMATCH[1]}"
      local rel="${BASH_REMATCH[2]}"
      if [[ "$rel" == /* || "$rel" == *".."* ]]; then
        echo "error: unsafe path in checksums file: $rel" >&2
        exit 1
      fi
      if [[ ! -f "$ABS_OUT/$rel" ]]; then
        echo "error: expected file missing during SHA-256 verification: $rel" >&2
        exit 1
      fi
      local got
      got="$(sha256_file "$ABS_OUT/$rel")"
      if [[ "$got" == "unavailable" ]]; then
        echo "error: neither sha256sum nor shasum is installed; cannot verify SHA-256 digests." >&2
        exit 1
      fi
      local got_lc want_lc
      got_lc="$(printf '%s' "$got" | tr '[:upper:]' '[:lower:]')"
      want_lc="$(printf '%s' "$want" | tr '[:upper:]' '[:lower:]')"
      if [[ "$got_lc" != "$want_lc" ]]; then
        echo "error: SHA-256 mismatch for $rel: got $got, expected $want" >&2
        exit 1
      fi
      checked=$((checked + 1))
      continue
    fi
    echo "error: unrecognized line in checksums file $file: $line" >&2
    exit 1
  done <"$file"

  if [[ "$checked" -eq 0 ]]; then
    echo "error: checksums file contained no verifiable entries: $file" >&2
    exit 1
  fi
  echo "Verified $checked checksum/commit entries from $file."
}

mkdir -p "$ABS_OUT/tier1/iptc"
MANIFEST="$ABS_OUT/MANIFEST.txt"
{
  printf 'fetched_at_utc=%s\n' "$(date -u +"%Y-%m-%dT%H:%M:%SZ")"
  printf '# Never commit fetched taxonomy files to this repository.\n'
} >"$MANIFEST"

record_file() {
  local rel="$1"
  local digest
  digest="$(sha256_file "$ABS_OUT/$rel")"
  printf '%s  %s\n' "$digest" "$rel" >>"$MANIFEST"
}

echo "Fetching IPTC Media Topics and Genre JSON-LD (CC BY 4.0)..."
curl -fsSL "https://cv.iptc.org/newscodes/mediatopic/?format=json&lang=x-all" \
  -o "$ABS_OUT/tier1/iptc/mediatopic.jsonld"
record_file "tier1/iptc/mediatopic.jsonld"

curl -fsSL "https://cv.iptc.org/newscodes/genre/?format=json&lang=x-all" \
  -o "$ABS_OUT/tier1/iptc/genre.jsonld"
record_file "tier1/iptc/genre.jsonld"

# NOTE: ebu/ebu_cs ebu_ContentGenreCS.xml carries an embedded CC BY-NC-SA 3.0
# (non-commercial, share-alike) XML header and is intentionally omitted here.
# Share-alike files (ebu_RoleCodeCS.xml, ebu_IntendedAudienceCodeCS.xml;
# CC BY-SA 3.0) are Tier 2 and skipped by default so no unpinned branch is ever
# fetched; pass --include-ebu-sa --ebu-cs-sha <40-hex-commit-sha>
# --accept-tier2-license to fetch them into tier2/ebu_cs/.
if [[ "$INCLUDE_EBU_SA" == true ]]; then
  echo "WARNING: ebu_RoleCodeCS.xml and ebu_IntendedAudienceCodeCS.xml carry CC BY-SA 3.0 XML headers (share-alike); storing under tier2/ebu_cs/."
  mkdir -p "$ABS_OUT/tier2/ebu_cs"
  EBU_RAW_BASE="https://raw.githubusercontent.com/ebu/ebu_cs/${EBU_CS_COMMIT}/metadata/cs"
  for xml_name in ebu_RoleCodeCS.xml ebu_IntendedAudienceCodeCS.xml; do
    curl -fsSL "$EBU_RAW_BASE/$xml_name" -o "$ABS_OUT/tier2/ebu_cs/$xml_name"
    record_file "tier2/ebu_cs/$xml_name"
  done
fi

if [[ "$INCLUDE_OMC" == true ]]; then
  echo "Fetching MovieLabs/OMC at pinned commit $MOVIELABS_OMC_COMMIT..."
  OMC_DIR="$ABS_OUT/tier1/movielabs_omc"
  clone_pinned "https://github.com/MovieLabs/OMC.git" "$MOVIELABS_OMC_COMMIT" "$OMC_DIR"
  printf 'git  tier1/movielabs_omc  %s\n' "$MOVIELABS_OMC_COMMIT" >>"$MANIFEST"
  echo "NOTE: Download the 11 OMC vocabulary CSV exports separately from https://mc.movielabs.com/ (CC BY 4.0) into $ABS_OUT/tier1/movielabs_omc_vocab/."
fi

if [[ "$INCLUDE_TIER2" == true ]]; then
  cat <<'NOTICE'
CUSTOMER RESPONSIBILITY NOTICE (Tier 2 — IAB Tech Lab Taxonomies):
  The InteractiveAdvertisingBureau/Taxonomies repository does not contain a
  standalone LICENSE file; its README references CC-BY-3.0 for OpenRTB. You
  are solely responsible for reviewing and complying with applicable IAB Tech
  Lab license terms, website terms of use, and IPR policy before downloading
  or deploying these taxonomies.
  - Only the pinned main commit is fetched (no develop / 3.2-draft specs).
  - Load only into the ontology_restricted dataset via msctl -include-tier2.
  - Never commit downloaded taxonomy files to git or bake them into images.
NOTICE
  mkdir -p "$ABS_OUT/tier2"
  IAB_MAIN="$ABS_OUT/tier2/iab_main"
  clone_pinned "https://github.com/InteractiveAdvertisingBureau/Taxonomies.git" "$IAB_TAXONOMIES_COMMIT" "$IAB_MAIN"
  printf 'git  tier2/iab_main  %s\n' "$IAB_TAXONOMIES_COMMIT" >>"$MANIFEST"
  while IFS= read -r -d '' tsv; do
    rel="${tsv#"$ABS_OUT/"}"
    record_file "$rel"
  done < <(find "$IAB_MAIN" -name '*.tsv' -print0 | sort -z)
fi

if [[ -n "$CHECKSUMS_FILE" ]]; then
  verify_checksums "$CHECKSUMS_FILE"
fi

echo ""
echo "Manifest written to $MANIFEST:"
cat "$MANIFEST"
