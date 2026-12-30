#!/usr/bin/env python3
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
"""Compare two rounds scored by score_round.py: checks, per-file deltas and cost, with regressions flagged.

  python3 compare_rounds.py results_baseline.json results_new.json [--out compare_baseline_vs_new.json]

Files are matched by corpus id, so rounds with different suffixes line up. When the two rounds cover different
subsets of the same corpus (for example a release baseline vs a pr round), checks and the inside-speech share are
compared strictly on the files present in both rounds; cost per media minute is compared only when both rounds have
the exact same files.
A regression is: a check that passed on the shared files in the baseline and doesn't now; a file whose transcript was
complete and isn't (including missing/failed); new segment integrity errors or a lost BigQuery row; a higher rate of
fallback boundaries inside speech above 10% (falling back to inside_own_utterance when comparing against an older
results.json without inside_speech_fallback); a failed or slower-than-1.5x job; or cost per media minute more than 20%
higher. Transition boundaries inside speech (inside_speech_transition) are reported as informational and never flagged
as a regression.
"""
import argparse
import json
import sys


def g(v, *path, default=None):
  for p in path:
    if not isinstance(v, dict) or p not in v:
      return default
    v = v[p]
  return v


def check_status(res):  # the rule score_round.py uses
  return "no data" if not res or any(x["result"] is None for x in res) else ("pass" if all(x["result"] for x in res) else "fail")


def transcript_status(v):
  return g(v, "transcript", "status") or g(v, "bq_transcript", "status")


# Maps renamed check names to their pre-PR-1b names in older baselines.
# Valid because before PR 1b there were no fade/dissolve snaps (transition_share == cut_share)
# and no transition-inside-speech split (every inside-speech boundary was a fallback boundary).
CHECK_ALIASES = {
    "Fallback boundaries inside speech, 10% or fewer": ("Boundaries inside speech, 10% or fewer",),
    "Boundaries snap to shot transitions (many-shot clips)": ("Boundaries snap to cuts (many-shot clips)",),
}


def find_baseline_check(ca, name):
  if name in ca:
    return ca[name]
  for alias in CHECK_ALIASES.get(name, ()):
    if alias in ca:
      return ca[alias]
  return None


def inside_count(v, field="inside_own_utterance"):
  val = g(v, "segments", field, default=None)
  return len(val) if isinstance(val, list) else None


def fmt_ratio(v, boundaries, field):
  c = inside_count(v, field)
  return f"{c}/{boundaries}" if c is not None else None


def has_segment_field(files, field):
  return any(isinstance(g(v, "segments"), dict) and field in v["segments"] for v in files.values())


def integrity_issues(v):
  s = g(v, "segments")
  if not isinstance(s, dict):
    return None
  issues = s.get("gaps_or_overlaps") or 0
  if s.get("ms_times") is False:
    issues += 1
  if s.get("first_start_ms") not in (0, None):
    issues += 1
  if s.get("last_end_minus_duration_ms") not in (0, None):
    issues += 1
  return issues


def inside_speech_share(files, field="inside_own_utterance"):
  """Round-wide share of matching boundaries inside an utterance, counting only files with speech utterances."""
  n = d = 0
  for v in files.values():
    c = inside_count(v, field)
    if c is None:
      continue
    n += c
    d += g(v, "segments", "boundaries", default=0) or 0
  return round(n / d, 3) if d else None


def compare_rounds(A, B):
  fa = {v["id"]: (f, v) for f, v in A["files"].items()}
  fb = {v["id"]: (f, v) for f, v in B["files"].items()}
  common = set(fa) & set(fb)
  same_files = set(fa) == set(fb)
  id_a = {f: v["id"] for f, v in A["files"].items()}
  id_b = {f: v["id"] for f, v in B["files"].items()}

  regressions, warnings, rows = [], [], []
  if A.get("manifest") and B.get("manifest") and A["manifest"] != B["manifest"]:
    warnings.append(f"different manifests: baseline {A['manifest']} vs new {B['manifest']} (rounds should share one corpus version)")
  only_new = sorted(set(fb) - set(fa))
  if only_new:
    warnings.append(f"{len(only_new)} file(s) only in new round ({', '.join(only_new[:5])}); excluded from baseline check/share diff")

  ca = {c["check"]: c for c in A["checks"]}
  checks = []
  for c in B["checks"]:
    base = find_baseline_check(ca, c["check"])
    was = check_status([x for x in base["files"] if id_a.get(x["file"]) in common]) if base else None
    now = check_status([x for x in c["files"] if id_b.get(x["file"]) in common]) if not same_files else c["status"]
    checks.append({
        "check": c["check"], "baseline": was, "baseline_all_files": base["status"] if base else None,
        "new": now, "new_all_files": c["status"],
    })
    if was == "pass" and now != "pass":
      regressions.append(f"check '{c['check']}': pass -> {now}")

  a_common = {f: v for f, v in A["files"].items() if v["id"] in common}
  b_common = {f: v for f, v in B["files"].items() if v["id"] in common}
  a_has_fb = has_segment_field(a_common, "inside_speech_fallback")
  b_has_fb = has_segment_field(b_common, "inside_speech_fallback")
  use_fallback = a_has_fb and b_has_fb
  gate_field = "inside_speech_fallback" if use_fallback else "inside_own_utterance"
  gate_label = "fallback boundaries inside speech" if use_fallback else "boundaries inside speech"

  for cid in sorted(fb, key=lambda k: -(fb[k][1].get("duration_s") or 0)):
    f_new, y = fb[cid]
    x = fa.get(cid, (None, {}))[1]
    bx, by = g(x, "segments", "boundaries"), g(y, "segments", "boundaries")
    tx, ty = transcript_status(x), transcript_status(y)
    row = {
        "id": cid, "file": f_new,
        "minutes": (g(x, "run", "minutes"), g(y, "run", "minutes")),
        "retried": (g(x, "run", "retried"), g(y, "run", "retried")),
        "transcript": ((tx, g(x, "transcript", "coverage")), (ty, g(y, "transcript", "coverage"))),
        "words": (g(x, "transcript", "words"), g(y, "transcript", "words")),
        "unchecked_s": (g(x, "transcript", "unchecked_s"), g(y, "transcript", "unchecked_s")),
        "segments": (g(x, "segments", "count"), g(y, "segments", "count")),
        "gaps_or_overlaps": (g(x, "segments", "gaps_or_overlaps"), g(y, "segments", "gaps_or_overlaps")),
        "inside_speech": (fmt_ratio(x, bx, "inside_own_utterance"), fmt_ratio(y, by, "inside_own_utterance")),
        "inside_speech_fallback": (fmt_ratio(x, bx, "inside_speech_fallback"), fmt_ratio(y, by, "inside_speech_fallback")),
        "inside_speech_transition": (fmt_ratio(x, bx, "inside_speech_transition"), fmt_ratio(y, by, "inside_speech_transition")),
        "cut_share": (g(x, "segments", "cut_share"), g(y, "segments", "cut_share")),
        "transition_share": (g(x, "segments", "transition_share"), g(y, "segments", "transition_share")),
        "category": (g(x, "category_detected"), g(y, "category_detected")),
    }
    rows.append(row)
    if cid not in fa:
      continue
    if tx == "ok" and ty != "ok":
      regressions.append(f"{cid}: transcript ok -> {ty}")
    err_x, err_y = integrity_issues(x), integrity_issues(y)
    if err_x is not None and err_y is None:
      regressions.append(f"{cid}: segments present -> missing (no BigQuery row)")
    elif err_x is not None and err_y is not None and err_y > err_x:
      regressions.append(f"{cid}: segment integrity issues {err_x} -> {err_y} (gaps/overlaps {row['gaps_or_overlaps']})")
    gx, gy = inside_count(x, gate_field), inside_count(y, gate_field)
    if gx is not None and gy is not None and bx and by and gy * bx > gx * by and gy * 10 > by:
      regressions.append(f"{cid}: {gate_label} {gx}/{bx} ({gx / bx:.1%}) -> {gy}/{by} ({gy / by:.1%}) (over 10%)")
    if g(x, "run", "succeeded") == 1 and g(y, "run", "succeeded") != 1:
      regressions.append(f"{cid}: job succeeded -> {g(y, 'run', 'succeeded')}")
    mx, my = row["minutes"]
    if mx and my and my > 1.5 * mx and my - mx > 2:
      regressions.append(f"{cid}: job time {mx} -> {my} min")

  cost_a, cost_b = A.get("cost") or {}, B.get("cost") or {}
  cx, cy = cost_a.get("per_media_minute"), cost_b.get("per_media_minute")
  for label, c in (("baseline", cost_a), ("new", cost_b)):
    if c.get("error"):
      warnings.append(f"{label} cost lookup failed: {c['error']}")
    if c.get("unpriced_models"):
      warnings.append(f"{label} cost is partial (unpriced models: {', '.join(c['unpriced_models'])})")
  if same_files and not cost_a.get("error") and not cost_b.get("error") and cx and cy and cy > 1.2 * cx:
    regressions.append(f"cost per media minute {cx} -> {cy}")

  sx = inside_speech_share(a_common, gate_field)
  sy = inside_speech_share(b_common, gate_field)
  tx = inside_speech_share(a_common, "inside_speech_transition") if has_segment_field(a_common, "inside_speech_transition") else None
  ty = inside_speech_share(b_common, "inside_speech_transition") if has_segment_field(b_common, "inside_speech_transition") else None
  if sx is not None and sy is not None and round(sy - sx, 6) > 0.02:
    regressions.append(f"round-wide share of {gate_label} {sx} -> {sy}")

  out = {
      "baseline": A.get("suffix"), "new": B.get("suffix"), "same_files": same_files,
      "files_only_in_baseline": sorted(set(fa) - set(fb)),
      "files_only_in_new": only_new,
      "warnings": warnings,
      "checks": checks, "files": rows,
      "inside_speech_share": {"baseline": sx, "new": sy, "metric": gate_field},
      "inside_speech_transition_share": {"baseline": tx, "new": ty},
      "cost": {"baseline": A.get("cost"), "new": B.get("cost")},
      "regressions": regressions,
  }
  return out


def main():
  ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
  ap.add_argument("baseline")
  ap.add_argument("new")
  ap.add_argument("--out")
  a = ap.parse_args()
  with open(a.baseline, encoding="utf-8") as fh:
    A = json.load(fh)
  with open(a.new, encoding="utf-8") as fh:
    B = json.load(fh)

  out = compare_rounds(A, B)
  path = a.out or f"compare_{str(A.get('suffix', 'a')).lstrip('_')}_vs_{str(B.get('suffix', 'b')).lstrip('_')}.json"
  with open(path, "w", encoding="utf-8") as fh:
    json.dump(out, fh, indent=1)

  for w in out["warnings"]:
    print(f"WARNING: {w}", file=sys.stderr)
  if not out["same_files"]:
    shared = len({v["id"] for v in A["files"].values()} & {v["id"] for v in B["files"].values()})
    print(f"baseline has {len(A['files'])} files, this round {len(B['files'])}: checks and inside-speech share "
          f"compared on the {shared} files both have")
  for c in out["checks"]:
    mark = "  " if c["baseline"] == c["new"] else "->"
    print(f"{mark} {c['check']}: {c['baseline']} -> {c['new']}")
  cx = g(out, "cost", "baseline", "per_media_minute")
  cy = g(out, "cost", "new", "per_media_minute")
  cost_note = "" if out["same_files"] else " (different files, not compared)"
  if g(out, "cost", "baseline", "partial_estimate") or g(out, "cost", "new", "partial_estimate"):
    cost_note += " (partial estimate: unpriced models excluded)"
  print(f"cost per media minute: {cx} -> {cy}{cost_note}")
  sx = out["inside_speech_share"]["baseline"]
  sy = out["inside_speech_share"]["new"]
  if out["inside_speech_share"].get("metric") == "inside_speech_fallback":
    print(f"share of fallback boundaries inside speech: {sx} -> {sy}")
  else:
    print(f"share of boundaries inside speech (using inside_own_utterance; fallback split missing in one or both rounds): {sx} -> {sy}")
  tx = out["inside_speech_transition_share"]["baseline"]
  ty = out["inside_speech_transition_share"]["new"]
  print(f"share of transition boundaries inside speech (informational): {tx} -> {ty}")
  print(f"{len(out['regressions'])} regressions" + (":" if out["regressions"] else ""))
  for r in out["regressions"]:
    print("  -", r)
  print("wrote", path)


if __name__ == "__main__":
  main()
