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
"""Score one regression round of the pipeline on the open reference corpus.

Reads only what the pipeline stored and what Google Cloud recorded:
  - the corpus manifest (default test/corpus/open_corpus_v2.csv; pass --manifest test/corpus/open_corpus_v1.csv for a
    v1 round): expected category, duration, frame rate, audio, hard cases
  - BigQuery `<dataset>.media` rows whose media_url ends with <suffix>.mp4: category, frame rate, transcript, segments
  - transcripts at gs://<low-res bucket>/_derived/transcripts/<file>.json
  - step metadata on the low-res objects (media probe, content type)
  - analysis job executions (matched to files by INPUT_FILE) and job log lines (429s, failed re-requests, exits)
  - Vertex AI token counts from Cloud Monitoring over the round's window, priced with PRICES
A check that can't be evaluated is reported as "no data", never as a pass.

  python3 score_round.py --suffix __pr51 --since 2026-12-16T22:14:00Z [--set pr | --round-tsv round_pr51.tsv]
"""
import argparse
import collections
import csv
import json
import os
import re
import statistics
import subprocess
import urllib.parse
import urllib.request
from datetime import datetime

# USD per million input and output tokens at list price. Update from the Vertex AI pricing page before quoting costs.
PRICES = {"gemini-3.5-transcribe": (2.0, 12.0), "gemini-3.8-flash": (0.75, 3.75), "gemini-embedding-2": (0.20, 0.0)}
LOG_FILTER = ('resource.type="cloud_run_job" AND resource.labels.job_name="{job}" AND timestamp>="{since}" '
              'AND (textPayload:"Transcription request" OR textPayload:"Re-request" OR textPayload:"saving it as missing" '
              'OR textPayload:"error executing step" OR textPayload:"Container called exit(1)")')


def sh(args, check=True):
  return subprocess.run(args, check=check, capture_output=True, text=True).stdout


def ts(t):
  return datetime.fromisoformat(t.replace("Z", "+00:00")) if t else None


def tf_output(root, name):
  try:
    return sh(["terraform", f"-chdir={root}/build/terraform", "output", "-raw", name]).strip()
  except (subprocess.CalledProcessError, FileNotFoundError):
    return ""


def bq_rows(a):
  q = ("SELECT media_url, category, length_in_seconds, frame_rate, transcript_status, transcript_coverage, "
       f"TO_JSON_STRING(segments) AS segs FROM `{a.project}.{a.dataset}.media` WHERE ENDS_WITH(media_url, '{a.suffix}.mp4')")
  labels = [x for lab in os.environ.get("BQ_LABELS", "").split(",") if lab for x in ("--label", lab)]
  out = sh(["bq", "query", f"--project_id={a.project}", "--use_legacy_sql=false", "--format=json", "--max_rows=1000", *labels, q])
  return {r["media_url"].rsplit("/", 1)[-1]: r for r in json.loads(out or "[]")}


def fetch_transcripts(a, work):
  os.makedirs(work, exist_ok=True)
  sh(["gcloud", "storage", "cp", f"gs://{a.lowres}/_derived/transcripts/*{a.suffix}.mp4.json", work + "/",
      f"--project={a.project}", "--no-user-output-enabled"], check=False)


def step_meta(a, f):
  out = sh(["gcloud", "storage", "objects", "describe", f"gs://{a.lowres}/{f}", "--format=json"], check=False)
  try:
    o = json.loads(out)
  except ValueError:
    return {}
  md = o.get("metadata") or o.get("custom_fields") or {}

  def step(k):
    try:
      v = json.loads(md[k]).get("output", "")
    except (KeyError, ValueError, TypeError, AttributeError):
      return None
    try:
      return json.loads(v)
    except (ValueError, TypeError):
      return v

  return {"probe": step("ims_media_probe") or {}, "content_type": step("ims_content_type")}


def executions(a):
  rows = json.loads(sh(["gcloud", "run", "jobs", "executions", "list", f"--job={a.job}", f"--region={a.region}",
                        f"--project={a.project}", "--limit=500", "--format=json"]) or "[]")
  out = {}
  for e in rows:
    env = {kv.get("name"): kv.get("value") for c in (e.get("spec", {}).get("template", {}).get("spec", {}).get("containers") or [])
           for kv in c.get("env") or []}
    f = (env.get("INPUT_FILE") or "").rsplit("/", 1)[-1]
    st = e.get("status", {})
    if f.endswith(f"{a.suffix}.mp4"):
      out[f] = {"name": e["metadata"]["name"], "start": st.get("startTime"), "end": st.get("completionTime"),
                "running": st.get("runningCount", 0), "succeeded": st.get("succeededCount", 0),
                "failed": st.get("failedCount", 0), "retried": st.get("retriedCount", 0)}
  return out


def log_counts(a):
  out = sh(["gcloud", "logging", "read", LOG_FILTER.format(job=a.job, since=a.since), f"--project={a.project}",
            "--limit=20000", "--order=asc", "--format=json"])
  per = collections.defaultdict(collections.Counter)
  for e in json.loads(out or "[]"):
    ex = e.get("labels", {}).get("run.googleapis.com/execution_name", "?")
    t = e.get("textPayload", "")
    low = t.lower()
    if "re-request" in low and "fail" in low:
      per[ex]["rerequest_failed"] += 1
    elif "Transcription request" in t and "failed" in t:
      m = re.search(r"Error (\d{3})", t)
      per[ex]["transcribe_fail_" + (m.group(1) if m else "other")] += 1
    elif "saving it as missing" in t:
      per[ex]["chunk_missing"] += 1
    elif "exit(1)" in t:
      per[ex]["exits"] += 1
  return per


def token_counts(a, start, end):
  """Vertex AI token counts by model and type (input, output), summed over [start, end], from Cloud Monitoring."""
  token = sh(["gcloud", "auth", "print-access-token"]).strip()
  secs = max(60, int((ts(end) - ts(start)).total_seconds()))
  params = [("filter", 'metric.type="aiplatform.googleapis.com/publisher/online_serving/token_count"'),
            ("interval.startTime", start), ("interval.endTime", end), ("aggregation.alignmentPeriod", f"{secs}s"),
            ("aggregation.perSeriesAligner", "ALIGN_SUM"), ("aggregation.crossSeriesReducer", "REDUCE_SUM"),
            ("aggregation.groupByFields", "resource.labels.model_user_id"), ("aggregation.groupByFields", "metric.labels.type")]
  url = f"https://monitoring.googleapis.com/v3/projects/{a.project}/timeSeries?" + urllib.parse.urlencode(params)
  req = urllib.request.Request(url, headers={"Authorization": f"Bearer {token}", "x-goog-user-project": a.project})
  with urllib.request.urlopen(req, timeout=60) as r:
    j = json.load(r)
  tok = collections.defaultdict(dict)
  for s in j.get("timeSeries", []):
    lab = {**s.get("resource", {}).get("labels", {}), **s.get("metric", {}).get("labels", {})}
    tot = sum(int(p["value"].get("int64Value", 0)) or float(p["value"].get("doubleValue", 0)) for p in s.get("points", []))
    tok[lab.get("model_user_id")][lab.get("type")] = tot
  return tok


def inside(bounds_ms, utts, margin_ms=10):
  return [b for b in bounds_ms if any(u["start_ms"] + margin_ms < b < u["end_ms"] - margin_ms for u in utts)]


def expected_files(a):
  man = list(csv.DictReader(open(a.manifest, newline="", encoding="utf-8")))
  if a.round_tsv:
    names = {r["file"] for r in csv.DictReader(open(a.round_tsv, newline="", encoding="utf-8"), delimiter="\t")}
    return [m for m in man if os.path.splitext(m["file"])[0] + a.suffix + ".mp4" in names]
  return [m for m in man if a.set in m["sets"].split(";")]


def main():
  root = subprocess.run(["git", "-C", os.path.dirname(os.path.abspath(__file__)), "rev-parse", "--show-toplevel"],
                        capture_output=True, text=True).stdout.strip() or "."
  ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
  ap.add_argument("--suffix", required=True, help="the round's object-name suffix, for example __pr51")
  ap.add_argument("--since", required=True, help="RFC 3339 UTC time of the round's first copy")
  ap.add_argument("--set", default="pr", choices=["smoke", "pr", "release"], help="corpus set, if --round-tsv isn't given")
  ap.add_argument("--round-tsv", help="round_<tag>.tsv written by run_round.sh copy (the files actually copied)")
  ap.add_argument("--manifest", default=os.path.join(root, "test/corpus/open_corpus_v2.csv"),
                  help="corpus manifest (default: v2); rounds of corpus v1 need test/corpus/open_corpus_v1.csv")
  ap.add_argument("--project", default=os.environ.get("PROJECT") or tf_output(root, "project_id"))
  ap.add_argument("--lowres", default=os.environ.get("LOWRES") or tf_output(root, "low_res_bucket"))
  ap.add_argument("--dataset", default="media_ds")
  ap.add_argument("--region", default=os.environ.get("REGION", "us-central1"))
  ap.add_argument("--job", default=os.environ.get("JOB", "media-analysis-job"))
  ap.add_argument("--out", help="results JSON (default results_<tag>.json)")
  a = ap.parse_args()
  a.lowres = a.lowres.removeprefix("gs://")
  tag = a.suffix.lstrip("_")
  for k in ("project", "lowres"):
    if not getattr(a, k):
      ap.error(f"--{k} is required (no Terraform output found)")
  work = f"round_{tag}"
  fetch_transcripts(a, work)
  rows, ex, logs = bq_rows(a), executions(a), log_counts(a)
  files = {}
  for m in expected_files(a):
    f = f"{os.path.splitext(m['file'])[0]}{a.suffix}.mp4"  # the proxy name, whatever the source's extension
    r = rows.get(f)
    tp = os.path.join(work, f"{f}.json")
    t = json.load(open(tp)) if os.path.exists(tp) else None
    mt = step_meta(a, f)
    e = ex.get(f, {})
    one = {"id": m["id"], "category_expected": m["category"], "duration_s": float(m["duration_s"]),
           "fps_manifest": m.get("fps", ""), "audio_manifest": m.get("audio", ""), "hard_cases": m.get("hard_cases", ""),
           "bq_row": bool(r)}
    one["run"] = {"execution": e.get("name"), "succeeded": e.get("succeeded"), "failed": e.get("failed"),
                  "running": e.get("running"), "retried": e.get("retried"),
                  "minutes": round((ts(e["end"]) - ts(e["start"])).total_seconds() / 60, 1) if e.get("end") and e.get("start") else None,
                  "end": e.get("end"), "logs": dict(logs.get(e.get("name"), {}))}
    one["probe"] = mt.get("probe")
    one["content_type_step"] = mt.get("content_type")
    if r:
      one["category_detected"] = r.get("category")
      one["frame_rate_stored"] = r.get("frame_rate")
      one["bq_transcript"] = {"status": r.get("transcript_status"), "coverage": r.get("transcript_coverage")}
    dur_ms = (mt.get("probe") or {}).get("duration_ms") or (t or {}).get("duration_ms")
    utts = (t or {}).get("utterances") or []
    if t:
      un = t.get("unchecked") or []
      one["transcript"] = {"status": t.get("status"), "coverage": t.get("coverage"), "words": len(t.get("words") or []),
                           "utterances": len(utts), "has_speech": t.get("has_speech"), "unchecked_spans": len(un),
                           "unchecked_s": round(sum((s["end_ms"] - s["start_ms"]) / 1000 for s in un), 1),
                           "gaps": t.get("gaps") or [], "guards": t.get("guards")}
    if r:
      segs = sorted(json.loads(r["segs"] or "[]"), key=lambda s: s.get("start_ms") or 0)
      starts = [s.get("start_ms") for s in segs]
      ends = [s.get("end_ms") for s in segs]
      durs = [(b - a_) / 1000 for a_, b in zip(starts, ends) if a_ is not None and b is not None]
      bounds = [x for x in starts[1:] if x is not None]
      src = collections.Counter(s.get("boundary_source") or "none" for s in segs[1:])
      ins = inside(bounds, utts) if utts else None
      one["segments"] = {
          "count": len(segs), "ms_times": bool(segs) and all(x is not None for x in starts + ends),
          "first_start_ms": starts[0] if starts else None,
          "gaps_or_overlaps": sum(1 for i in range(len(segs) - 1) if starts[i + 1] != ends[i]),
          "last_end_minus_duration_ms": (max(ends) - dur_ms) if (segs and dur_ms and all(x is not None for x in ends)) else None,
          "shortest_s": round(min(durs), 2) if durs else None, "median_s": round(statistics.median(durs), 1) if durs else None,
          "boundaries": len(bounds), "sources": dict(src),
          "cut_share": round(sum(v for k, v in src.items() if "cut" in k) / len(bounds), 3) if bounds else None,
          "inside_own_utterance": [round(b / 1000, 2) for b in ins] if ins is not None else None,
      }
    files[f] = one

  def check(name, sel, fn):
    res = []
    for f, one in files.items():
      if sel(one):
        ok, why = fn(one)
        res.append({"file": f, "result": ok, "why": why})
    status = "no data" if not res or any(x["result"] is None for x in res) else ("pass" if all(x["result"] for x in res) else "fail")
    return {"check": name, "status": status, "files": res}

  def integ(one):
    s = one.get("segments")
    if not s:
      return None, "no BigQuery row"
    ok = s["ms_times"] and s["first_start_ms"] == 0 and s["gaps_or_overlaps"] == 0 and s["last_end_minus_duration_ms"] == 0
    return ok, f"{s['count']} segments, gaps/overlaps {s['gaps_or_overlaps']}, last end - duration {s['last_end_minus_duration_ms']} ms"

  no_audio = lambda one: one["audio_manifest"].startswith("none")
  cases = lambda one: one["hard_cases"].split(";")
  checks = [
      check("No audio stream: job succeeds and segments are valid", no_audio,
            lambda one: (None, "not finished") if one["run"]["succeeded"] is None else
            (bool(one["run"]["succeeded"]) and one["bq_row"] and integ(one)[0] is True,
             f"succeeded={one['run']['succeeded']}, transcript={one.get('bq_transcript')}, {integ(one)[1]}")),
      check("Very short files: at least one segment, ending at the duration", lambda one: one["duration_s"] < 5,
            lambda one: (None, "no BigQuery row") if not one.get("segments") else
            (one["segments"]["count"] >= 1 and one["segments"]["last_end_minus_duration_ms"] == 0, integ(one)[1])),
      check("Segment integrity on every file", lambda one: True, integ),
      check("Frame rate stored as probed", lambda one: True,
            lambda one: (None, "no data") if not one.get("frame_rate_stored") or not (one.get("probe") or {}).get("frame_rate") else
            (one["frame_rate_stored"] == one["probe"]["frame_rate"],
             f"stored {one['frame_rate_stored']}, probed {one['probe']['frame_rate']}, manifest {one['fps_manifest']}")),
      check("Boundaries snap to cuts (many-shot clips)", lambda one: "many_shots" in cases(one),
            lambda one: (None, "no data") if not one.get("segments") or one["segments"]["cut_share"] is None else
            (one["segments"]["cut_share"] >= 0.5, f"cut share {one['segments']['cut_share']} of {one['segments']['boundaries']} boundaries")),
      check("Boundaries inside speech, 10% or fewer", lambda one: bool((one.get("transcript") or {}).get("utterances")),
            lambda one: (None, "no data") if not one.get("segments") or one["segments"]["inside_own_utterance"] is None else
            (len(one["segments"]["inside_own_utterance"]) <= 0.10 * one["segments"]["boundaries"],
             f"{len(one['segments']['inside_own_utterance'])} of {one['segments']['boundaries']}: {one['segments']['inside_own_utterance'][:5]}")),
      check("Transcripts complete on speech files", lambda one: not no_audio(one) and "no_speech" not in cases(one),
            lambda one: (None, "no transcript") if not one.get("transcript") else
            (one["transcript"]["status"] == "ok" and one["transcript"]["coverage"] == 1 and one["transcript"]["unchecked_spans"] == 0,
             f"{one['transcript']['status']} {one['transcript']['coverage']}, {one['transcript']['words']} words, "
             f"unchecked {one['transcript']['unchecked_spans']} ({one['transcript']['unchecked_s']} s)")),
      check("No invented words on no-speech clips", lambda one: "no_speech" in cases(one),
            lambda one: (None, "no transcript") if not one.get("transcript") else
            (one["transcript"]["words"] <= 20 or bool((one["transcript"].get("guards") or {}).get("too_little_text")),
             f"{one['transcript']['words']} words, has_speech={one['transcript']['has_speech']}")),
      check("Long files finish well inside the 3-hour timeout", lambda one: one["duration_s"] >= 1200,
            lambda one: (None, "not finished") if one["run"]["minutes"] is None else
            (one["run"]["minutes"] < 135 and one["run"]["succeeded"] == 1, f"{one['run']['minutes']} min, exits {one['run']['logs'].get('exits', 0)}")),
      check("Content type matches the manifest category", lambda one: True,
            lambda one: (None, "no BigQuery row") if not one["bq_row"] else
            (one.get("category_detected") == one["category_expected"],
             f"expected {one['category_expected']}, got {one.get('category_detected')} (content-type step: {one.get('content_type_step')})")),
  ]

  cost = {}
  ends = [one["run"]["end"] for one in files.values() if one["run"]["end"]]
  if ends:
    end = max(ends, key=ts)
    end_iso = ts(end).replace(microsecond=0).strftime("%Y-%m-%dT%H:%M:%SZ")
    try:
      tok = token_counts(a, a.since, end_iso)
    except Exception as err:  # noqa: BLE001 - report, don't guess
      tok, cost["error"] = {}, str(err)[:200]
    total = 0.0
    for model, v in tok.items():
      pin, pout = PRICES.get(model, (None, None))
      if pin is None:
        cost[model] = {"input": int(v.get("input", 0)), "output": int(v.get("output", 0)), "usd": None, "note": "no price in PRICES"}
        continue
      c = v.get("input", 0) / 1e6 * pin + v.get("output", 0) / 1e6 * pout
      total += c
      cost[model] = {"input": int(v.get("input", 0)), "output": int(v.get("output", 0)), "usd": round(c, 2)}
    media_min = sum(one["duration_s"] for one in files.values()) / 60
    cost["total_usd"] = round(total, 2)
    cost["per_media_minute"] = round(total / media_min, 4) if media_min else None
    cost["window"] = [a.since, end_iso]
    cost["note"] = "the window can include other traffic in the project; run rounds on a quiet deployment"

  res = {"suffix": a.suffix, "project": a.project, "manifest": os.path.basename(a.manifest), "files": files,
         "checks": checks, "cost": cost}
  out = a.out or f"results_{tag}.json"
  json.dump(res, open(out, "w"), indent=1)
  for c in checks:
    print(f"[{c['status']:7}] {c['check']}: " + "; ".join(f"{x['file'][:34]}={x['result']}" for x in c["files"] if x["result"] is not True)[:300])
  print("cost", json.dumps({k: v for k, v in cost.items() if k != "note"}))
  print("wrote", out)


if __name__ == "__main__":
  main()
