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
"""Offline unit tests for scripts/list_models.sh."""

import pathlib
import subprocess
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).resolve().parent / "list_models.sh"
REPO_ROOT = SCRIPT.parents[4]


def run_list_models(*args):
    return subprocess.run(
        ["bash", str(SCRIPT), *args],
        capture_output=True,
        text=True,
        check=False,
    )


def make_fixture_repo(root: pathlib.Path, *, env_toml: str, scorer_py: str | None = None):
    (root / "configs").mkdir(parents=True, exist_ok=True)
    (root / "configs" / ".env.toml").write_text(env_toml, encoding="utf-8")

    (root / "analyze" / "steps" / "analysis").mkdir(parents=True, exist_ok=True)
    (root / "analyze" / "steps" / "analysis" / "step.go").write_text(
        'package main\n'
        '// Comment mentioning "comment-only" and "unused-emb" must not count as active.\n'
        '/* Block comment mentioning "block-comment-role" must not count either. */\n'
        'const activeRole = "active-flash"\n'
        'func f() { _ = cfg.Transcription.Model }\n',
        encoding="utf-8",
    )

    (root / "pkg" / "cloud").mkdir(parents=True, exist_ok=True)
    (root / "pkg" / "cloud" / "state.go").write_text(
        'package cloud\n'
        'var loc = ClientConfig{Location: "global"}\n'
        'var emb = models["multi-lingual"]\n',
        encoding="utf-8",
    )

    (root / "tools" / "reembed").mkdir(parents=True, exist_ok=True)
    (root / "tools" / "reembed" / "main.go").write_text(
        'package main\n'
        'var d = "gemini-embedding-2"\n'
        'var l = flag("location", "global")\n',
        encoding="utf-8",
    )

    if scorer_py is not None:
        scorer_dir = root / ".agents" / "skills" / "evaluate-pipeline-quality" / "scripts"
        scorer_dir.mkdir(parents=True, exist_ok=True)
        (scorer_dir / "score_round.py").write_text(scorer_py, encoding="utf-8")


BASE_ENV = """
[transcription]
enabled = true
model = "gemini-3.5-transcribe"
max_chunk_seconds = 840

[agent_models.active-flash]
model = "gemini-3.8-flash"
temperature = 0.8
max_tokens = 65535

[agent_models.comment-only]
model = "gemini-3.8-flash"
temperature = 0.2
max_tokens = 65535

[agent_models.block-comment-role]
model = "gemini-3.8-flash"
temperature = 0.2
max_tokens = 65535

[embedding_models.multi-lingual]
model = "gemini-embedding-2"
output_dimensionality = 768

[embedding_models.unused-emb]
model = "gemini-embedding-2"
output_dimensionality = 768
"""

BASE_SCORER = (
    'PRICES = {\n'
    '    "gemini-3.5-transcribe": (2.0, 12.0),\n'
    '    "gemini-3.8-flash": (0.75, 3.75),\n'
    '    "gemini-embedding-2": (0.20, 0.0),\n'
    '}\n'
)


class ListModelsTest(unittest.TestCase):
    def test_help_flag_exits_zero_with_usage(self):
        proc = run_list_models("--help")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("Usage:", proc.stdout)
        self.assertIn("--override PATH", proc.stdout)

    def test_missing_flag_values_and_unknown_arg_exit_two(self):
        for args in (["--repo"], ["--config"], ["--override"], ["--bogus"]):
            with self.subTest(args=args):
                proc = run_list_models(*args)
                self.assertEqual(proc.returncode, 2)
                self.assertIn("ERROR:", proc.stderr)
                self.assertIn("Usage:", proc.stderr)

    def test_active_vs_unused_roles_and_comment_exclusion(self):
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            make_fixture_repo(root, env_toml=BASE_ENV, scorer_py=BASE_SCORER)
            proc = run_list_models("--repo", str(root))
            self.assertEqual(proc.returncode, 0, proc.stderr)
            out = proc.stdout

            # const activeRole = "active-flash" is active; comment-only roles are UNUSED.
            self.assertIn("[agent_models.active-flash  ]", out)
            self.assertRegex(out, r"\[agent_models\.active-flash\s+\].*callers=analyze/steps/analysis/step\.go")
            self.assertRegex(out, r"\[agent_models\.comment-only\s+\].*callers=UNUSED in runtime Go")
            self.assertRegex(out, r"\[agent_models\.block-comment-role\].*callers=UNUSED in runtime Go")
            self.assertRegex(out, r"\[embedding_models\.multi-lingual\].*callers=pkg/cloud/state\.go")
            self.assertRegex(out, r"\[embedding_models\.unused-emb\s+\].*callers=UNUSED in runtime Go")

            # Hard-coded runtime literals & locations detected; PRICES clean.
            self.assertIn("tools/reembed/main.go:2:", out)
            self.assertIn("pkg/cloud/state.go:2:", out)
            self.assertIn("PRICES entries: 3", out)
            self.assertNotIn("WARN: configured model(s) missing from PRICES", out)

    def test_override_merges_and_warns_on_missing_prices(self):
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            make_fixture_repo(root, env_toml=BASE_ENV, scorer_py=BASE_SCORER)
            override = root / "override.toml"
            override.write_text(
                '[agent_models.active-flash]\nmodel = "gemini-9.9-canary"\n',
                encoding="utf-8",
            )
            proc = run_list_models("--repo", str(root), "--override", str(override))
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIn("model=gemini-9.9-canary", proc.stdout)
            # Deep merge preserves other fields from base config.
            self.assertIn("temp=0.8", proc.stdout)
            self.assertIn(
                "WARN: configured model(s) missing from PRICES: gemini-9.9-canary",
                proc.stdout,
            )

    def test_malformed_toml_and_malformed_scorer_exit_one_cleanly(self):
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            make_fixture_repo(root, env_toml="[broken\n", scorer_py=BASE_SCORER)
            proc = run_list_models("--repo", str(root))
            self.assertEqual(proc.returncode, 1)
            self.assertIn("ERROR: failed to parse TOML file", proc.stderr)
            self.assertNotIn("Traceback", proc.stderr)

        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            make_fixture_repo(root, env_toml=BASE_ENV, scorer_py=BASE_SCORER)
            bad_override = root / "bad.toml"
            bad_override.write_text("not = [valid\n", encoding="utf-8")
            proc = run_list_models("--repo", str(root), "--override", str(bad_override))
            self.assertEqual(proc.returncode, 1)
            self.assertIn("ERROR: failed to parse TOML file", proc.stderr)
            self.assertNotIn("Traceback", proc.stderr)

        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            make_fixture_repo(root, env_toml=BASE_ENV, scorer_py="def broken(:\n")
            proc = run_list_models("--repo", str(root))
            self.assertEqual(proc.returncode, 1)
            self.assertIn("ERROR: failed to parse", proc.stderr)
            self.assertNotIn("Traceback", proc.stderr)

    def test_missing_config_exits_one(self):
        with tempfile.TemporaryDirectory() as td:
            proc = run_list_models("--repo", td, "--config", str(pathlib.Path(td) / "nope.toml"))
            self.assertEqual(proc.returncode, 1)
            self.assertIn("ERROR: config file not found", proc.stderr)

    def test_real_checkout_inventory(self):
        proc = run_list_models("--repo", str(REPO_ROOT))
        self.assertEqual(proc.returncode, 0, proc.stderr)
        for want in (
            "[transcription]",
            "[agent_models.creative-flash",
            "UNUSED in runtime Go",
            "pkg/cloud/state.go:",
            "PRICES entries:",
        ):
            self.assertIn(want, proc.stdout)
        prices_section = proc.stdout.split("=== score_round.py PRICES coverage ===")[1]
        self.assertNotIn("WARN: configured model(s) missing from PRICES", prices_section)
        skills_section = proc.stdout.split("=== Hard-coded model literals (skills / scripts) ===")[1].split("\n===")[0]
        self.assertNotIn("test_list_models.py", skills_section)


if __name__ == "__main__":
    unittest.main()
