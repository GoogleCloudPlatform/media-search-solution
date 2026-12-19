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

usage() {
  cat <<'EOF'
Usage: scripts/fetch_taxonomies.sh [OPTIONS] <output-dir>

Downloads external controlled vocabularies into <output-dir> (which MUST lie
outside this git repository) and writes a MANIFEST.txt with timestamps and
SHA-256 digests.

Default downloads (Tier 1):
  - IPTC Media Topics JSON-LD (CC BY 4.0)
  - IPTC Genre JSON-LD (CC BY 4.0)
  - EBU RoleCodeCS & IntendedAudienceCodeCS XML (CC BY-SA 3.0 XML header)

Options:
  --include-ebu-nc         Also fetch EBU ContentGenreCS XML (CC BY-NC-SA 3.0
                           embedded XML header; review before commercial use).
  --include-movielabs-omc  Shallow-clone movielabs/omc (Apache-2.0). Note that
                           the 11 OMC vocabulary CSV exports are fetched
                           separately from https://mc.movielabs.com/.
  --include-tier2          Also fetch Tier 2 IAB Tech Lab taxonomies (requires
                           --accept-tier2-license). Load only into the
                           ontology_restricted dataset; never commit to git.
  --accept-tier2-license   Confirm you have reviewed and accepted the upstream
                           Tier 2 license and IPR policy terms.
  --include-iab-develop    With --include-tier2, also shallow-clone the develop
                           branch (for draft Content Taxonomy 3.2).
  -h, --help               Show this help message.
EOF
}

INCLUDE_EBU_NC=false
INCLUDE_OMC=false
INCLUDE_TIER2=false
ACCEPT_TIER2=false
INCLUDE_IAB_DEVELOP=false
OUT_DIR=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --include-ebu-nc)
      INCLUDE_EBU_NC=true
      shift
      ;;
    --include-movielabs-omc)
      INCLUDE_OMC=true
      shift
      ;;
    --include-tier2)
      INCLUDE_TIER2=true
      shift
      ;;
    --accept-tier2-license)
      ACCEPT_TIER2=true
      shift
      ;;
    --include-iab-develop)
      INCLUDE_IAB_DEVELOP=true
      shift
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

if [[ "$INCLUDE_TIER2" == true && "$ACCEPT_TIER2" != true ]]; then
  echo "error: --include-tier2 requires --accept-tier2-license after reviewing upstream license and IPR terms." >&2
  exit 2
fi

if [[ "$INCLUDE_IAB_DEVELOP" == true && "$INCLUDE_TIER2" != true ]]; then
  echo "error: --include-iab-develop requires --include-tier2 --accept-tier2-license." >&2
  exit 2
fi

resolve_abs() {
  local target="$1"
  local suffix=""
  while [[ ! -d "$target" ]]; do
    local base parent
    base="$(basename "$target")"
    parent="$(dirname "$target")"
    if [[ "$parent" == "$target" ]]; then
      break
    fi
    suffix="/${base}${suffix}"
    target="$parent"
  done
  local root
  root="$(cd "$target" && pwd -P)"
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

mkdir -p "$ABS_OUT/tier1/iptc" "$ABS_OUT/tier1/ebu_cs"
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

echo "Fetching EBU Classification Schemes (CC BY-SA 3.0 XML headers)..."
EBU_RAW_BASE="https://raw.githubusercontent.com/ebu/ebu_cs/main/metadata/cs"
for xml_name in ebu_RoleCodeCS.xml ebu_IntendedAudienceCodeCS.xml; do
  curl -fsSL "$EBU_RAW_BASE/$xml_name" -o "$ABS_OUT/tier1/ebu_cs/$xml_name"
  record_file "tier1/ebu_cs/$xml_name"
done

if [[ "$INCLUDE_EBU_NC" == true ]]; then
  echo "WARNING: ebu_ContentGenreCS.xml carries a CC BY-NC-SA 3.0 XML header (non-commercial, share-alike)."
  curl -fsSL "$EBU_RAW_BASE/ebu_ContentGenreCS.xml" \
    -o "$ABS_OUT/tier1/ebu_cs/ebu_ContentGenreCS.xml"
  record_file "tier1/ebu_cs/ebu_ContentGenreCS.xml"
fi

if [[ "$INCLUDE_OMC" == true ]]; then
  echo "Cloning MovieLabs OMC repository (shallow)..."
  OMC_DIR="$ABS_OUT/tier1/movielabs_omc"
  rm -rf "$OMC_DIR"
  git clone --depth 1 https://github.com/movielabs/omc.git "$OMC_DIR"
  printf 'git  tier1/movielabs_omc  %s\n' "$(git -C "$OMC_DIR" rev-parse HEAD)" >>"$MANIFEST"
  echo "NOTE: Download the 11 OMC vocabulary CSV exports separately from https://mc.movielabs.com/ into $ABS_OUT/tier1/movielabs_omc_vocab/."
fi

if [[ "$INCLUDE_TIER2" == true ]]; then
  echo "WARNING: Tier 2 taxonomies are restricted. Load only into ontology_restricted with msctl -include-tier2."
  mkdir -p "$ABS_OUT/tier2"
  IAB_MAIN="$ABS_OUT/tier2/iab_main"
  rm -rf "$IAB_MAIN"
  git clone --depth 1 --branch main https://github.com/InteractiveAdvertisingBureau/Taxonomies.git "$IAB_MAIN"
  printf 'git  tier2/iab_main  %s\n' "$(git -C "$IAB_MAIN" rev-parse HEAD)" >>"$MANIFEST"
  while IFS= read -r -d '' tsv; do
    rel="${tsv#"$ABS_OUT/"}"
    record_file "$rel"
  done < <(find "$IAB_MAIN" -name '*.tsv' -print0 | sort -z)

  if [[ "$INCLUDE_IAB_DEVELOP" == true ]]; then
    IAB_DEV="$ABS_OUT/tier2/iab_develop"
    rm -rf "$IAB_DEV"
    git clone --depth 1 --branch develop https://github.com/InteractiveAdvertisingBureau/Taxonomies.git "$IAB_DEV"
    printf 'git  tier2/iab_develop  %s\n' "$(git -C "$IAB_DEV" rev-parse HEAD)" >>"$MANIFEST"
  fi
fi

echo ""
echo "Manifest written to $MANIFEST:"
cat "$MANIFEST"
