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
# lint_config.sh: validate configs/.env.toml (and an optional override file such
# as configs/.env.local.toml) offline before uploading to the config bucket.
set -euo pipefail

usage() {
  cat <<'USAGE'
Usage:
  bash lint_config.sh [--config-go PATH] [configs/.env.toml] [configs/.env.local.toml]

Offline linter for media-search TOML configuration. Derives expected Go field
types from pkg/cloud/config.go, validates TOML types and semantic bounds,
checks [content_type] / [prompt_templates] / [agent_models."creative-flash"]
integrity, and pre-checks Go text/template syntax.

Options:
  --config-go PATH  Path to pkg/cloud/config.go (defaults to <repo>/pkg/cloud/config.go)
  -h, --help        Show this help text
USAGE
}

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(git -C "$SCRIPT_DIR" rev-parse --show-toplevel 2>/dev/null || (cd -- "$SCRIPT_DIR/../../../.." && pwd))"
CONFIG_GO="${CONFIG_GO:-$REPO/pkg/cloud/config.go}"
POSITIONAL=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --config-go)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: --config-go requires a value" >&2
        usage >&2
        exit 2
      fi
      CONFIG_GO="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    -*)
      echo "ERROR: unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
    *)
      POSITIONAL+=("$1")
      shift
      ;;
  esac
done

if [[ ${#POSITIONAL[@]} -gt 2 ]]; then
  echo "ERROR: expected at most 2 positional arguments, got ${#POSITIONAL[@]}" >&2
  usage >&2
  exit 2
fi

BASE="${POSITIONAL[0]:-configs/.env.toml}"
OVERRIDE="${POSITIONAL[1]:-}"

python3 -B - "$BASE" "$OVERRIDE" "$CONFIG_GO" <<'EOF'
import math
import pathlib
import re
import sys

try:
    import tomllib
except ModuleNotFoundError:
    print("ERROR: Python 3.11+ is required (stdlib tomllib not found).", file=sys.stderr)
    sys.exit(2)

errors = []
warnings = []


def err(msg):
    errors.append(msg)
    print(f"ERROR: {msg}")


def warn(msg):
    warnings.append(msg)
    print(f"WARN:  {msg}")


def deep_merge(dst, src):
    for k, v in src.items():
        if isinstance(v, dict) and isinstance(dst.get(k), dict):
            deep_merge(dst[k], v)
        else:
            dst[k] = v


def load_toml(path_str, required=True):
    p = pathlib.Path(path_str)
    if not p.is_file():
        if required:
            err(f"config file not found: {path_str}")
        return {}
    try:
        return tomllib.loads(p.read_text(encoding="utf-8"))
    except (OSError, tomllib.TOMLDecodeError) as exc:
        err(f"TOML parse error in {path_str}: {exc}")
        return {}


GO_TYPE_MAP = {
    "int": "int",
    "int32": "int",
    "int64": "int",
    "float32": "number",
    "float64": "number",
    "bool": "bool",
    "string": "str",
    "[]string": "list[str]",
}

TARGET_STRUCTS = (
    "Transcription",
    "Segmentation",
    "ContentType",
    "PromptTemplates",
    "Category",
)


def parse_go_config_schema(config_go_path):
    """Parse target Go structs and toml tags from pkg/cloud/config.go."""
    p = pathlib.Path(config_go_path)
    if not p.is_file():
        raise ValueError(f"Go schema file not found: {config_go_path}")
    src = p.read_text(encoding="utf-8")
    structs = {}
    cur = None
    depth = 0
    struct_re = re.compile(r"^\s*type\s+([A-Za-z_][A-Za-z0-9_]*)\s+struct\s*\{")
    field_re = re.compile(r'^\s*[A-Za-z_][A-Za-z0-9_]*\s+(\[\][A-Za-z0-9_]+|[A-Za-z0-9_]+)\s+`[^`]*\btoml:"([^",]+)')

    for raw_line in src.splitlines():
        if cur is None:
            m = struct_re.match(raw_line)
            if m and m.group(1) in TARGET_STRUCTS:
                cur = m.group(1)
                structs[cur] = {}
                depth = raw_line.count("{") - raw_line.count("}")
                if depth <= 0:
                    cur = None
            continue

        code_part = raw_line.split("//", 1)[0]
        if depth == 1:
            fm = field_re.match(raw_line)
            if fm:
                go_type, tag = fm.group(1), fm.group(2)
                if go_type not in GO_TYPE_MAP:
                    raise ValueError(f"unsupported Go type {go_type!r} for {cur}.{tag} in {config_go_path}")
                structs[cur][tag] = GO_TYPE_MAP[go_type]
        depth += code_part.count("{") - code_part.count("}")
        if depth <= 0:
            cur = None

    missing = [name for name in TARGET_STRUCTS if not structs.get(name)]
    if missing:
        raise ValueError(
            f"failed to parse required struct(s) {', '.join(missing)} from {config_go_path}"
        )
    return structs


def describe_value_type(v):
    if isinstance(v, bool):
        return "bool"
    if isinstance(v, int):
        return "int"
    if isinstance(v, float):
        return "float"
    if isinstance(v, str):
        return "str"
    if isinstance(v, list):
        elem_types = sorted({describe_value_type(x) for x in v})
        return f"list[{', '.join(elem_types)}]" if elem_types else "list"
    return type(v).__name__


def value_matches_expected(v, expected):
    if expected == "int":
        return isinstance(v, int) and not isinstance(v, bool)
    if expected == "number":
        return isinstance(v, (int, float)) and not isinstance(v, bool)
    if expected == "bool":
        return isinstance(v, bool)
    if expected == "str":
        return isinstance(v, str)
    if expected == "list[str]":
        return isinstance(v, list) and all(isinstance(x, str) for x in v)
    return False


def validate_table_types(section_label, tbl, field_types):
    if not isinstance(tbl, dict):
        err(f"{section_label} must be a TOML table, got {describe_value_type(tbl)} (would fail to decode at startup)")
        return False
    for key in sorted(tbl):
        if key not in field_types:
            continue
        expected = field_types[key]
        val = tbl[key]
        if not value_matches_expected(val, expected):
            err(
                f"{section_label}.{key} has type {describe_value_type(val)}, expected {expected} "
                "(would fail to decode at startup)"
            )
    return True


base_path, override_path, config_go_path = sys.argv[1], sys.argv[2], sys.argv[3]

try:
    schema = parse_go_config_schema(config_go_path)
except (OSError, ValueError) as exc:
    err(f"schema load failed: {exc}")
    print(f"lint complete: {len(errors)} error(s), {len(warnings)} warning(s)")
    sys.exit(1)

cfg = load_toml(base_path, required=True)
if override_path:
    if pathlib.Path(override_path).is_file():
        deep_merge(cfg, load_toml(override_path, required=True))
    else:
        warn(f"override file not found (skipping): {override_path}")

if errors and not cfg:
    print(f"lint complete: {len(errors)} error(s), {len(warnings)} warning(s)")
    sys.exit(1)

# 1. Storage bucket key spelling (pkg/cloud/config.go uses high_res_/low_res_).
storage = cfg.get("storage") or {}
if isinstance(storage, dict):
    for bad, good in (
        ("hires_input_bucket", "high_res_input_bucket"),
        ("lowres_output_bucket", "low_res_output_bucket"),
    ):
        if storage.get(bad):
            warn(f"[storage].{bad} is set, but pkg/cloud/config.go reads [storage].{good}")

# 2. Required creative-flash agent model for content-type detection.
agent_models = cfg.get("agent_models")
if not isinstance(agent_models, dict) or not isinstance(agent_models.get("creative-flash"), dict):
    err(
        '[agent_models."creative-flash"] is missing '
        "(content_type_step.go dereferences AgentModels[\"creative-flash\"] and would panic)"
    )
else:
    cf_sys = agent_models["creative-flash"].get("system_instructions")
    if not isinstance(cf_sys, str) or not cf_sys.strip():
        err(
            '[agent_models."creative-flash"].system_instructions must be non-empty '
            "(content_type_step.go dereferences SystemInstruction.Parts[0].Text and would panic)"
        )

# 3. Content types, prompt templates, and categories.
raw_ct = cfg.get("content_type")
ct = raw_ct if isinstance(raw_ct, dict) else {}
if raw_ct is not None:
    validate_table_types("[content_type]", raw_ct, schema["ContentType"])

raw_types = ct.get("types")
default_type = ct.get("default_type", "")
templates = cfg.get("prompt_templates") if isinstance(cfg.get("prompt_templates"), dict) else {}
categories = cfg.get("categories") if isinstance(cfg.get("categories"), dict) else {}

types = []
if not isinstance(raw_types, list) or not raw_types:
    err("[content_type].types must be a non-empty list of non-empty strings")
else:
    for idx, entry in enumerate(raw_types):
        if not isinstance(entry, str) or not entry.strip():
            err(
                f"[content_type].types[{idx}] must be a non-empty string "
                "(empty entries match every response in strings.Contains)"
            )
        else:
            types.append(entry)

if not isinstance(default_type, str) or not default_type.strip():
    err("[content_type].default_type must be a non-empty string")
elif types and default_type not in types:
    err(f"[content_type].default_type {default_type!r} is not listed in [content_type].types ({types})")

# Check substring shadowing (content_type_step.go uses strings.Contains in slice order).
lowered = [t.lower() for t in types]
for i, shorter in enumerate(lowered):
    for j in range(i + 1, len(lowered)):
        if shorter and shorter in lowered[j] and shorter != lowered[j]:
            warn(
                f"[content_type].types order: {types[i]!r} is a substring of later {types[j]!r}; "
                "content_type_step.go matches via strings.Contains in list order"
            )

VAR_INNER_RE = re.compile(r"^\.([A-Za-z0-9_]+)$")
BLOCK_OPENERS = {"if", "range", "with", "define", "block"}
ELSE_PARENTS = {"if", "range", "with"}


def strip_trim_markers(raw_inner):
    inner = raw_inner
    if inner == "-":
        return ""
    if len(inner) >= 2 and inner[0] == "-" and inner[1].isspace():
        inner = inner[1:]
    if len(inner) >= 2 and inner[-1] == "-" and inner[-2].isspace():
        inner = inner[:-1]
    return inner.strip()


def check_template(label, text, allowed_vars, recommended_vars=()):
    if not isinstance(text, str) or not text.strip():
        err(f"{label} is empty")
        return

    found = set()
    block_stack = []
    pos = 0
    n = len(text)
    had_syntax_error = False

    while pos < n:
        next_open = text.find("{{", pos)
        next_close = text.find("}}", pos)

        if next_close != -1 and (next_open == -1 or next_close < next_open):
            err(f"{label} has '}}}}' before a matching '{{{{'")
            had_syntax_error = True
            break
        if next_open == -1:
            break

        close_pos = text.find("}}", next_open + 2)
        nested_open = text.find("{{", next_open + 2)
        if close_pos == -1:
            err(f"{label} has an unclosed '{{{{' template delimiter")
            had_syntax_error = True
            break
        if nested_open != -1 and nested_open < close_pos:
            err(f"{label} has a nested '{{{{' inside an unclosed template action")
            had_syntax_error = True
            break

        raw_action = text[next_open : close_pos + 2]
        inner = strip_trim_markers(text[next_open + 2 : close_pos])
        pos = close_pos + 2

        if not inner:
            err(f"{label} has an empty template action {raw_action!r}")
            had_syntax_error = True
            continue

        if inner.startswith("/*") and inner.endswith("*/"):
            continue

        vm = VAR_INNER_RE.fullmatch(inner)
        if vm:
            name = vm.group(1)
            found.add(name)
            if name not in allowed_vars:
                err(
                    f"{label} references unknown template variable '{{{{ .{name} }}}}' "
                    f"(allowed: {sorted(allowed_vars)})"
                )
            continue

        kw = inner.split(None, 1)[0]
        if kw in BLOCK_OPENERS:
            block_stack.append(kw)
            warn(f"{label} uses a non-variable template action {raw_action!r}; verify Go text/template syntax")
        elif kw == "else":
            if not block_stack or block_stack[-1] not in ELSE_PARENTS:
                err(f"{label} has {raw_action!r} without a matching open if/range/with block")
                had_syntax_error = True
            else:
                warn(f"{label} uses a non-variable template action {raw_action!r}; verify Go text/template syntax")
        elif kw == "end":
            if not block_stack:
                err(f"{label} has {raw_action!r} without a matching opening block")
                had_syntax_error = True
            else:
                block_stack.pop()
        else:
            warn(f"{label} uses a non-variable template action {raw_action!r}; verify Go text/template syntax")

    if not had_syntax_error and block_stack:
        err(f"{label} has unclosed template block(s): {', '.join(block_stack)} (missing '{{{{ end }}}}')")
        had_syntax_error = True

    if not had_syntax_error:
        for rec in recommended_vars:
            if rec not in found:
                warn(f"{label} omits '{{{{ .{rec} }}}}'")


if isinstance(ct.get("prompt_template", ""), str):
    check_template(
        "[content_type].prompt_template",
        ct.get("prompt_template", ""),
        allowed_vars={"CONTENT_TYPES"},
        recommended_vars=("CONTENT_TYPES",),
    )

SUMMARY_VARS = {"CATEGORIES", "EXAMPLE_JSON", "VIDEO_LENGTH", "VIDEO_END_TIMESTAMP"}
SEGMENT_VARS = {"SEQUENCE", "SUMMARY_DOCUMENT", "TIME_START", "TIME_END", "EXAMPLE_JSON"}

required_profiles = sorted(set(types) | ({default_type} if isinstance(default_type, str) and default_type.strip() else set()))
for t in required_profiles:
    tbl = templates.get(t)
    if not isinstance(tbl, dict):
        err(f"missing [prompt_templates.{t}] table (runtime GetTemplateBy({t!r}) returns nil and panics)")
        continue
    validate_table_types(f"[prompt_templates.{t}]", tbl, schema["PromptTemplates"])
    sys_inst = tbl.get("system_instructions", "")
    if isinstance(sys_inst, str) and not sys_inst.strip():
        warn(f"[prompt_templates.{t}].system_instructions is empty")
    if isinstance(tbl.get("summary", ""), str):
        check_template(
            f"[prompt_templates.{t}].summary",
            tbl.get("summary", ""),
            allowed_vars=SUMMARY_VARS,
            recommended_vars=("VIDEO_LENGTH", "EXAMPLE_JSON"),
        )
    if isinstance(tbl.get("segment", ""), str):
        check_template(
            f"[prompt_templates.{t}].segment",
            tbl.get("segment", ""),
            allowed_vars=SEGMENT_VARS,
            recommended_vars=("TIME_START", "TIME_END", "EXAMPLE_JSON"),
        )

for t in sorted(templates):
    if t not in types and t != default_type:
        validate_table_types(f"[prompt_templates.{t}]", templates[t], schema["PromptTemplates"])
        warn(f"[prompt_templates.{t}] is defined but not listed in [content_type].types")

for cat_key in sorted(categories):
    cat_val = categories[cat_key]
    if not validate_table_types(f"[categories.{cat_key}]", cat_val, schema["Category"]):
        continue
    if isinstance(cat_val.get("definition", ""), str) and not cat_val.get("definition", "").strip():
        warn(f"[categories.{cat_key}].definition is empty")
    for unused in ("system_instructions", "summary", "segment"):
        val = cat_val.get(unused, "")
        if isinstance(val, str) and val.strip():
            warn(f"[categories.{cat_key}].{unused} is set, but Go code ignores it (use [prompt_templates.*])")

# 4. Transcription settings.
raw_tr = cfg.get("transcription")
if raw_tr is not None and validate_table_types("[transcription]", raw_tr, schema["Transcription"]):
    max_chunk = raw_tr.get("max_chunk_seconds", 840)
    overlap = raw_tr.get("overlap_seconds", 15)
    conc = raw_tr.get("max_concurrent_chunks", 1)
    if value_matches_expected(max_chunk, "int"):
        if max_chunk <= 0:
            warn("[transcription].max_chunk_seconds <= 0; Go falls back to 840")
        elif max_chunk > 900:
            err(f"[transcription].max_chunk_seconds={max_chunk} exceeds the 900 s (15 min) word-timestamp request cap")
        elif max_chunk > 840:
            warn(f"[transcription].max_chunk_seconds={max_chunk} is above the recommended 840 s headroom (cap is 900 s)")
    if value_matches_expected(overlap, "int") and value_matches_expected(max_chunk, "int") and max_chunk > 0:
        if overlap < 0 or overlap >= max_chunk:
            warn(f"[transcription].overlap_seconds={overlap} is outside [0, {max_chunk}); Go falls back to 15")
    if value_matches_expected(conc, "int"):
        if conc <= 0:
            warn("[transcription].max_concurrent_chunks <= 0; Go falls back to 1")
        elif conc > 1:
            warn(f"[transcription].max_concurrent_chunks={conc} increases HTTP 429 risk (recommended: 1)")

# 5. Segmentation settings.
raw_seg = cfg.get("segmentation")
if raw_seg is not None and validate_table_types("[segmentation]", raw_seg, schema["Segmentation"]):
    mode = raw_seg.get("mode", "")
    if isinstance(mode, str) and mode not in ("windowed", "chunked"):
        warn(f"[segmentation].mode={mode!r} is not 'windowed' or 'chunked'; Go runs legacy chunked mode")
    win = raw_seg.get("window_seconds", 300)
    ov = raw_seg.get("overlap_seconds", 60)
    if value_matches_expected(win, "int") and win <= 0:
        warn("[segmentation].window_seconds <= 0; Go falls back to 300")
    if value_matches_expected(ov, "int") and value_matches_expected(win, "int") and win > 0 and (ov <= 0 or ov >= win):
        warn(f"[segmentation].overlap_seconds={ov} is outside (0, {win}); Go falls back to 60")
    noise = raw_seg.get("silence_noise_db", -35)
    if value_matches_expected(noise, "int") and noise >= 0:
        warn(f"[segmentation].silence_noise_db={noise} is >= 0; Go silently falls back to -35")
    st = raw_seg.get("scene_threshold", "0.3")
    if isinstance(st, str):
        try:
            v = float(st)
        except ValueError:
            err(f"[segmentation].scene_threshold={st!r} is not a valid float")
        else:
            if not math.isfinite(v):
                err(f"[segmentation].scene_threshold={st!r} must be a finite float")
            elif not (0.0 < v < 1.0):
                warn(f"[segmentation].scene_threshold={st!r} is outside (0, 1)")
    for key, fallback in (
        ("snap_window_ms", 1500),
        ("seam_merge_ms", 4000),
        ("min_segment_ms", 2000),
        ("silence_min_ms", 300),
    ):
        val = raw_seg.get(key)
        if val is not None and value_matches_expected(val, "int") and val <= 0:
            warn(f"[segmentation].{key}={val} <= 0; Go falls back to {fallback}")

# 6. Summary.
print(f"lint complete: {len(errors)} error(s), {len(warnings)} warning(s)")
sys.exit(1 if errors else 0)
EOF
