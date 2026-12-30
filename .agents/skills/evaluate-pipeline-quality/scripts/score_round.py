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
    v1 round) and configured [categories] from configs/.env.toml (--config)
  - BigQuery `<dataset>.media` rows whose media_url ends with <suffix>.mp4 (bound via @suffix)
  - transcripts at gs://<low-res bucket>/_derived/transcripts/<file>.json
  - step metadata on the low-res objects (media probe, content type), fetched in one batch list call
  - analysis job executions (matched by INPUT_FILE, newest per file) and job log lines
  - Vertex AI token counts from Cloud Monitoring over [since, last_end + MONITORING_LAG_BUFFER_SECONDS], priced with PRICES
A check that can't be evaluated is reported as "no data", never as a pass.

  python3 score_round.py --suffix __pr51 --since 2026-12-16T22:14:00Z [--set pr | --round-tsv round_pr51.tsv]
"""
import argparse
import collections
import csv
import glob
import json
import os
import re
import statistics
import subprocess
import sys
import urllib.parse
import urllib.request
from datetime import datetime, timedelta, timezone

try:
  import tomllib
except ModuleNotFoundError:  # Python < 3.11 fallback
  tomllib = None

# USD per million (input, output) tokens at list price for models configured in configs/.env.toml.
# Update from the Vertex AI pricing page (or when changing models in configs/.env.toml) before quoting costs.
PRICES = {"gemini-3.5-transcribe": (2.0, 12.0), "gemini-3.8-flash": (0.75, 3.75), "gemini-embedding-2": (0.20, 0.0)}

# Trailing buffer added to the round's last completion time when querying Cloud Monitoring for Vertex AI
# token_count metrics, so late-ingested points (typically 2-5 min lag) aren't dropped. Update if lag changes.
MONITORING_LAG_BUFFER_SECONDS = 300

EXECUTIONS_LIMIT = 500
LOGS_LIMIT = 20000
SUFFIX_RE = re.compile(r"^__[A-Za-z0-9][A-Za-z0-9._-]*$")
PROJECT_RE = re.compile(r"^[A-Za-z0-9_.:-]+$")
DATASET_RE = re.compile(r"^[A-Za-z0-9_]+$")
NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
LOG_FILTER = (
    'resource.type="cloud_run_job" AND resource.labels.job_name="{job}" AND timestamp>="{since}" '
    'AND (textPayload:"Transcription request" OR textPayload:"Model request failed" '
    'OR textPayload:"Re-request" OR textPayload:"saving it as missing" '
    'OR textPayload:"error executing step" OR textPayload:"Container called exit(1)")'
)


def default_root():
  return os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "../../../.."))


def sh(args, check=True):
  return subprocess.run(args, check=check, capture_output=True, text=True).stdout


def ts(t):
  if not t:
    return None
  dt = datetime.fromisoformat(t.replace("Z", "+00:00"))
  return dt if dt.tzinfo else dt.replace(tzinfo=timezone.utc)


def fmt_utc(dt):
  return dt.astimezone(timezone.utc).replace(microsecond=0).strftime("%Y-%m-%dT%H:%M:%SZ")


def validate_inputs(suffix, since, project, dataset, region, job):
  if not SUFFIX_RE.match(suffix or ""):
    raise ValueError(f"--suffix must start with '__' followed by [A-Za-z0-9._-] (got {suffix!r})")
  try:
    if not since or ts(since) is None:
      raise ValueError("empty")
  except ValueError as err:
    raise ValueError(f"--since must be a valid RFC 3339 timestamp (got {since!r})") from err
  for flag, val, rx in (("--project", project, PROJECT_RE), ("--dataset", dataset, DATASET_RE),
                        ("--region", region, NAME_RE), ("--job", job, NAME_RE)):
    if not rx.match(val or ""):
      raise ValueError(f"{flag} contains unsupported characters (got {val!r})")


def tf_output(root, name):
  try:
    return sh(["terraform", f"-chdir={root}/build/terraform", "output", "-raw", name]).strip()
  except (subprocess.CalledProcessError, FileNotFoundError):
    return ""


def load_configured_categories(config_path):
  """Read configured [categories] keys from configs/.env.toml."""
  if not config_path or not os.path.exists(config_path):
    return set()
  with open(config_path, "rb") as fh:
    raw = fh.read().decode("utf-8")
  if tomllib is not None:
    return {k.lower() for k in (tomllib.loads(raw).get("categories") or {})}
  return {m.group(1).strip('"').lower() for m in re.finditer(r'(?m)^\[categories\.("[^"]+"|[A-Za-z0-9_-]+)\]', raw)}


def bq_rows(a):
  q = ("SELECT media_url, category, frame_rate, transcript_status, transcript_coverage, "
       f"TO_JSON_STRING(segments) AS segs FROM `{a.project}.{a.dataset}.media` WHERE ENDS_WITH(media_url, @suffix)")
  labels = [x for lab in os.environ.get("BQ_LABELS", "").split(",") if lab for x in ("--label", lab)]
  out = sh(["bq", "query", f"--project_id={a.project}", "--use_legacy_sql=false", "--format=json",
            "--max_rows=1000", f"--parameter=suffix:STRING:{a.suffix}.mp4", *labels, q])
  rows = {}
  for r in json.loads(out or "[]"):
    name = r["media_url"].rsplit("/", 1)[-1]
    if name in rows:
      print(f"warning: duplicate BigQuery rows for {name}; keeping latest row seen", file=sys.stderr)
    rows[name] = r
  return rows


def fetch_transcripts(a, work):
  os.makedirs(work, exist_ok=True)
  for old in glob.glob(os.path.join(work, f"*{a.suffix}.mp4.json")):
    os.remove(old)
  p = subprocess.run(["gcloud", "storage", "cp", f"gs://{a.lowres}/_derived/transcripts/*{a.suffix}.mp4.json",
                      work + "/", f"--project={a.project}", "--no-user-output-enabled"], capture_output=True, text=True)
  if p.returncode != 0 and "matched no objects" not in (p.stderr or "").lower():
    print(f"warning: fetching transcripts failed (exit {p.returncode}): {(p.stderr or '').strip()[:200]}", file=sys.stderr)


def parse_step_meta_list(objects):
  """Extract ims_media_probe and ims_content_type per object basename from gcloud storage objects list JSON."""
  out = {}
  for o in objects or []:
    name = (o.get("name") or "").rsplit("/", 1)[-1]
    if not name:
      continue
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

    out[name] = {"probe": step("ims_media_probe") or {}, "content_type": step("ims_content_type")}
  return out


def fetch_step_meta(a):
  p = subprocess.run(["gcloud", "storage", "objects", "list", f"gs://{a.lowres}/*{a.suffix}.mp4",
                      f"--project={a.project}", "--format=json"], capture_output=True, text=True)
  if p.returncode != 0:
    if "matched no objects" not in (p.stderr or "").lower():
      print(f"warning: listing low-res metadata failed (exit {p.returncode}): {(p.stderr or '').strip()[:200]}", file=sys.stderr)
    return {}
  try:
    return parse_step_meta_list(json.loads(p.stdout or "[]"))
  except ValueError:
    return {}


def parse_executions(rows, suffix, limit=EXECUTIONS_LIMIT):
  """Map INPUT_FILE basename -> newest Cloud Run execution dict (executions list is newest-first)."""
  if limit and len(rows) >= limit:
    print(f"warning: executions list hit limit ({limit}); older executions may be omitted", file=sys.stderr)
  out, end_pat = {}, f"{suffix}.mp4"
  for e in rows:
    env = {kv.get("name"): kv.get("value")
           for c in (e.get("spec", {}).get("template", {}).get("spec", {}).get("containers") or [])
           for kv in c.get("env") or []}
    f = (env.get("INPUT_FILE") or "").rsplit("/", 1)[-1]
    if f.endswith(end_pat) and f not in out:
      st = e.get("status", {})
      out[f] = {"name": e["metadata"]["name"], "start": st.get("startTime"), "end": st.get("completionTime"),
                "running": st.get("runningCount", 0), "succeeded": st.get("succeededCount", 0),
                "failed": st.get("failedCount", 0), "retried": st.get("retriedCount", 0)}
  return out


def executions(a):
  rows = json.loads(sh(["gcloud", "run", "jobs", "executions", "list", f"--job={a.job}", f"--region={a.region}",
                        f"--project={a.project}", f"--limit={EXECUTIONS_LIMIT}", "--format=json"]) or "[]")
  return parse_executions(rows, a.suffix)


def parse_log_counts(entries, limit=LOGS_LIMIT):
  if limit and len(entries) >= limit:
    print(f"warning: logging read hit limit ({limit}); counts may be truncated", file=sys.stderr)
  per = collections.defaultdict(collections.Counter)
  for e in entries:
    ex, t = e.get("labels", {}).get("run.googleapis.com/execution_name", "?"), e.get("textPayload", "")
    low = t.lower()
    if "re-request" in low and "fail" in low:
      per[ex]["rerequest_failed"] += 1
    elif "Transcription request" in t and "failed" in t:
      m = re.search(r"Error (\d{3})", t)
      per[ex]["transcribe_fail_" + (m.group(1) if m else "other")] += 1
    elif "Transcription request" in t and "returned no candidate" in t:
      per[ex]["transcribe_no_candidate"] += 1
    elif "Model request failed" in t:
      m = re.search(r"Error (\d{3})", t)
      per[ex]["model_fail_" + (m.group(1) if m else "other")] += 1
    elif "saving it as missing" in t:
      per[ex]["chunk_missing"] += 1
    elif "error executing step" in t:
      per[ex]["step_error"] += 1
    elif "exit(1)" in t:
      per[ex]["exits"] += 1
  return per


def log_counts(a):
  out = sh(["gcloud", "logging", "read", LOG_FILTER.format(job=a.job, since=a.since),
            f"--project={a.project}", f"--limit={LOGS_LIMIT}", "--order=asc", "--format=json"])
  return parse_log_counts(json.loads(out or "[]"))


def parse_token_pages(pages):
  """Sum Vertex AI token_count points across paginated Cloud Monitoring responses."""
  tok = collections.defaultdict(lambda: collections.defaultdict(float))
  for page in pages:
    for s in page.get("timeSeries", []):
      lab = {**s.get("resource", {}).get("labels", {}), **s.get("metric", {}).get("labels", {})}
      tot = sum(int(p["value"].get("int64Value", 0)) or float(p["value"].get("doubleValue", 0)) for p in s.get("points", []))
      tok[lab.get("model_user_id")][lab.get("type")] += tot
  return {m: dict(v) for m, v in tok.items()}


def token_counts(a, start, end):
  """Vertex AI token counts by model and type (input, output), summed over [start, end], from Cloud Monitoring."""
  token = sh(["gcloud", "auth", "print-access-token"]).strip()
  secs = max(60, int((ts(end) - ts(start)).total_seconds()))
  base_params = [
      ("filter", 'metric.type="aiplatform.googleapis.com/publisher/online_serving/token_count"'),
      ("interval.startTime", start), ("interval.endTime", end), ("aggregation.alignmentPeriod", f"{secs}s"),
      ("aggregation.perSeriesAligner", "ALIGN_SUM"), ("aggregation.crossSeriesReducer", "REDUCE_SUM"),
      ("aggregation.groupByFields", "resource.labels.model_user_id"), ("aggregation.groupByFields", "metric.labels.type"),
  ]
  pages, page_token = [], None
  while True:
    params = base_params + ([("pageToken", page_token)] if page_token else [])
    url = f"https://monitoring.googleapis.com/v3/projects/{a.project}/timeSeries?" + urllib.parse.urlencode(params)
    req = urllib.request.Request(url, headers={"Authorization": f"Bearer {token}", "x-goog-user-project": a.project})
    with urllib.request.urlopen(req, timeout=60) as r:
      j = json.load(r)
    pages.append(j)
    page_token = j.get("nextPageToken")
    if not page_token:
      break
  return parse_token_pages(pages)


def monitoring_window(since, last_end, now=None):
  """Return (start_iso, end_iso, lag_clamped) with MONITORING_LAG_BUFFER_SECONDS added to last_end."""
  now_utc = (now or datetime.now(timezone.utc)).astimezone(timezone.utc)
  end_dt = ts(last_end).astimezone(timezone.utc)
  if end_dt.microsecond:
    end_dt = end_dt.replace(microsecond=0) + timedelta(seconds=1)
  buffered = end_dt + timedelta(seconds=MONITORING_LAG_BUFFER_SECONDS)
  clamped = buffered > now_utc
  return fmt_utc(ts(since)), fmt_utc(now_utc if clamped else buffered), clamped


def price_tokens(tok, media_min, window, lag_clamped=False, error=None):
  """Build the cost section; flags unpriced models and never reports $0.00 on API error or all-unpriced models."""
  notes = ["the window can include other traffic in the project; run rounds on a quiet deployment"]
  if lag_clamped:
    notes.append(f"round finished <{MONITORING_LAG_BUFFER_SECONDS}s ago; Monitoring metrics may still be ingesting")
  if error:
    return {"error": str(error)[:200], "total_usd": None, "per_media_minute": None,
            "window": list(window), "lag_buffer_seconds": MONITORING_LAG_BUFFER_SECONDS, "note": "; ".join(notes)}
  cost, unpriced, priced_n, total = {}, [], 0, 0.0
  for model, v in sorted(tok.items(), key=lambda kv: str(kv[0])):
    pin, pout = PRICES.get(model, (None, None))
    inp, outp = int(v.get("input", 0)), int(v.get("output", 0))
    if pin is None:
      unpriced.append(str(model))
      cost[str(model)] = {"input": inp, "output": outp, "usd": None, "note": "no price in PRICES"}
      continue
    c = inp / 1e6 * pin + outp / 1e6 * pout
    total += c
    priced_n += 1
    cost[str(model)] = {"input": inp, "output": outp, "usd": round(c, 2)}
  if unpriced:
    cost["unpriced_models"] = unpriced
    cost["partial_estimate"] = True
    notes.insert(0, f"partial estimate: excludes unpriced model(s) {', '.join(unpriced)} (add to PRICES)")
  cost["total_usd"] = None if (tok and priced_n == 0) else round(total, 2)
  cost["per_media_minute"] = None if cost["total_usd"] is None or not media_min else round(total / media_min, 4)
  cost["window"] = list(window)
  cost["lag_buffer_seconds"] = MONITORING_LAG_BUFFER_SECONDS
  cost["note"] = "; ".join(notes)
  return cost


TRANSITION_SOURCES = ("cut", "soft_cut", "fade", "dissolve")


def is_transition_source(source):
  """Return True when a boundary_source names a visual transition (e.g. cut, soft_cut+gap, fade+speech)."""
  return (source or "").split("+", 1)[0] in TRANSITION_SOURCES


def is_inside(bound_ms, utts, margin_ms=10):
  # boundaries.go guards cuts with a 100 ms utterance margin; this scorer uses 10 ms so a boundary
  # 11-100 ms inside an utterance is still counted here even without a "+speech" suffix.
  return any(u["start_ms"] + margin_ms < bound_ms < u["end_ms"] - margin_ms for u in utts)


def score_segments(raw_segs, utts, dur_ms):
  segs = sorted(raw_segs or [], key=lambda s: s.get("start_ms") or 0)
  starts, ends = [s.get("start_ms") for s in segs], [s.get("end_ms") for s in segs]
  durs = [(b - a_) / 1000 for a_, b in zip(starts, ends) if a_ is not None and b is not None]
  bound_pairs = [(s.get("start_ms"), s.get("boundary_source") or "none") for s in segs[1:] if s.get("start_ms") is not None]
  bounds = [b for b, _ in bound_pairs]
  src = collections.Counter(s.get("boundary_source") or "none" for s in segs[1:])
  if utts:
    ins_pairs = [(b, k) for b, k in bound_pairs if is_inside(b, utts)]
    ins = [round(b / 1000, 2) for b, _ in ins_pairs]
    ins_trans = [round(b / 1000, 2) for b, k in ins_pairs if is_transition_source(k)]
    ins_fallback = [round(b / 1000, 2) for b, k in ins_pairs if not is_transition_source(k)]
  else:
    ins = ins_trans = ins_fallback = None
  return {
      "count": len(segs), "ms_times": bool(segs) and all(x is not None for x in starts + ends),
      "first_start_ms": starts[0] if starts else None,
      "gaps_or_overlaps": sum(1 for i in range(len(segs) - 1) if starts[i + 1] != ends[i]),
      "last_end_minus_duration_ms": (max(ends) - dur_ms) if (segs and dur_ms and all(x is not None for x in ends)) else None,
      "shortest_s": round(min(durs), 2) if durs else None, "median_s": round(statistics.median(durs), 1) if durs else None,
      "boundaries": len(bounds), "sources": dict(src),
      "cut_share": round(sum(v for k, v in src.items() if "cut" in k) / len(bounds), 3) if bounds else None,
      "transition_share": round(sum(v for k, v in src.items() if is_transition_source(k)) / len(bounds), 3) if bounds else None,
      "inside_own_utterance": ins,
      "inside_speech_transition": ins_trans,
      "inside_speech_fallback": ins_fallback,
  }


def build_file_record(m, r, t, mt, e, exec_logs):
  """Assemble one scored file record from manifest row, BQ row, transcript JSON, GCS metadata, execution and logs."""
  e, mt = e or {}, mt or {}
  one = {
      "id": m["id"], "category_expected": m["category"], "duration_s": float(m["duration_s"]),
      "fps_manifest": m.get("fps", ""), "audio_manifest": m.get("audio", ""), "hard_cases": m.get("hard_cases", ""),
      "bq_row": bool(r),
      "run": {"execution": e.get("name"), "succeeded": e.get("succeeded"), "failed": e.get("failed"),
              "running": e.get("running"), "retried": e.get("retried"),
              "minutes": round((ts(e["end"]) - ts(e["start"])).total_seconds() / 60, 1) if e.get("end") and e.get("start") else None,
              "end": e.get("end"), "logs": dict(exec_logs or {})},
      "probe": mt.get("probe") or {}, "content_type_step": mt.get("content_type"),
  }
  if r:
    one["category_detected"] = r.get("category")
    one["frame_rate_stored"] = r.get("frame_rate")
    one["bq_transcript"] = {"status": r.get("transcript_status"), "coverage": r.get("transcript_coverage")}
  dur_ms = (one["probe"] or {}).get("duration_ms") or (t or {}).get("duration_ms")
  utts = (t or {}).get("utterances") or []
  if t:
    un = t.get("unchecked") or []
    one["transcript"] = {
        "status": t.get("status"), "coverage": t.get("coverage"), "words": len(t.get("words") or []),
        "utterances": len(utts), "has_speech": t.get("has_speech"), "unchecked_spans": len(un),
        "unchecked_s": round(sum((s["end_ms"] - s["start_ms"]) / 1000 for s in un), 1),
        "gaps": t.get("gaps") or [], "guards": t.get("guards"),
    }
  if r:
    one["segments"] = score_segments(json.loads(r["segs"] or "[]"), utts, dur_ms)
  return one


def evaluate_checks(files, configured_categories=None):
  cfg_cats = {c.lower() for c in (configured_categories or ())}
  no_audio = lambda o: o["audio_manifest"].startswith("none")
  cases = lambda o: o["hard_cases"].split(";")
  bq_tr = lambda o: (o.get("bq_transcript") or {}).get("status")
  finished = lambda o: bool(o["run"].get("execution")) and not o["run"].get("running") and bool(o["run"].get("end"))

  def check(name, sel, fn):
    res = [{"file": f, "result": ok, "why": why} for f, o in files.items() if sel(o) for ok, why in (fn(o),)]
    status = "no data" if not res or any(x["result"] is None for x in res) else ("pass" if all(x["result"] for x in res) else "fail")
    return {"check": name, "status": status, "files": res}

  def integ(o):
    s = o.get("segments")
    if not s:
      return None, "no BigQuery row"
    why = f"{s['count']} segments, gaps/overlaps {s['gaps_or_overlaps']}, last end - duration {s['last_end_minus_duration_ms']} ms"
    if s["last_end_minus_duration_ms"] is None:
      return None, f"missing probed duration ({why})"
    return s["ms_times"] and s["first_start_ms"] == 0 and s["gaps_or_overlaps"] == 0 and s["last_end_minus_duration_ms"] == 0, why

  def check_no_audio(o):
    if not finished(o):
      return None, "not finished"
    ok_i, why_i = integ(o)
    if ok_i is None and bool(o["run"].get("succeeded")) and o["bq_row"]:
      return None, why_i
    return bool(o["run"].get("succeeded")) and o["bq_row"] and ok_i is True, (
        f"succeeded={o['run'].get('succeeded')}, transcript={o.get('bq_transcript')}, {why_i}")

  def check_transcript(o):
    t = o.get("transcript")
    if not t:
      return (False, "transcript failed (no derived file)") if bq_tr(o) == "failed" else (None, "no transcript")
    cov = t.get("coverage")
    return (t.get("status") == "ok" and cov is not None and cov >= 1.0 - 1e-9 and t.get("unchecked_spans") == 0,
            f"{t['status']} {cov}, {t['words']} words, unchecked {t['unchecked_spans']} ({t['unchecked_s']} s)")

  # Aligned with configs/.env.toml [categories].
  # NOTE: configs/.env.toml defines trailer, trailer_comp, movie, news, sports — not "short" or "tv_episode".
  # Unconfigured manifest categories pass if the detected category is a valid .env.toml category; update
  # configs/.env.toml in future versions when short/tv_episode are added (exact matching enables automatically).
  def check_category(o):
    if not o["bq_row"]:
      return None, "no BigQuery row"
    exp, got = (o["category_expected"] or "").lower(), o.get("category_detected")
    if cfg_cats and exp not in cfg_cats:
      return (isinstance(got, str) and got.lower() in cfg_cats,
              f"manifest category '{exp}' not in .env.toml (needs update in future versions); got '{got}' "
              f"(content-type step: {o.get('content_type_step')})")
    return got == o["category_expected"], f"expected {o['category_expected']}, got {got} (content-type step: {o.get('content_type_step')})"

  def fallback_inside_speech(o):
    if not o.get("transcript") and bq_tr(o) == "failed":
      return None, "transcript failed"
    s = o.get("segments")
    if not s or s.get("inside_speech_fallback") is None:
      return None, "no data"
    fb = s["inside_speech_fallback"]
    tr = s.get("inside_speech_transition") or []
    return (len(fb) * 10 <= s["boundaries"],
            f"fallback {len(fb)} of {s['boundaries']}: {fb[:5]} (transition {len(tr)}, informational)")

  return [
      check("No audio stream: job succeeds and segments are valid", no_audio, check_no_audio),
      check("Very short files: at least one segment, ending at the duration", lambda o: o["duration_s"] < 5,
            lambda o: (None, "no BigQuery row") if not o.get("segments") else
            ((None, "missing probed duration") if o["segments"]["last_end_minus_duration_ms"] is None else
             (o["segments"]["count"] >= 1 and o["segments"]["last_end_minus_duration_ms"] == 0, integ(o)[1]))),
      check("Segment integrity on every file", lambda o: True, integ),
      check("Frame rate stored as probed", lambda o: True,
            lambda o: (None, "no data") if not o.get("frame_rate_stored") or not (o.get("probe") or {}).get("frame_rate") else
            (o["frame_rate_stored"] == o["probe"]["frame_rate"],
             f"stored {o['frame_rate_stored']}, probed {o['probe']['frame_rate']}, manifest {o['fps_manifest']}")),
      check("Boundaries snap to shot transitions (many-shot clips)", lambda o: "many_shots" in cases(o),
            lambda o: (None, "no data") if not o.get("segments") or o["segments"].get("transition_share") is None else
            (o["segments"]["transition_share"] >= 0.5,
             f"transition share {o['segments']['transition_share']} (cut share {o['segments'].get('cut_share')}) "
             f"of {o['segments']['boundaries']} boundaries")),
      check("Fallback boundaries inside speech, 10% or fewer",
            lambda o: bool((o.get("transcript") or {}).get("utterances")) or (
                not no_audio(o) and "no_speech" not in cases(o) and bq_tr(o) == "failed"),
            fallback_inside_speech),
      check("Transcripts complete on speech files", lambda o: not no_audio(o) and "no_speech" not in cases(o), check_transcript),
      check("No invented words on no-speech clips", lambda o: "no_speech" in cases(o),
            lambda o: ((False, "transcript failed (no derived file)") if bq_tr(o) == "failed" else (None, "no transcript"))
            if not o.get("transcript") else
            (o["transcript"]["words"] <= 20 or bool((o["transcript"].get("guards") or {}).get("too_little_text")),
             f"{o['transcript']['words']} words, has_speech={o['transcript']['has_speech']}")),
      check("Long files finish well inside the 3-hour timeout", lambda o: o["duration_s"] >= 1200,
            lambda o: (None, "not finished") if not finished(o) or o["run"]["minutes"] is None else
            (o["run"]["minutes"] < 135 and o["run"]["succeeded"] == 1, f"{o['run']['minutes']} min, exits {o['run']['logs'].get('exits', 0)}")),
      check("Content type matches the manifest category", lambda o: True, check_category),
  ]


def expected_files(a):
  with open(a.manifest, newline="", encoding="utf-8") as fh:
    man = list(csv.DictReader(fh))
  if a.round_tsv:
    with open(a.round_tsv, newline="", encoding="utf-8") as fh:
      names = {r["file"] for r in csv.DictReader(fh, delimiter="\t")}
    matched = [m for m in man if os.path.splitext(m["file"])[0] + a.suffix + ".mp4" in names]
    if not matched:
      print(f"warning: --round-tsv {a.round_tsv} matched 0 files in {a.manifest} for suffix {a.suffix}", file=sys.stderr)
    return matched
  return [m for m in man if a.set in m["sets"].split(";")]


def main():
  root = default_root()
  ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
  ap.add_argument("--suffix", required=True, help="the round's object-name suffix, for example __pr51")
  ap.add_argument("--since", required=True, help="RFC 3339 UTC time of the round's first copy")
  ap.add_argument("--set", default="pr", choices=["smoke", "pr", "release"], help="corpus set, if --round-tsv isn't given")
  ap.add_argument("--round-tsv", help="round_<tag>.tsv written by run_round.sh copy (the files actually copied)")
  ap.add_argument("--manifest", default=os.path.join(root, "test/corpus/open_corpus_v2.csv"),
                  help="corpus manifest (default: v2); rounds of corpus v1 need test/corpus/open_corpus_v1.csv")
  ap.add_argument("--config", default=os.path.join(root, "configs/.env.toml"),
                  help="pipeline config TOML for configured [categories] (default: configs/.env.toml)")
  ap.add_argument("--project", default=os.environ.get("PROJECT") or tf_output(root, "project_id"))
  ap.add_argument("--lowres", default=os.environ.get("LOWRES") or tf_output(root, "low_res_bucket"))
  ap.add_argument("--dataset", default="media_ds")
  ap.add_argument("--region", default=os.environ.get("REGION") or tf_output(root, "cloud_run_region") or "us-central1")
  ap.add_argument("--job", default=os.environ.get("JOB", "media-analysis-job"))
  ap.add_argument("--out", help="results JSON (default results_<tag>.json)")
  a = ap.parse_args()
  a.lowres = a.lowres.removeprefix("gs://").rstrip("/")
  for k in ("project", "lowres"):
    if not getattr(a, k):
      ap.error(f"--{k} is required (no Terraform output found)")
  try:
    validate_inputs(a.suffix, a.since, a.project, a.dataset, a.region, a.job)
  except ValueError as err:
    ap.error(str(err))

  tag = a.suffix.lstrip("_")
  work = f"round_{tag}"
  fetch_transcripts(a, work)
  rows, meta_by_file, ex, logs = bq_rows(a), fetch_step_meta(a), executions(a), log_counts(a)
  configured_categories = load_configured_categories(a.config)

  files = {}
  for m in expected_files(a):
    f = f"{os.path.splitext(m['file'])[0]}{a.suffix}.mp4"
    tp = os.path.join(work, f"{f}.json")
    t = None
    if os.path.exists(tp):
      with open(tp, encoding="utf-8") as fh:
        t = json.load(fh)
    e = ex.get(f, {})
    files[f] = build_file_record(m, rows.get(f), t, meta_by_file.get(f), e, logs.get(e.get("name")))

  checks = evaluate_checks(files, configured_categories=configured_categories)
  cost = {}
  ends = [o["run"]["end"] for o in files.values() if o["run"]["end"]]
  if ends:
    start_iso, end_iso, lag_clamped = monitoring_window(a.since, max(ends, key=ts))
    media_min = sum(o["duration_s"] for o in files.values()) / 60
    try:
      cost = price_tokens(token_counts(a, start_iso, end_iso), media_min, (start_iso, end_iso), lag_clamped=lag_clamped)
    except Exception as err:  # noqa: BLE001 - report, don't guess
      cost = price_tokens({}, media_min, (start_iso, end_iso), lag_clamped=lag_clamped, error=err)

  res = {"suffix": a.suffix, "project": a.project, "manifest": os.path.basename(a.manifest),
         "configured_categories": sorted(configured_categories), "files": files, "checks": checks, "cost": cost}
  out = a.out or f"results_{tag}.json"
  with open(out, "w", encoding="utf-8") as fh:
    json.dump(res, fh, indent=1)
  for c in checks:
    fails = "; ".join(f"{x['file'][:34]}={x['result']}" for x in c["files"] if x["result"] is not True)
    print(f"[{c['status']:7}] {c['check']}: {fails[:297] + '...' if len(fails) > 300 else fails}")
  if cost.get("unpriced_models"):
    print(f"WARNING: cost estimate excludes unpriced model(s): {', '.join(cost['unpriced_models'])}", file=sys.stderr)
  if cost.get("error"):
    print(f"WARNING: cost lookup failed: {cost['error']}", file=sys.stderr)
  print("cost", json.dumps({k: v for k, v in cost.items() if k != "note"}))
  print("wrote", out)


if __name__ == "__main__":
  main()
