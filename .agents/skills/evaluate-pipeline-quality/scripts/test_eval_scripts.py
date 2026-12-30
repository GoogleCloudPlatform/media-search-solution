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
"""Offline unit tests for evaluate-pipeline-quality scripts and open corpus manifests."""
import copy
import csv
import hashlib
import json
import os
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timezone

SCRIPTS_DIR = os.path.dirname(os.path.abspath(__file__))
TESTDATA_DIR = os.path.join(SCRIPTS_DIR, "testdata")
REPO_ROOT = os.path.abspath(os.path.join(SCRIPTS_DIR, "../../../.."))
CORPUS_DIR = os.path.join(REPO_ROOT, "test/corpus")

sys.path.insert(0, SCRIPTS_DIR)
import compare_rounds  # noqa: E402
import score_round  # noqa: E402


def load_json(path):
  with open(path, encoding="utf-8") as fh:
    return json.load(fh)


def build_fixture_files(include_fail=False):
  """Assemble scored file dicts from scripts/testdata/ without any cloud calls."""
  with open(os.path.join(TESTDATA_DIR, "manifest.csv"), newline="", encoding="utf-8") as fh:
    man = list(csv.DictReader(fh))
  bq = {r["media_url"].rsplit("/", 1)[-1]: r for r in load_json(os.path.join(TESTDATA_DIR, "bq_rows.json"))}
  meta = score_round.parse_step_meta_list(load_json(os.path.join(TESTDATA_DIR, "metadata.json")))
  ex = score_round.parse_executions(load_json(os.path.join(TESTDATA_DIR, "executions.json")), "__t1")
  logs = score_round.parse_log_counts(load_json(os.path.join(TESTDATA_DIR, "logs.json")))
  files = {}
  for m in man:
    if not include_fail and m["id"] == "t05":
      continue
    f = f"{os.path.splitext(m['file'])[0]}__t1.mp4"
    tp = os.path.join(TESTDATA_DIR, "transcripts", f"{f}.json")
    t = load_json(tp) if os.path.exists(tp) else None
    e = ex.get(f, {})
    files[f] = score_round.build_file_record(m, bq.get(f), t, meta.get(f), e, logs.get(e.get("name")))
  return files


class ScoreRoundTests(unittest.TestCase):
  def test_validate_inputs(self):
    score_round.validate_inputs("__pr51", "2026-12-20T10:00:00Z", "my-proj-1", "media_ds", "us-central1", "media-analysis-job")
    for bad in ("pr51", "__", "__a/b", "__../x", "__a' OR 1=1--", ""):
      with self.assertRaises(ValueError, msg=f"should reject suffix {bad!r}"):
        score_round.validate_inputs(bad, "2026-12-20T10:00:00Z", "my-proj-1", "media_ds", "us-central1", "job")
    with self.assertRaises(ValueError):
      score_round.validate_inputs("__pr51", "not-a-timestamp", "my-proj-1", "media_ds", "us-central1", "job")
    with self.assertRaises(ValueError):
      score_round.validate_inputs("__pr51", "2026-12-20T10:00:00Z", "proj`bad", "media_ds", "us-central1", "job")
    with self.assertRaises(ValueError):
      score_round.validate_inputs("__pr51", "2026-12-20T10:00:00Z", "my-proj-1", "media_ds", "us-central1", 'job" OR 1=1')

  def test_parse_executions_keeps_newest(self):
    rows = load_json(os.path.join(TESTDATA_DIR, "executions.json"))
    ex = score_round.parse_executions(rows, "__t1")
    self.assertEqual(ex["film__t1.mp4"]["name"], "exec-film-new")
    self.assertEqual(ex["film__t1.mp4"]["succeeded"], 1)
    self.assertEqual(ex["film__t1.mp4"]["failed"], 0)

  def test_parse_log_counts(self):
    counts = score_round.parse_log_counts(load_json(os.path.join(TESTDATA_DIR, "logs.json")))
    self.assertEqual(counts["exec-long"]["transcribe_fail_429"], 1)
    self.assertEqual(counts["exec-long"]["transcribe_no_candidate"], 1)
    self.assertEqual(counts["exec-long"]["model_fail_429"], 1)
    self.assertEqual(counts["exec-ep"]["rerequest_failed"], 1)
    self.assertEqual(counts["exec-ep"]["chunk_missing"], 1)
    self.assertEqual(counts["exec-ep"]["step_error"], 1)
    self.assertEqual(counts["exec-ep"]["exits"], 1)

  def test_parse_step_meta_list(self):
    meta = score_round.parse_step_meta_list(load_json(os.path.join(TESTDATA_DIR, "metadata.json")))
    self.assertEqual(meta["film__t1.mp4"]["probe"]["duration_ms"], 60000)
    self.assertEqual(meta["tiny_noaudio__t1.mp4"]["probe"]["has_audio"], False)
    self.assertEqual(meta["film__t1.mp4"]["content_type"], "trailer")

  def test_load_configured_categories_matches_repo_env_toml(self):
    cats = score_round.load_configured_categories(os.path.join(REPO_ROOT, "configs/.env.toml"))
    self.assertEqual(cats, {"trailer", "trailer_comp", "movie", "news", "sports"})

  def test_evaluate_checks_all_pass_with_env_toml_alignment(self):
    cats = score_round.load_configured_categories(os.path.join(REPO_ROOT, "configs/.env.toml"))
    files = build_fixture_files(include_fail=False)
    checks = {c["check"]: c for c in score_round.evaluate_checks(files, configured_categories=cats)}
    for name, c in checks.items():
      self.assertEqual(c["status"], "pass", f"expected pass for {name}: {c['files']}")

  def test_evaluate_checks_failed_transcript_and_edge_cases(self):
    cats = {"trailer", "trailer_comp", "movie", "news", "sports"}
    files = build_fixture_files(include_fail=True)
    checks = {c["check"]: c for c in score_round.evaluate_checks(files, configured_categories=cats)}
    # Total transcript failure (bq status=failed, no derived JSON) MUST fail, not return "no data".
    self.assertEqual(checks["Transcripts complete on speech files"]["status"], "fail")
    # Inside-speech check sees the failed transcript as "no data" rather than silently dropping it.
    self.assertEqual(checks["Fallback boundaries inside speech, 10% or fewer"]["status"], "no data")

    # No-audio running job -> "no data", not "fail".
    running_files = copy.deepcopy(build_fixture_files(include_fail=False))
    running_files["tiny_noaudio__t1.mp4"]["run"].update({"running": 1, "succeeded": 0, "end": None, "minutes": None})
    rc = {c["check"]: c for c in score_round.evaluate_checks(running_files, configured_categories=cats)}
    self.assertEqual(rc["No audio stream: job succeeds and segments are valid"]["status"], "no data")

    # Missing probed duration -> segment integrity & very-short checks return "no data", not "fail".
    nodur_files = copy.deepcopy(build_fixture_files(include_fail=False))
    nodur_files["tiny_noaudio__t1.mp4"]["segments"]["last_end_minus_duration_ms"] = None
    nc = {c["check"]: c for c in score_round.evaluate_checks(nodur_files, configured_categories=cats)}
    self.assertEqual(nc["Segment integrity on every file"]["status"], "no data")
    self.assertEqual(nc["Very short files: at least one segment, ending at the duration"]["status"], "no data")

    # Invalid detected category on an unconfigured manifest category still fails.
    badcat = copy.deepcopy(build_fixture_files(include_fail=False))
    badcat["tiny_noaudio__t1.mp4"]["category_detected"] = "unknown_garbage"
    bc = {c["check"]: c for c in score_round.evaluate_checks(badcat, configured_categories=cats)}
    self.assertEqual(bc["Content type matches the manifest category"]["status"], "fail")

  def test_monitoring_window_buffer_and_clamping(self):
    # Historical round: full +300s trailing buffer, UTC conversion applied to non-UTC offset.
    s, e, clamped = score_round.monitoring_window(
        "2026-12-20T10:00:00Z", "2026-12-20T05:30:00.250-05:00",
        now=datetime(2026, 12, 20, 12, 0, 0, tzinfo=timezone.utc),
    )
    self.assertEqual(s, "2026-12-20T10:00:00Z")
    self.assertEqual(e, "2026-12-20T10:35:01Z")
    self.assertFalse(clamped)

    # Just-finished round: clamped to now with lag warning flag.
    _, e2, clamped2 = score_round.monitoring_window(
        "2026-12-20T10:00:00Z", "2026-12-20T10:30:00Z",
        now=datetime(2026, 12, 20, 10, 31, 0, tzinfo=timezone.utc),
    )
    self.assertEqual(e2, "2026-12-20T10:31:00Z")
    self.assertTrue(clamped2)

  def test_token_pagination_and_cost_pricing(self):
    pages = [
        {"timeSeries": [{"resource": {"labels": {"model_user_id": "gemini-3.8-flash"}},
                         "metric": {"labels": {"type": "input"}},
                         "points": [{"value": {"int64Value": "1000000"}}]}]},
        {"timeSeries": [{"resource": {"labels": {"model_user_id": "gemini-3.8-flash"}},
                         "metric": {"labels": {"type": "input"}},
                         "points": [{"value": {"int64Value": "1000000"}}]},
                        {"resource": {"labels": {"model_user_id": "gemini-future-model"}},
                         "metric": {"labels": {"type": "output"}},
                         "points": [{"value": {"int64Value": "500000"}}]}]},
    ]
    tok = score_round.parse_token_pages(pages)
    self.assertEqual(tok["gemini-3.8-flash"]["input"], 2000000)

    c = score_round.price_tokens(tok, 10.0, ("2026-12-20T10:00:00Z", "2026-12-20T10:15:00Z"))
    self.assertEqual(c["gemini-3.8-flash"]["usd"], 1.5)
    self.assertIsNone(c["gemini-future-model"]["usd"])
    self.assertEqual(c["unpriced_models"], ["gemini-future-model"])
    self.assertTrue(c["partial_estimate"])
    self.assertIn("gemini-future-model", c["note"])
    self.assertEqual(c["total_usd"], 1.5)
    self.assertEqual(c["lag_buffer_seconds"], score_round.MONITORING_LAG_BUFFER_SECONDS)

    # All-unpriced models -> total_usd is None (never $0.00).
    c_unp = score_round.price_tokens({"mystery": {"input": 100}}, 10.0, ("s", "e"))
    self.assertIsNone(c_unp["total_usd"])
    self.assertIsNone(c_unp["per_media_minute"])

    # API error -> total_usd is None (never $0.00).
    c_err = score_round.price_tokens({}, 10.0, ("s", "e"), error=RuntimeError("403 forbidden"))
    self.assertIsNone(c_err["total_usd"])
    self.assertIsNone(c_err["per_media_minute"])
    self.assertIn("403", c_err["error"])

  def test_is_transition_source(self):
    for src in ("cut", "soft_cut", "fade", "dissolve", "cut+gap", "soft_cut+speech", "fade+gap", "dissolve+speech"):
      self.assertTrue(score_round.is_transition_source(src), f"expected transition: {src!r}")
    for src in ("gap", "silence", "model", "none", "", None, "shortcut", "fadeout", "cut_extra"):
      self.assertFalse(score_round.is_transition_source(src), f"expected fallback: {src!r}")

  def test_score_segments_transition_share_and_inside_speech_split(self):
    utts = [{"start_ms": 10000, "end_ms": 20000}]
    segs = [
        {"start_ms": 0, "end_ms": 10010, "boundary_source": "start"},
        {"start_ms": 10010, "end_ms": 10050, "boundary_source": "model"},          # exactly 10 ms margin -> outside
        {"start_ms": 10050, "end_ms": 15000, "boundary_source": "cut"},            # 50 ms inside (no +speech) -> transition
        {"start_ms": 15000, "end_ms": 18000, "boundary_source": "fade+speech"},    # inside -> transition
        {"start_ms": 18000, "end_ms": 25000, "boundary_source": "gap"},            # inside -> fallback
        {"start_ms": 25000, "end_ms": 30000, "boundary_source": "soft_cut+gap"},   # outside -> transition
        {"start_ms": 30000, "end_ms": 35000, "boundary_source": "dissolve"},       # outside -> transition
        {"start_ms": 35000, "end_ms": 40000, "boundary_source": "silence"},        # outside -> fallback
        {"start_ms": 40000, "end_ms": 45000, "boundary_source": None},             # outside -> fallback ("none")
    ]
    sc = score_round.score_segments(segs, utts, 45000)
    self.assertEqual(sc["boundaries"], 8)
    self.assertEqual(sc["cut_share"], round(2 / 8, 3))         # cut + soft_cut+gap
    self.assertEqual(sc["transition_share"], round(4 / 8, 3))  # cut, fade+speech, soft_cut+gap, dissolve
    self.assertEqual(sc["inside_own_utterance"], [10.05, 15.0, 18.0])
    self.assertEqual(sc["inside_speech_transition"], [10.05, 15.0])
    self.assertEqual(sc["inside_speech_fallback"], [18.0])

    # No utterances -> all inside-speech lists are None.
    sc_none = score_round.score_segments(segs, [], 45000)
    self.assertIsNone(sc_none["inside_own_utterance"])
    self.assertIsNone(sc_none["inside_speech_transition"])
    self.assertIsNone(sc_none["inside_speech_fallback"])

    # Single segment (0 boundaries) -> shares are None, inside-speech lists are empty and pass check.
    sc_one = score_round.score_segments([{"start_ms": 0, "end_ms": 15000, "boundary_source": "start"}], utts, 15000)
    self.assertEqual(sc_one["boundaries"], 0)
    self.assertIsNone(sc_one["cut_share"])
    self.assertIsNone(sc_one["transition_share"])
    self.assertEqual(sc_one["inside_speech_fallback"], [])

  def test_many_shot_transition_share_and_fallback_inside_speech_checks(self):
    cats = {"trailer", "trailer_comp", "movie", "news", "sports"}
    files = copy.deepcopy(build_fixture_files(include_fail=False))
    # Many-shot clip t02: cut_share=0.2 (<0.5) but transition_share=0.6 (>=0.5 via fade/dissolve) -> PASS.
    files["tiny_noaudio__t1.mp4"]["segments"].update({"boundaries": 5, "cut_share": 0.2, "transition_share": 0.6})
    # Speech clip t01: 15% transition (3/20) + 10% fallback (2/20, exact boundary) -> PASS.
    files["film__t1.mp4"]["segments"].update({
        "boundaries": 20, "inside_own_utterance": [1.0, 2.0, 3.0, 4.0, 5.0],
        "inside_speech_transition": [1.0, 2.0, 3.0], "inside_speech_fallback": [4.0, 5.0],
    })
    # Speech clip t04: 0 boundaries -> PASS (no ZeroDivisionError).
    files["long_news__t1.mp4"]["segments"].update({
        "boundaries": 0, "inside_own_utterance": [], "inside_speech_transition": [], "inside_speech_fallback": [],
    })
    checks = {c["check"]: c for c in score_round.evaluate_checks(files, configured_categories=cats)}
    self.assertEqual(checks["Boundaries snap to shot transitions (many-shot clips)"]["status"], "pass")
    self.assertIn("cut share 0.2", checks["Boundaries snap to shot transitions (many-shot clips)"]["files"][0]["why"])
    self.assertEqual(checks["Fallback boundaries inside speech, 10% or fewer"]["status"], "pass")

    # Dropping transition_share below 0.5 fails many-shot check; pushing fallback to 3/20 (15%) fails fallback check.
    files["tiny_noaudio__t1.mp4"]["segments"]["transition_share"] = 0.4
    files["film__t1.mp4"]["segments"]["inside_speech_fallback"] = [4.0, 5.0, 6.0]
    checks_fail = {c["check"]: c for c in score_round.evaluate_checks(files, configured_categories=cats)}
    self.assertEqual(checks_fail["Boundaries snap to shot transitions (many-shot clips)"]["status"], "fail")
    self.assertEqual(checks_fail["Fallback boundaries inside speech, 10% or fewer"]["status"], "fail")


class CompareRoundsTests(unittest.TestCase):
  def _round(self, suffix, files, cost=None, manifest="open_corpus_v2.csv"):
    cats = {"trailer", "trailer_comp", "movie", "news", "sports"}
    return {
        "suffix": suffix, "manifest": manifest, "files": files,
        "checks": score_round.evaluate_checks(files, configured_categories=cats),
        "cost": cost if cost is not None else {"total_usd": 1.0, "per_media_minute": 0.03},
    }

  def test_failed_and_missing_transcript_flagged_as_regression(self):
    base = self._round("__a", build_fixture_files(include_fail=False))
    new_files = copy.deepcopy(build_fixture_files(include_fail=False))
    del new_files["film__t1.mp4"]["transcript"]
    new_files["film__t1.mp4"]["bq_transcript"] = {"status": "failed", "coverage": "0"}
    out = compare_rounds.compare_rounds(base, self._round("__b", new_files))
    self.assertTrue(any("t01: transcript ok -> failed" in r for r in out["regressions"]), out["regressions"])

  def test_inside_speech_uses_rate_and_excludes_non_speech_from_share(self):
    base_files = build_fixture_files(include_fail=False)
    # t01: 2/10 = 20% fallback; no-audio t02: 100 boundaries (must NOT dilute fallback or transition share!).
    base_files["film__t1.mp4"]["segments"].update({
        "boundaries": 10, "inside_own_utterance": [1.0, 2.0, 3.0],
        "inside_speech_fallback": [1.0, 2.0], "inside_speech_transition": [3.0],
    })
    base_files["long_news__t1.mp4"]["segments"].update({
        "boundaries": 10, "inside_own_utterance": [1.0],
        "inside_speech_fallback": [], "inside_speech_transition": [1.0],
    })
    base_files["tiny_noaudio__t1.mp4"]["segments"].update({
        "boundaries": 100, "inside_own_utterance": None,
        "inside_speech_fallback": None, "inside_speech_transition": None,
    })
    base = self._round("__a", base_files)

    # New round:
    # - t01: fallback moves 2/10 (20%) -> 3/25 (12%): count grew, rate IMPROVED -> NOT a regression.
    #   Meanwhile transition jumps to 12/25 (48%) -> informational only, NEVER a regression.
    # - t04: fallback moves 0/10 (0%) -> 2/10 (20%) -> MUST flag regression!
    new_files = copy.deepcopy(base_files)
    new_files["film__t1.mp4"]["segments"].update({
        "boundaries": 25, "inside_own_utterance": [float(i) for i in range(1, 16)],
        "inside_speech_fallback": [1.0, 2.0, 3.0], "inside_speech_transition": [float(i) for i in range(4, 16)],
    })
    new_files["long_news__t1.mp4"]["segments"].update({
        "boundaries": 10, "inside_own_utterance": [1.0, 5.0, 6.0],
        "inside_speech_fallback": [5.0, 6.0], "inside_speech_transition": [1.0],
    })
    out = compare_rounds.compare_rounds(base, self._round("__b", new_files))

    self.assertEqual(out["inside_speech_share"]["metric"], "inside_speech_fallback")
    # Baseline fallback share: (2 + 0) / (10 + 10) = 0.100 (NOT 2/120!).
    self.assertEqual(out["inside_speech_share"]["baseline"], 0.1)
    # New fallback share: (3 + 2) / (25 + 10) = 5/35 = 0.143.
    self.assertEqual(out["inside_speech_share"]["new"], round(5 / 35, 3))
    # Transition shares also exclude non-speech t02: (1+1)/20 = 0.1, (12+1)/35 = 0.371.
    self.assertEqual(out["inside_speech_transition_share"]["baseline"], 0.1)
    self.assertEqual(out["inside_speech_transition_share"]["new"], round(13 / 35, 3))
    self.assertFalse(any(r.startswith("t01: fallback boundaries inside speech") for r in out["regressions"]))
    self.assertTrue(any(r.startswith("t04: fallback boundaries inside speech") for r in out["regressions"]))
    # Non-speech file prints None (never "0/100") across all inside-speech fields.
    t02_row = next(r for r in out["files"] if r["id"] == "t02")
    self.assertEqual(t02_row["inside_speech"], (None, None))
    self.assertEqual(t02_row["inside_speech_fallback"], (None, None))
    self.assertEqual(t02_row["inside_speech_transition"], (None, None))

  def test_round_wide_share_float_threshold(self):
    base_files = build_fixture_files(include_fail=False)
    base_files["film__t1.mp4"]["segments"].update({
        "boundaries": 50, "inside_own_utterance": [float(i) for i in range(5)],
        "inside_speech_fallback": [float(i) for i in range(5)], "inside_speech_transition": [],
    })
    base_files["long_news__t1.mp4"]["segments"].update({
        "boundaries": 50, "inside_own_utterance": [float(i) for i in range(5)],
        "inside_speech_fallback": [float(i) for i in range(5)], "inside_speech_transition": [],
    })
    base = self._round("__a", base_files)

    # 0.10 -> 0.12 (exact +0.02 delta where IEEE 754 gives 0.12 - 0.10 = 0.020000000000000004) must NOT regress.
    ok_files = copy.deepcopy(base_files)
    ok_files["film__t1.mp4"]["segments"].update({
        "inside_own_utterance": [float(i) for i in range(6)],
        "inside_speech_fallback": [float(i) for i in range(6)],
    })
    ok_files["long_news__t1.mp4"]["segments"].update({
        "inside_own_utterance": [float(i) for i in range(6)],
        "inside_speech_fallback": [float(i) for i in range(6)],
    })
    out_ok = compare_rounds.compare_rounds(base, self._round("__b", ok_files))
    self.assertFalse(any("round-wide share" in r for r in out_ok["regressions"]), out_ok["regressions"])

    # 0.10 -> 0.13 (+0.03) MUST regress.
    bad_files = copy.deepcopy(ok_files)
    bad_files["film__t1.mp4"]["segments"].update({
        "inside_own_utterance": [float(i) for i in range(7)],
        "inside_speech_fallback": [float(i) for i in range(7)],
    })
    out_bad = compare_rounds.compare_rounds(base, self._round("__c", bad_files))
    self.assertTrue(any("round-wide share of fallback boundaries inside speech 0.1 -> 0.13" in r
                        for r in out_bad["regressions"]), out_bad["regressions"])

  def test_legacy_baseline_aliases_renamed_checks_and_falls_back(self):
    # Simulate an older pre-split results.json: no inside_speech_fallback/transition or transition_share,
    # and the old check names ("Boundaries inside speech, 10% or fewer", "Boundaries snap to cuts (many-shot clips)").
    old_files = copy.deepcopy(build_fixture_files(include_fail=False))
    for v in old_files.values():
      for k in ("inside_speech_fallback", "inside_speech_transition", "transition_share"):
        v["segments"].pop(k, None)
    old_files["tiny_noaudio__t1.mp4"]["segments"]["cut_share"] = 0.2
    old_round = {
        "suffix": "__old", "manifest": "open_corpus_v2.csv", "files": old_files,
        "cost": {"total_usd": 1.0, "per_media_minute": 0.03},
        "checks": [
            {"check": "Boundaries inside speech, 10% or fewer", "status": "pass",
             "files": [{"file": "film__t1.mp4", "result": True, "why": "0 of 1"},
                       {"file": "long_news__t1.mp4", "result": True, "why": "0 of 1"}]},
            {"check": "Boundaries snap to cuts (many-shot clips)", "status": "fail",
             "files": [{"file": "tiny_noaudio__t1.mp4", "result": False, "why": "cut share 0.2"}]},
        ],
    }

    # New round: many-shot clip now passes via transition_share; film fails fallback check (2/10).
    new_files = copy.deepcopy(build_fixture_files(include_fail=False))
    new_files["tiny_noaudio__t1.mp4"]["segments"].update({"cut_share": 0.2, "transition_share": 0.6})
    new_files["film__t1.mp4"]["segments"].update({
        "boundaries": 10, "inside_own_utterance": [1.0, 2.0, 3.0],
        "inside_speech_fallback": [1.0, 2.0], "inside_speech_transition": [3.0],
    })
    new_round = self._round("__new", new_files)

    out = compare_rounds.compare_rounds(old_round, new_round)
    by_chk = {c["check"]: c for c in out["checks"]}
    # Both renamed checks resolve against the old baseline names (real status, NOT None!).
    self.assertEqual(by_chk["Fallback boundaries inside speech, 10% or fewer"]["baseline"], "pass")
    self.assertEqual(by_chk["Fallback boundaries inside speech, 10% or fewer"]["new"], "fail")
    self.assertTrue(any("Fallback boundaries inside speech, 10% or fewer': pass -> fail" in r
                        for r in out["regressions"]), out["regressions"])
    self.assertEqual(by_chk["Boundaries snap to shot transitions (many-shot clips)"]["baseline"], "fail")
    self.assertEqual(by_chk["Boundaries snap to shot transitions (many-shot clips)"]["new"], "pass")
    # Gate falls back to inside_own_utterance; transition share is still reported for new round.
    self.assertEqual(out["inside_speech_share"]["metric"], "inside_own_utterance")
    self.assertIsNone(out["inside_speech_transition_share"]["baseline"])
    self.assertEqual(out["inside_speech_transition_share"]["new"], round(1 / 11, 3))
    t01_row = next(r for r in out["files"] if r["id"] == "t01")
    self.assertEqual(t01_row["inside_speech_fallback"], (None, "2/10"))

  def test_mismatched_subsets_intersect_both_sides(self):
    base = self._round("__a", build_fixture_files(include_fail=False))
    # New round includes t05 (failed transcript) which is NOT in baseline.
    new = self._round("__b", build_fixture_files(include_fail=True))
    out = compare_rounds.compare_rounds(base, new)
    self.assertEqual(out["files_only_in_new"], ["t05"])
    self.assertTrue(any("only in new round" in w for w in out["warnings"]))
    # On the 4 shared files, all checks still pass -> no false regression from the unshared file.
    tr_chk = next(c for c in out["checks"] if c["check"] == "Transcripts complete on speech files")
    self.assertEqual(tr_chk["baseline"], "pass")
    self.assertEqual(tr_chk["new"], "pass")
    self.assertEqual(tr_chk["new_all_files"], "fail")

  def test_segment_integrity_and_cost_warnings(self):
    base_files = build_fixture_files(include_fail=False)
    base = self._round("__a", base_files, cost={"total_usd": 1.0, "per_media_minute": 0.03})
    new_files = copy.deepcopy(base_files)
    new_files["film__t1.mp4"]["segments"]["first_start_ms"] = 250
    del new_files["nospeech__t1.mp4"]["segments"]
    new = self._round("__b", new_files, cost={"error": "timeout", "total_usd": None, "per_media_minute": None})
    out = compare_rounds.compare_rounds(base, new)
    self.assertTrue(any("t01: segment integrity issues" in r for r in out["regressions"]), out["regressions"])
    self.assertTrue(any("t03: segments present -> missing" in r for r in out["regressions"]), out["regressions"])
    self.assertTrue(any("new cost lookup failed" in w for w in out["warnings"]), out["warnings"])
    self.assertFalse(any("cost per media minute" in r for r in out["regressions"]))


class ShellAndCorpusTests(unittest.TestCase):
  def test_shell_scripts_syntax(self):
    for script in (os.path.join(SCRIPTS_DIR, "run_round.sh"), os.path.join(CORPUS_DIR, "get_open_corpus.sh")):
      p = subprocess.run(["bash", "-n", script], capture_output=True, text=True)
      self.assertEqual(p.returncode, 0, f"bash -n failed for {script}: {p.stderr}")

  def test_run_round_plan_non_negative_and_suffix_validation(self):
    run_sh = os.path.join(SCRIPTS_DIR, "run_round.sh")
    for s, want_copy in (("smoke", "about 0 min"), ("pr", "about 10 min"), ("release", "about 24 min")):
      env = {**os.environ, "SET": s}
      p = subprocess.run(["bash", run_sh, "plan"], env=env, capture_output=True, text=True)
      self.assertEqual(p.returncode, 0, p.stderr)
      self.assertNotIn("-0 min", p.stdout)
      self.assertIn(want_copy, p.stdout, f"SET={s}: {p.stdout}")

    # Invalid suffix rejected on copy and status too (not only preflight).
    for cmd in ("preflight", "copy", "status"):
      env = {**os.environ, "SOURCE": "gs://b/c", "SUFFIX": "bad_suffix", "PROJECT": "p", "HIRES": "h", "LOWRES": "l"}
      p = subprocess.run(["bash", run_sh, cmd], env=env, capture_output=True, text=True)
      self.assertEqual(p.returncode, 2, f"{cmd} accepted invalid suffix: {p.stdout} {p.stderr}")

  def test_corpus_manifests_valid_and_no_charade_links(self):
    v1_path = os.path.join(CORPUS_DIR, "open_corpus_v1.csv")
    v2_path = os.path.join(CORPUS_DIR, "open_corpus_v2.csv")
    for name in os.listdir(CORPUS_DIR):
      p = os.path.join(CORPUS_DIR, name)
      if not os.path.isfile(p):
        continue
      with open(p, encoding="utf-8") as fh:
        txt = fh.read().lower()
      self.assertNotIn("archive.org/download/charade", txt, f"Charade download link found in {name}")
      self.assertNotIn("archive.org/details/charade", txt, f"Charade details link found in {name}")

    v1_ids = set()
    for path, allow_empty_url in ((v1_path, {"ia05"}), (v2_path, set())):
      with open(path, newline="", encoding="utf-8") as fh:
        rows = list(csv.DictReader(fh))
      ids = [r["id"] for r in rows]
      files = [r["file"] for r in rows]
      stems = [os.path.splitext(f)[0] for f in files]
      self.assertEqual(len(ids), len(set(ids)), f"duplicate id in {path}")
      self.assertEqual(len(files), len(set(files)), f"duplicate file in {path}")
      self.assertEqual(len(stems), len(set(stems)), f"duplicate stem in {path}")
      for r in rows:
        self.assertRegex(r["sha256"], r"^[0-9a-f]{64}$", f"bad sha256 on {r['id']}")
        self.assertGreater(int(r["bytes"]), 0)
        self.assertGreater(float(r["duration_s"]), 0)
        if r["id"] in allow_empty_url:
          self.assertEqual(r["url"], "")
          self.assertEqual(r["source_page"], "")
        else:
          self.assertTrue(r["url"].startswith("https://"), f"non-HTTPS url on {r['id']}")
      if path == v1_path:
        v1_ids = set(ids)
      else:
        for r in rows:
          self.assertIn(r["tier"], ("clean", "hard_case"))
          if r["twin_of"]:
            self.assertIn(r["twin_of"], ids)
          if r["replaces"]:
            self.assertIn(r["replaces"], v1_ids)

  def test_get_open_corpus_empty_url_and_override_and_trailing_slash(self):
    script = os.path.join(CORPUS_DIR, "get_open_corpus.sh")
    with tempfile.TemporaryDirectory() as td:
      src_file = os.path.join(td, "sample.bin")
      data = b"hello open corpus\n"
      with open(src_file, "wb") as fh:
        fh.write(data)
      sha = hashlib.sha256(data).hexdigest()

      man = os.path.join(td, "man.csv")
      with open(man, "w", newline="", encoding="utf-8") as fh:
        w = csv.writer(fh)
        w.writerow(["id", "sets", "file", "url", "bytes", "sha256"])
        w.writerow(["x1", "smoke", "sample.bin", "", str(len(data)), sha])

      dest = os.path.join(td, "out")
      log = os.path.join(td, "log.tsv")
      # 1. Blank origin URL without override -> logs NO_URL and exits 1 cleanly (no curl error).
      p1 = subprocess.run(["bash", script, man, dest + "/"], env={**os.environ, "SET": "smoke", "LOG": log},
                          capture_output=True, text=True)
      self.assertEqual(p1.returncode, 1)
      self.assertIn("NO_URL", p1.stdout)
      self.assertNotIn("//sample.bin", p1.stdout)

      # 2. Supplying URL_OVERRIDES fetches via file://, checks pinned SHA-256, and strips trailing slash on DEST.
      ov = os.path.join(td, "overrides.local.tsv")
      with open(ov, "w", encoding="utf-8") as fh:
        fh.write(f"x1\tfile://{src_file}\n")
      p2 = subprocess.run(
          ["bash", script, man, dest + "/"],
          env={**os.environ, "SET": "smoke", "LOG": log, "URL_OVERRIDES": ov},
          capture_output=True, text=True,
      )
      self.assertEqual(p2.returncode, 0, f"stdout={p2.stdout}\nstderr={p2.stderr}")
      self.assertTrue(os.path.exists(os.path.join(dest, "sample.bin")))
      self.assertNotIn("//sample.bin", p2.stdout)


if __name__ == "__main__":
  unittest.main()
