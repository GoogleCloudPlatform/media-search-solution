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
#
# Usage:
#   bash lint_config.sh [configs/.env.toml] [configs/.env.local.toml]
set -euo pipefail

BASE="${1:-configs/.env.toml}"
OVERRIDE="${2:-}"

python3 -B - "$BASE" "$OVERRIDE" <<'EOF'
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
    except tomllib.TOMLDecodeError as exc:
        err(f"TOML parse error in {path_str}: {exc}")
        return {}


base_path, override_path = sys.argv[1], sys.argv[2]
cfg = load_toml(base_path, required=True)
if override_path:
    if pathlib.Path(override_path).is_file():
        deep_merge(cfg, load_toml(override_path, required=True))
    else:
        warn(f"override file not found (skipping): {override_path}")

if errors and not cfg:
    sys.exit(1)

# 1. Storage bucket key spelling (pkg/cloud/config.go uses high_res_/low_res_).
storage = cfg.get("storage") or {}
for bad, good in (
    ("hires_input_bucket", "high_res_input_bucket"),
    ("lowres_output_bucket", "low_res_output_bucket"),
):
    if storage.get(bad):
        warn(f"[storage].{bad} is set, but pkg/cloud/config.go reads [storage].{good}")

# 2. Content types and prompt templates.
ct = cfg.get("content_type") or {}
types = ct.get("types")
default_type = ct.get("default_type", "")
templates = cfg.get("prompt_templates") or {}
categories = cfg.get("categories") or {}

if not isinstance(types, list) or not types:
    err("[content_type].types must be a non-empty list")
    types = []

if not default_type:
    err("[content_type].default_type must be set")
elif default_type not in types:
    err(f"[content_type].default_type {default_type!r} is not listed in [content_type].types ({types})")

# Check substring shadowing (content_type_step.go uses strings.Contains in slice order).
lowered = [str(t).lower() for t in types]
for i, shorter in enumerate(lowered):
    for j in range(i + 1, len(lowered)):
        if shorter and shorter in lowered[j] and shorter != lowered[j]:
            warn(
                f"[content_type].types order: {types[i]!r} is a substring of later {types[j]!r}; "
                "content_type_step.go matches via strings.Contains in list order"
            )

VAR_RE = re.compile(r"\{\{\s*\.([A-Za-z0-9_]+)\s*\}\}")
ACTION_RE = re.compile(r"\{\{.*?\}\}", re.DOTALL)


def check_template(label, text, allowed_vars, recommended_vars=()):
    if not isinstance(text, str) or not text.strip():
        err(f"{label} is empty")
        return
    if text.count("{{") != text.count("}}"):
        err(f"{label} has unbalanced '{{{{' / '}}}}' template delimiters")
        return
    found = set()
    for m in ACTION_RE.finditer(text):
        vm = VAR_RE.fullmatch(m.group(0))
        if vm:
            name = vm.group(1)
            found.add(name)
            if name not in allowed_vars:
                err(f"{label} references unknown template variable '{{{{ .{name} }}}}' (allowed: {sorted(allowed_vars)})")
        else:
            warn(f"{label} uses a non-variable template action {m.group(0)!r}; verify Go text/template syntax")
    for rec in recommended_vars:
        if rec not in found:
            warn(f"{label} omits '{{{{ .{rec} }}}}'")


check_template(
    "[content_type].prompt_template",
    ct.get("prompt_template", ""),
    allowed_vars={"CONTENT_TYPES"},
    recommended_vars=("CONTENT_TYPES",),
)

SUMMARY_VARS = {"CATEGORIES", "EXAMPLE_JSON", "VIDEO_LENGTH", "VIDEO_END_TIMESTAMP"}
SEGMENT_VARS = {"SEQUENCE", "SUMMARY_DOCUMENT", "TIME_START", "TIME_END", "EXAMPLE_JSON"}

for t in set(types) | ({default_type} if default_type else set()):
    tbl = templates.get(t)
    if not isinstance(tbl, dict):
        err(f"missing [prompt_templates.{t}] table (runtime GetTemplateBy({t!r}) returns nil and panics)")
        continue
    if not str(tbl.get("system_instructions", "")).strip():
        warn(f"[prompt_templates.{t}].system_instructions is empty")
    check_template(
        f"[prompt_templates.{t}].summary",
        tbl.get("summary", ""),
        allowed_vars=SUMMARY_VARS,
        recommended_vars=("VIDEO_LENGTH", "EXAMPLE_JSON"),
    )
    check_template(
        f"[prompt_templates.{t}].segment",
        tbl.get("segment", ""),
        allowed_vars=SEGMENT_VARS,
        recommended_vars=("TIME_START", "TIME_END", "EXAMPLE_JSON"),
    )

for t in sorted(templates):
    if t not in types and t != default_type:
        warn(f"[prompt_templates.{t}] is defined but not listed in [content_type].types")

for cat_key, cat_val in sorted(categories.items()):
    if isinstance(cat_val, dict):
        if not str(cat_val.get("definition", "")).strip():
            warn(f"[categories.{cat_key}].definition is empty")
        for unused in ("system_instructions", "summary", "segment"):
            if str(cat_val.get(unused, "")).strip():
                warn(f"[categories.{cat_key}].{unused} is set, but Go code ignores it (use [prompt_templates.*])")

# 3. Transcription settings.
tr = cfg.get("transcription") or {}
if tr:
    max_chunk = tr.get("max_chunk_seconds", 840)
    overlap = tr.get("overlap_seconds", 15)
    conc = tr.get("max_concurrent_chunks", 1)
    if not isinstance(max_chunk, int) or isinstance(max_chunk, bool):
        err(f"[transcription].max_chunk_seconds must be an integer, got {max_chunk!r}")
    elif max_chunk <= 0:
        warn("[transcription].max_chunk_seconds <= 0; Go falls back to 840")
    elif max_chunk > 900:
        err(f"[transcription].max_chunk_seconds={max_chunk} exceeds the 900 s (15 min) word-timestamp request cap")
    elif max_chunk > 840:
        warn(f"[transcription].max_chunk_seconds={max_chunk} is above the recommended 840 s headroom (cap is 900 s)")
    if isinstance(overlap, int) and not isinstance(overlap, bool) and isinstance(max_chunk, int) and max_chunk > 0:
        if overlap < 0 or overlap >= max_chunk:
            warn(f"[transcription].overlap_seconds={overlap} is outside [0, {max_chunk}); Go falls back to 15")
    if isinstance(conc, int) and not isinstance(conc, bool):
        if conc <= 0:
            warn("[transcription].max_concurrent_chunks <= 0; Go falls back to 1")
        elif conc > 1:
            warn(f"[transcription].max_concurrent_chunks={conc} increases HTTP 429 risk (recommended: 1)")

# 4. Segmentation settings.
seg = cfg.get("segmentation") or {}
if seg:
    mode = seg.get("mode", "")
    if mode not in ("windowed", "chunked"):
        warn(f"[segmentation].mode={mode!r} is not 'windowed' or 'chunked'; Go runs legacy chunked mode")
    win = seg.get("window_seconds", 300)
    ov = seg.get("overlap_seconds", 60)
    if isinstance(win, int) and win <= 0:
        warn("[segmentation].window_seconds <= 0; Go falls back to 300")
    if isinstance(ov, int) and isinstance(win, int) and win > 0 and (ov <= 0 or ov >= win):
        warn(f"[segmentation].overlap_seconds={ov} is outside (0, {win}); Go falls back to 60")
    noise = seg.get("silence_noise_db", -35)
    if isinstance(noise, (int, float)) and not isinstance(noise, bool) and noise >= 0:
        warn(f"[segmentation].silence_noise_db={noise} is >= 0; Go silently falls back to -35")
    st = seg.get("scene_threshold", "0.3")
    if not isinstance(st, str):
        err(f"[segmentation].scene_threshold must be a quoted string in TOML (pkg/cloud/config.go), got {type(st).__name__}")
    else:
        try:
            v = float(st)
            if not (0.0 < v < 1.0):
                warn(f"[segmentation].scene_threshold={st!r} is outside (0, 1)")
        except ValueError:
            err(f"[segmentation].scene_threshold={st!r} is not a valid float")
    for key, fallback in (("snap_window_ms", 1500), ("seam_merge_ms", 4000), ("min_segment_ms", 2000), ("silence_min_ms", 300)):
        val = seg.get(key)
        if val is not None and isinstance(val, int) and val <= 0:
            warn(f"[segmentation].{key}={val} <= 0; Go falls back to {fallback}")

# 5. Summary.
print(f"lint complete: {len(errors)} error(s), {len(warnings)} warning(s)")
sys.exit(1 if errors else 0)
EOF
