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
# list_models.sh: read-only offline inventory of every model configured in
# configs/.env.toml (plus optional override), hard-coded model/location literals
# in the repository, and PRICES coverage in evaluate-pipeline-quality.
set -euo pipefail

usage() {
  cat <<'USAGE'
Usage:
  bash list_models.sh [--repo DIR] [--config PATH] [--override PATH]

Read-only offline inventory of configured model roles, hard-coded model and
Vertex AI location literals in the repository, and score_round.py PRICES
coverage.

Options:
  --repo DIR       Repository root (defaults to git top-level or current dir)
  --config PATH    Base TOML config path (defaults to <repo>/configs/.env.toml)
  --override PATH  Optional overlay TOML config path (e.g. .env.local.toml)
  -h, --help       Show this help text
USAGE
}

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel 2>/dev/null || pwd)"
CONFIG=""
OVERRIDE=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --repo|--config|--override)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: $1 requires a value" >&2
        usage >&2
        exit 2
      fi
      case "$1" in
        --repo) REPO="$2" ;;
        --config) CONFIG="$2" ;;
        --override) OVERRIDE="$2" ;;
      esac
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "ERROR: unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

CONFIG="${CONFIG:-$REPO/configs/.env.toml}"

python3 -B - "$REPO" "$CONFIG" "$OVERRIDE" <<'EOF'
import ast
import os
import pathlib
import re
import sys

try:
    import tomllib
except ModuleNotFoundError:
    print("ERROR: Python 3.11+ is required (stdlib tomllib not found).", file=sys.stderr)
    sys.exit(2)

repo = pathlib.Path(sys.argv[1]).resolve()
config_path = pathlib.Path(sys.argv[2])
override_path = pathlib.Path(sys.argv[3]) if sys.argv[3] else None

if not config_path.is_file():
    print(f"ERROR: config file not found: {config_path}", file=sys.stderr)
    sys.exit(1)


def deep_merge(dst, src):
    for k, v in src.items():
        if isinstance(v, dict) and isinstance(dst.get(k), dict):
            deep_merge(dst[k], v)
        else:
            dst[k] = v


def load_toml_file(path):
    try:
        return tomllib.loads(path.read_text(encoding="utf-8"))
    except (OSError, tomllib.TOMLDecodeError) as exc:
        print(f"ERROR: failed to parse TOML file {path}: {exc}", file=sys.stderr)
        sys.exit(1)


def strip_go_comments(src):
    """Remove // and /* */ comments while preserving string/raw-string literals."""
    out = []
    i, n = 0, len(src)
    while i < n:
        c = src[i]
        if c == "/" and i + 1 < n and src[i + 1] == "/":
            i += 2
            while i < n and src[i] != "\n":
                i += 1
        elif c == "/" and i + 1 < n and src[i + 1] == "*":
            i += 2
            while i + 1 < n and not (src[i] == "*" and src[i + 1] == "/"):
                if src[i] == "\n":
                    out.append("\n")
                i += 1
            i += 2
        elif c == "`":
            out.append(c)
            i += 1
            while i < n:
                out.append(src[i])
                if src[i] == "`":
                    i += 1
                    break
                i += 1
        elif c in ('"', "'"):
            q = c
            out.append(c)
            i += 1
            while i < n:
                out.append(src[i])
                if src[i] == "\\" and i + 1 < n:
                    out.append(src[i + 1])
                    i += 2
                    continue
                if src[i] == q:
                    i += 1
                    break
                i += 1
        else:
            out.append(c)
            i += 1
    return "".join(out)


cfg = load_toml_file(config_path)
if override_path:
    if override_path.is_file():
        deep_merge(cfg, load_toml_file(override_path))
    else:
        print(f"WARN: override file not found (skipping): {override_path}")

# Read non-test Go source under analyze/, web/, pkg/ (comments stripped) to
# detect active role references without false positives from // comments.
go_sources = {}
for top in ("analyze", "web", "pkg"):
    base = repo / top
    if not base.is_dir():
        continue
    for p in base.rglob("*.go"):
        if p.name.endswith("_test.go"):
            continue
        try:
            raw_text = p.read_text(encoding="utf-8", errors="replace")
            go_sources[str(p.relative_to(repo))] = strip_go_comments(raw_text)
        except OSError:
            pass


def role_callers(role_key):
    needle = f'"{role_key}"'
    return sorted(rel for rel, txt in go_sources.items() if needle in txt)


print(f"=== Configured model roles ({config_path}) ===")
configured_models = set()

tr = cfg.get("transcription") or {}
tr_model = tr.get("model", "")
if tr_model:
    configured_models.add(tr_model)
tr_callers = sorted(rel for rel, txt in go_sources.items() if ".Transcription" in txt or "transcriptionDefaults" in txt)
print(
    f"  [transcription]                     model={tr_model or '(empty -> Go default)'}  "
    f"enabled={tr.get('enabled')}  max_chunk_seconds={tr.get('max_chunk_seconds')}  "
    f"callers={', '.join(tr_callers) if tr_callers else 'none'}"
)

for role, tbl in sorted((cfg.get("agent_models") or {}).items()):
    if not isinstance(tbl, dict):
        continue
    m = tbl.get("model", "")
    if m:
        configured_models.add(m)
    callers = role_callers(role)
    status = ", ".join(callers) if callers else "UNUSED in runtime Go"
    print(
        f"  [agent_models.{role:14}]      model={m or '(empty)'}  "
        f"temp={tbl.get('temperature')}  max_tokens={tbl.get('max_tokens')}  "
        f"callers={status}"
    )

for role, tbl in sorted((cfg.get("embedding_models") or {}).items()):
    if not isinstance(tbl, dict):
        continue
    m = tbl.get("model", "")
    if m:
        configured_models.add(m)
    callers = role_callers(role)
    status = ", ".join(callers) if callers else "UNUSED in runtime Go"
    dims = tbl.get("output_dimensionality", "(default)")
    print(
        f"  [embedding_models.{role:13}]   model={m or '(empty)'}  "
        f"dims={dims}  callers={status}"
    )

# Scan repository for hard-coded model literals and Vertex AI location pins.
MODEL_RE = re.compile(
    r"(?:gemini-[0-9]|text-embedding|multimodalembedding|embedding-[0-9]|text-bison|chirp|imagen-|veo-)",
    re.IGNORECASE,
)
LOC_RE = re.compile(r'Location:\s*"[^"]+"|"location"\s*,\s*"[^"]+"')

SKIP_DIRS = {".git", "third_party", "node_modules", "__pycache__", ".terraform", ".aspect"}
SKIP_FILES = {"go.sum", "pnpm-lock.yaml", "package-lock.json"}
SELF_REL = ".agents/skills/manage-models/scripts/list_models.sh"

buckets = {
    "runtime_code": [],
    "tests": [],
    "skills_and_scripts": [],
    "config_and_docs": [],
    "comments": [],
}
locations = []

for root, dirs, files in os.walk(repo):
    dirs[:] = sorted(d for d in dirs if d not in SKIP_DIRS)
    for fname in sorted(files):
        if fname in SKIP_FILES:
            continue
        p = pathlib.Path(root) / fname
        rel = str(p.relative_to(repo))
        if rel == SELF_REL:
            continue
        try:
            raw = p.read_bytes()
        except OSError:
            continue
        if b"\x00" in raw[:8192]:
            continue
        text = raw.decode("utf-8", errors="replace")
        for lineno, line in enumerate(text.splitlines(), 1):
            stripped = line.strip()
            if p.suffix == ".go" and LOC_RE.search(line):
                locations.append(f"  {rel}:{lineno}: {stripped}")
            if not MODEL_RE.search(line):
                continue
            entry = f"  {rel}:{lineno}: {stripped}"
            if rel.startswith("configs/") or p.suffix == ".md":
                buckets["config_and_docs"].append(entry)
            elif (
                p.name.endswith("_test.go")
                or rel.startswith("test/")
                or (p.suffix == ".py" and (p.name.startswith("test_") or p.name.endswith("_test.py")))
            ):
                buckets["tests"].append(entry)
            elif rel.startswith(".agents/"):
                buckets["skills_and_scripts"].append(entry)
            elif stripped.startswith("//") or stripped.startswith("#"):
                buckets["comments"].append(entry)
            else:
                buckets["runtime_code"].append(entry)

print("\n=== Hard-coded model literals (runtime code) ===")
print("\n".join(buckets["runtime_code"]) if buckets["runtime_code"] else "  (none)")

print("\n=== Hard-coded model literals (tests) ===")
print("\n".join(buckets["tests"]) if buckets["tests"] else "  (none)")

print("\n=== Hard-coded model literals (skills / scripts) ===")
print("\n".join(buckets["skills_and_scripts"]) if buckets["skills_and_scripts"] else "  (none)")

print("\n=== Hard-coded model literals (comments) ===")
print("\n".join(buckets["comments"]) if buckets["comments"] else "  (none)")

print("\n=== Hard-coded model literals (config / docs) ===")
print(f"  {len(buckets['config_and_docs'])} line(s) across configs/ and *.md (not expanded)")

print("\n=== Hard-coded Vertex AI Location literals in Go ===")
print("\n".join(locations) if locations else "  (none)")

# Check evaluate-pipeline-quality score_round.py PRICES coverage.
scorer = repo / ".agents/skills/evaluate-pipeline-quality/scripts/score_round.py"
print("\n=== score_round.py PRICES coverage ===")
if scorer.is_file():
    try:
        tree = ast.parse(scorer.read_text(encoding="utf-8"), filename=str(scorer))
    except (OSError, SyntaxError) as exc:
        print(f"ERROR: failed to parse {scorer}: {exc}", file=sys.stderr)
        sys.exit(1)
    prices = None
    for node in tree.body:
        if isinstance(node, ast.Assign):
            for t in node.targets:
                if isinstance(t, ast.Name) and t.id == "PRICES":
                    try:
                        prices = ast.literal_eval(node.value)
                    except (ValueError, SyntaxError):
                        prices = None
    if isinstance(prices, dict):
        missing = sorted(configured_models - set(prices))
        extra = sorted(set(prices) - configured_models)
        print(f"  PRICES entries: {len(prices)}")
        for m in sorted(prices):
            tag = "active" if m in configured_models else "not in .env.toml"
            print(f"    {m}: {prices[m]} ({tag})")
        if missing:
            print(f"  WARN: configured model(s) missing from PRICES: {', '.join(missing)}")
        if extra:
            print(f"  INFO: PRICES key(s) not currently in .env.toml: {', '.join(extra)}")
    else:
        print("  WARN: could not parse PRICES dict in score_round.py")
else:
    print("  (score_round.py not found in this checkout)")
EOF
