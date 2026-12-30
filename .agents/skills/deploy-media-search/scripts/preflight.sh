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
# preflight.sh: read-only preflight check for media-search-solution.
# Only inspects local files, tools, auth, APIs, and resource existence
# (describe / show / list only; zero mutations).
set -euo pipefail

usage() {
  cat <<'USAGE'
Usage:
  bash preflight.sh [all|config|gcp]
  bash preflight.sh -h|--help

Read-only preflight check for media-search-solution.

Modes:
  all     Run local config checks and Google Cloud API/resource checks (default)
  config  Offline only: local tools, terraform.tfvars, configured model roles
  gcp     Google Cloud checks only (auth, APIs, existing resources)

Environment overrides:
  PROJECT, REGION, SERVICE, HIRES, LOWRES, CONFIG_BUCKET
  TFVARS          Path to terraform.tfvars (default: build/terraform/terraform.tfvars)
  CONFIG_FILE     Path to .env.toml (default: configs/.env.toml)
  EXPECT_DEPLOYED Set to 1 to treat any missing cloud resource as [FAIL]
USAGE
}

if [[ $# -gt 1 ]]; then
  echo "ERROR: expected at most 1 argument, got $#" >&2
  usage >&2
  exit 2
fi

case "${1:-all}" in
  -h|--help)
    usage
    exit 0
    ;;
  all|config|gcp)
    MODE="${1:-all}"
    ;;
  *)
    echo "ERROR: unknown argument: $1" >&2
    usage >&2
    exit 2
    ;;
esac

ROOT="$(git -C "$(dirname "$0")" rev-parse --show-toplevel 2>/dev/null || pwd)"
TFVARS="${TFVARS:-$ROOT/build/terraform/terraform.tfvars}"
CONFIG_FILE="${CONFIG_FILE:-$ROOT/configs/.env.toml}"

errors=0
warnings=0
pass() { echo "[OK]   $*"; }
warn() { echo "[WARN] $*"; warnings=$((warnings + 1)); }
fail() { echo "[FAIL] $*" >&2; errors=$((errors + 1)); }

has_python3() {
  command -v python3 >/dev/null 2>&1
}

tf_output() {
  terraform -chdir="$ROOT/build/terraform" output -raw "$1" 2>/dev/null || true
}

tfvar_get() {
  local key="$1"
  [ -f "$TFVARS" ] || return 0
  has_python3 || return 0
  python3 -B - "$TFVARS" "$key" <<'EOF'
import re, sys
path, key = sys.argv[1], sys.argv[2]
pat = re.compile(rf'^\s*{re.escape(key)}\s*=\s*"((?:[^"\\]|\\.)*)"')
with open(path, encoding="utf-8") as fh:
    for raw in fh:
        m = pat.match(raw)
        if m:
            print(m.group(1))
            break
EOF
}

resolve_var() {
  local cur="$1" out_key="$2" var_key="$3" default="${4:-}"
  if [ -n "$cur" ]; then
    echo "$cur"
    return
  fi
  local val=""
  if [ -n "$var_key" ]; then
    val="$(tfvar_get "$var_key")"
  fi
  if [ -z "$val" ] && [ -n "$out_key" ] && [ -d "$ROOT/build/terraform/.terraform" ]; then
    val="$(tf_output "$out_key")"
  fi
  echo "${val:-$default}"
}

print_configured_models() {
  if [ ! -f "$CONFIG_FILE" ]; then
    warn "config file not found at $CONFIG_FILE (set CONFIG_FILE or check out configs/)"
    return
  fi
  if ! has_python3; then
    warn "skipping model inventory for $CONFIG_FILE because python3 is missing"
    return
  fi
  local out
  if out="$(python3 -B - "$CONFIG_FILE" 2>&1 <<'EOF'
import re, sys
path = sys.argv[1]
try:
    import tomllib
except ModuleNotFoundError:
    tomllib = None

if tomllib is not None:
    try:
        with open(path, "rb") as f:
            cfg = tomllib.load(f)
    except (OSError, tomllib.TOMLDecodeError) as exc:
        print(f"failed to parse TOML file {path}: {exc}")
        sys.exit(1)
else:
    cfg = {}
    section = []
    in_ml = False
    try:
        with open(path, encoding="utf-8") as fh:
            for raw in fh:
                line = raw.strip()
                if in_ml:
                    if '"""' in line:
                        in_ml = False
                    continue
                if not line or line.startswith("#"):
                    continue
                if line.count('"""') % 2 == 1:
                    in_ml = True
                    continue
                m = re.match(r"^\[([^\]]+)\]$", line)
                if m:
                    section = [p.strip().strip('"') for p in m.group(1).split(".")]
                    cur = cfg
                    for p in section:
                        cur = cur.setdefault(p, {})
                    continue
                m = re.match(r'^([A-Za-z0-9_-]+)\s*=\s*"([^"]*)"', line)
                if m and section:
                    cur = cfg
                    for p in section:
                        cur = cur.setdefault(p, {})
                    cur[m.group(1)] = m.group(2)
                m = re.match(r"^([A-Za-z0-9_-]+)\s*=\s*(true|false|\d+)$", line)
                if m and section:
                    cur = cfg
                    for p in section:
                        cur = cur.setdefault(p, {})
                    v = m.group(2)
                    cur[m.group(1)] = (v == "true") if v in ("true", "false") else int(v)
    except OSError as exc:
        print(f"failed to read TOML file {path}: {exc}")
        sys.exit(1)

tr = cfg.get("transcription") or {}
print(f"[INFO] Configured models in {path} (Vertex AI client location in pkg/cloud/state.go: global):")
print(f"       transcription (enabled={tr.get('enabled')}): {tr.get('model') or '<unset>'}")
for role, val in sorted((cfg.get("agent_models") or {}).items()):
    if isinstance(val, dict):
        print(f"       agent_models.{role}: {val.get('model') or '<unset>'}")
for role, val in sorted((cfg.get("embedding_models") or {}).items()):
    if isinstance(val, dict):
        dims = val.get("output_dimensionality")
        suffix = f" (output_dimensionality={dims})" if dims else ""
        print(f"       embedding_models.{role}: {val.get('model') or '<unset>'}{suffix}")
EOF
  )"; then
    printf '%s\n' "$out"
  else
    fail "$out"
  fi
}

run_config_checks() {
  echo "=== Local preflight ==="
  for bin in git gcloud terraform bq python3 curl; do
    if command -v "$bin" >/dev/null 2>&1; then
      pass "tool available: $bin"
    else
      fail "missing required tool: $bin"
    fi
  done
  if command -v ffprobe >/dev/null 2>&1; then
    pass "optional tool available: ffprobe"
  else
    warn "optional tool missing: ffprobe (needed only to inspect proxy dimensions)"
  fi

  if [ -f "$TFVARS" ]; then
    pass "found $TFVARS"
    if has_python3; then
      for key in project_id high_res_bucket low_res_bucket config_bucket; do
        val="$(tfvar_get "$key")"
        if [ -n "$val" ]; then
          pass "tfvar set: $key=$val"
        else
          warn "tfvar empty or missing: $key (in $TFVARS)"
        fi
      done
      reg="$(tfvar_get region)"
      echo "[INFO] tfvar region: ${reg:-us-central1 (default)}"
    else
      warn "skipping tfvar inspection for $TFVARS because python3 is missing"
    fi
  else
    warn "$TFVARS not found (run scripts/setup_terraform.sh or copy build/terraform/terraform.tfvars.example)"
  fi

  if [ -f "$ROOT/configs/.env.local.toml" ]; then
    pass "found generated configs/.env.local.toml"
  else
    echo "[INFO] configs/.env.local.toml not present yet (written by Terraform)"
  fi

  print_configured_models
}

run_gcp_checks() {
  echo "=== Google Cloud preflight ==="
  PROJECT="$(resolve_var "${PROJECT:-}" project_id project_id)"
  REGION="$(resolve_var "${REGION:-}" cloud_run_region region us-central1)"
  SERVICE="$(resolve_var "${SERVICE:-}" cloud_run_service_name "" media-search)"
  HIRES="$(resolve_var "${HIRES:-}" high_res_bucket high_res_bucket)"
  LOWRES="$(resolve_var "${LOWRES:-}" low_res_bucket low_res_bucket)"
  CONFIG_BUCKET="$(resolve_var "${CONFIG_BUCKET:-}" config_bucket config_bucket)"
  HIRES="${HIRES#gs://}"
  LOWRES="${LOWRES#gs://}"
  CONFIG_BUCKET="${CONFIG_BUCKET#gs://}"

  if [ -z "$PROJECT" ]; then
    PROJECT="$(gcloud config get-value project 2>/dev/null || true)"
  fi
  if [ -z "$PROJECT" ] || [ "$PROJECT" = "(unset)" ]; then
    fail "project_id not resolved (set PROJECT, build/terraform/terraform.tfvars, or gcloud config)"
    return
  fi
  pass "target project: $PROJECT (region: $REGION; service: $SERVICE; BigQuery dataset location: US; Vertex AI: global)"

  local acct
  acct="$(gcloud auth list --filter=status:ACTIVE --format='value(account)' 2>/dev/null | head -n 1 || true)"
  if [ -n "$acct" ]; then
    pass "active gcloud account: $acct"
  else
    fail "no active gcloud account (run gcloud auth login)"
  fi

  if gcloud auth application-default print-access-token --quiet >/dev/null 2>&1; then
    pass "Application Default Credentials available"
  else
    warn "Application Default Credentials not set (run gcloud auth application-default login)"
  fi

  local enabled
  if ! enabled="$(gcloud services list --enabled --project="$PROJECT" --format='value(config.name)' 2>/dev/null)"; then
    fail "could not list enabled APIs for $PROJECT (check permissions or auth)"
    return
  fi

  # 11 APIs checked from scripts/setup_terraform.sh plus bigquery/logging/monitoring/cloudtrace.
  local required_apis=(
    aiplatform.googleapis.com
    artifactregistry.googleapis.com
    bigquery.googleapis.com
    cloudbuild.googleapis.com
    cloudresourcemanager.googleapis.com
    eventarc.googleapis.com
    iam.googleapis.com
    iap.googleapis.com
    pubsub.googleapis.com
    run.googleapis.com
    storage.googleapis.com
    workflows.googleapis.com
  )
  for api in "${required_apis[@]}"; do
    if printf '%s\n' "$enabled" | grep -qx "$api"; then
      pass "API active: $api"
    else
      fail "API not active: $api"
    fi
  done

  for api in logging.googleapis.com monitoring.googleapis.com cloudtrace.googleapis.com; do
    if printf '%s\n' "$enabled" | grep -qx "$api"; then
      pass "telemetry API active: $api"
    else
      warn "telemetry API not active: $api"
    fi
  done

  # Read-only existence checks for core resources.
  # Before the first rollout (0 resources exist and EXPECT_DEPLOYED != 1),
  # missing items are reported as [WARN]; once resources exist (or with
  # EXPECT_DEPLOYED=1), missing items are reported as [FAIL].
  local present=()
  local missing=()

  for pair in "high_res_bucket:$HIRES" "low_res_bucket:$LOWRES" "config_bucket:$CONFIG_BUCKET"; do
    local label="${pair%%:*}"
    local bkt="${pair#*:}"
    [ -n "$bkt" ] || continue
    if gcloud storage buckets describe "gs://$bkt" --project="$PROJECT" --format='value(location)' >/dev/null 2>&1; then
      present+=("$label gs://$bkt")
    else
      missing+=("$label gs://$bkt")
    fi
  done

  if bq show --format=none "${PROJECT}:media_ds" >/dev/null 2>&1; then
    present+=("BigQuery dataset ${PROJECT}:media_ds")
  else
    missing+=("BigQuery dataset ${PROJECT}:media_ds")
  fi

  for wf in proxy-generation-workflow analyze-workflow; do
    if gcloud workflows describe "$wf" --location="$REGION" --project="$PROJECT" --format='value(name)' >/dev/null 2>&1; then
      present+=("Cloud Workflow $wf")
    else
      missing+=("Cloud Workflow $wf")
    fi
  done

  for trig in proxy-workflow-trigger analyze-workflow-trigger; do
    if gcloud eventarc triggers describe "$trig" --location="$REGION" --project="$PROJECT" --format='value(name)' >/dev/null 2>&1; then
      present+=("Eventarc trigger $trig")
    else
      missing+=("Eventarc trigger $trig")
    fi
  done

  for job in generate-proxy-job media-analysis-job; do
    if gcloud run jobs describe "$job" --region="$REGION" --project="$PROJECT" --format='value(metadata.name)' >/dev/null 2>&1; then
      present+=("Cloud Run job $job")
    else
      missing+=("Cloud Run job $job")
    fi
  done

  if gcloud run services describe "$SERVICE" --region="$REGION" --project="$PROJECT" --format='value(status.url)' >/dev/null 2>&1; then
    present+=("Cloud Run service $SERVICE")
  else
    missing+=("Cloud Run service $SERVICE")
  fi

  if gcloud artifacts repositories describe media-search-repo --location="$REGION" --project="$PROJECT" --format='value(name)' >/dev/null 2>&1; then
    present+=("Artifact Registry media-search-repo")
  else
    missing+=("Artifact Registry media-search-repo")
  fi

  if [[ ${#present[@]} -gt 0 ]]; then
    for item in "${present[@]}"; do
      pass "exists: $item"
    done
  fi

  if [[ ${#missing[@]} -gt 0 ]]; then
    if [[ "${EXPECT_DEPLOYED:-0}" = "1" || ${#present[@]} -gt 0 ]]; then
      for item in "${missing[@]}"; do
        fail "missing resource: $item"
      done
    else
      for item in "${missing[@]}"; do
        warn "not provisioned yet: $item"
      done
    fi
  fi
}

case "$MODE" in
  all)
    run_config_checks
    run_gcp_checks
    ;;
  config)
    run_config_checks
    ;;
  gcp)
    run_gcp_checks
    ;;
esac

echo "preflight summary: $errors error(s), $warnings warning(s)"
[ "$errors" -eq 0 ]
