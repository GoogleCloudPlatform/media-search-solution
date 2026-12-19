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

Files are matched by corpus id, so rounds with different suffixes line up. The baseline may cover more files than the
new round (a release round as the baseline of a pr round): checks and the inside-speech share are then compared on the
files both rounds have, and cost per media minute only when both rounds have the same files.
A regression is: a check that passed on those files in the baseline and doesn't now; a file whose transcript was
complete and isn't; more segment integrity errors; more boundaries inside speech; a failed or slower-than-1.5x job; or
a cost per media minute more than 20% higher.
"""
import argparse
import json


def g(v, *path, default=None):
  for p in path:
    if not isinstance(v, dict) or p not in v:
      return default
    v = v[p]
  return v


def main():
  ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
  ap.add_argument("baseline")
  ap.add_argument("new")
  ap.add_argument("--out")
  a = ap.parse_args()
  A, B = json.load(open(a.baseline)), json.load(open(a.new))
  fa = {v["id"]: (f, v) for f, v in A["files"].items()}
  fb = {v["id"]: (f, v) for f, v in B["files"].items()}
  regressions, rows = [], []

  same_files = set(fa) == set(fb)
  id_a = {f: v["id"] for f, v in A["files"].items()}

  def status(res):  # the rule score_round.py uses
    return "no data" if not res or any(x["result"] is None for x in res) else ("pass" if all(x["result"] for x in res) else "fail")

  ca = {c["check"]: c for c in A["checks"]}
  checks = []
  for c in B["checks"]:
    base = ca.get(c["check"])
    # The baseline's status on the files this round has, so a smaller set isn't compared with a bigger one.
    was = status([x for x in base["files"] if id_a.get(x["file"]) in fb]) if base else None
    checks.append({"check": c["check"], "baseline": was, "baseline_all_files": base["status"] if base else None,
                   "new": c["status"]})
    if was == "pass" and c["status"] != "pass":
      regressions.append(f"check '{c['check']}': pass -> {c['status']}")

  for cid in sorted(fb, key=lambda k: -(fb[k][1].get("duration_s") or 0)):
    f_new, y = fb[cid]
    x = fa.get(cid, (None, {}))[1]
    ins = lambda v: len(g(v, "segments", "inside_own_utterance", default=None) or []) if g(v, "segments") else None
    row = {"id": cid, "file": f_new,
           "minutes": (g(x, "run", "minutes"), g(y, "run", "minutes")),
           "retried": (g(x, "run", "retried"), g(y, "run", "retried")),
           "transcript": ((g(x, "transcript", "status"), g(x, "transcript", "coverage")), (g(y, "transcript", "status"), g(y, "transcript", "coverage"))),
           "words": (g(x, "transcript", "words"), g(y, "transcript", "words")),
           "unchecked_s": (g(x, "transcript", "unchecked_s"), g(y, "transcript", "unchecked_s")),
           "segments": (g(x, "segments", "count"), g(y, "segments", "count")),
           "gaps_or_overlaps": (g(x, "segments", "gaps_or_overlaps"), g(y, "segments", "gaps_or_overlaps")),
           "inside_speech": (f"{ins(x)}/{g(x, 'segments', 'boundaries')}", f"{ins(y)}/{g(y, 'segments', 'boundaries')}"),
           "cut_share": (g(x, "segments", "cut_share"), g(y, "segments", "cut_share")),
           "category": (g(x, "category_detected"), g(y, "category_detected"))}
    rows.append(row)
    if g(x, "transcript", "status") == "ok" and g(y, "transcript", "status") not in ("ok", None):
      regressions.append(f"{cid}: transcript ok -> {g(y, 'transcript', 'status')}")
    if (g(y, "segments", "gaps_or_overlaps") or 0) > (g(x, "segments", "gaps_or_overlaps") or 0):
      regressions.append(f"{cid}: segment gaps or overlaps {row['gaps_or_overlaps']}")
    if ins(x) is not None and ins(y) is not None and ins(y) > ins(x) and ins(y) > 0.10 * (g(y, "segments", "boundaries") or 0):
      regressions.append(f"{cid}: boundaries inside speech {row['inside_speech'][0]} -> {row['inside_speech'][1]} (over 10%)")
    if g(x, "run", "succeeded") == 1 and g(y, "run", "succeeded") != 1:
      regressions.append(f"{cid}: job succeeded -> {g(y, 'run', 'succeeded')}")
    mx, my = row["minutes"]
    if mx and my and my > 1.5 * mx and my - mx > 2:
      regressions.append(f"{cid}: job time {mx} -> {my} min")

  cx, cy = g(A, "cost", "per_media_minute"), g(B, "cost", "per_media_minute")
  # Cost is a round-wide total, so it is only comparable when both rounds have the same files.
  if same_files and cx and cy and cy > 1.2 * cx:
    regressions.append(f"cost per media minute {cx} -> {cy}")

  def share(files):  # boundaries inside an utterance over all boundaries, round-wide
    n = sum(len(g(v, "segments", "inside_own_utterance", default=None) or []) for v in files.values())
    d = sum(g(v, "segments", "boundaries", default=0) or 0 for v in files.values())
    return round(n / d, 3) if d else None
  sx, sy = share({f: v for f, v in A["files"].items() if v["id"] in fb}), share(B["files"])
  if sx is not None and sy is not None and sy > sx + 0.02:
    regressions.append(f"round-wide share of boundaries inside speech {sx} -> {sy}")
  out = {"baseline": A.get("suffix"), "new": B.get("suffix"), "same_files": same_files,
         "files_only_in_baseline": sorted(set(fa) - set(fb)), "checks": checks, "files": rows,
         "inside_speech_share": {"baseline": sx, "new": sy},
         "cost": {"baseline": A.get("cost"), "new": B.get("cost")}, "regressions": regressions}
  path = a.out or f"compare_{str(A.get('suffix', 'a')).lstrip('_')}_vs_{str(B.get('suffix', 'b')).lstrip('_')}.json"
  json.dump(out, open(path, "w"), indent=1)
  if not same_files:
    print(f"baseline has {len(fa)} files, this round {len(fb)}: checks and inside-speech share compared on the "
          f"{len(set(fa) & set(fb))} files both have")
  for c in checks:
    mark = "  " if c["baseline"] == c["new"] else "->"
    print(f"{mark} {c['check']}: {c['baseline']} -> {c['new']}")
  print(f"cost per media minute: {cx} -> {cy}" + ("" if same_files else " (different files, not compared)"))
  print(f"share of boundaries inside speech: {sx} -> {sy}")
  print(f"{len(regressions)} regressions" + (":" if regressions else ""))
  for r in regressions:
    print("  -", r)
  print("wrote", path)


if __name__ == "__main__":
  main()
