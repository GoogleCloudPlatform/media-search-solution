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
"""Offline unit tests for scripts/lint_config.sh and config_reference.md parity."""

import pathlib
import re
import subprocess
import tempfile
import tomllib
import unittest

SCRIPT = pathlib.Path(__file__).resolve().parent / "lint_config.sh"
SKILL_DIR = SCRIPT.parent.parent
REPO_ROOT = SCRIPT.parents[4]
SHIPPED_ENV = REPO_ROOT / "configs" / ".env.toml"
CONFIG_GO = REPO_ROOT / "pkg" / "cloud" / "config.go"
CONFIG_REF = SKILL_DIR / "references" / "config_reference.md"


def run_lint(*args, env=None):
    return subprocess.run(
        ["bash", str(SCRIPT), *args],
        capture_output=True,
        text=True,
        check=False,
        env=env,
    )


def parse_go_struct_tags(path: pathlib.Path, struct_names: tuple[str, ...]) -> dict[str, set[str]]:
    src = path.read_text(encoding="utf-8")
    out: dict[str, set[str]] = {}
    cur = None
    depth = 0
    struct_re = re.compile(r"^\s*type\s+([A-Za-z_][A-Za-z0-9_]*)\s+struct\s*\{")
    field_re = re.compile(r'^\s*[A-Za-z_][A-Za-z0-9_]*\s+(\[\][A-Za-z0-9_]+|[A-Za-z0-9_]+)\s+`[^`]*\btoml:"([^",]+)')
    for raw_line in src.splitlines():
        if cur is None:
            m = struct_re.match(raw_line)
            if m and m.group(1) in struct_names:
                cur = m.group(1)
                out[cur] = set()
                depth = raw_line.count("{") - raw_line.count("}")
                if depth <= 0:
                    cur = None
            continue
        code = raw_line.split("//", 1)[0]
        if depth == 1:
            fm = field_re.match(raw_line)
            if fm:
                out[cur].add(fm.group(2))
        depth += code.count("{") - code.count("}")
        if depth <= 0:
            cur = None
    return out


class LintConfigTest(unittest.TestCase):
    def setUp(self):
        self.base_text = SHIPPED_ENV.read_text(encoding="utf-8")

    def _run_with_modified_toml(self, text: str, extra_args: tuple[str, ...] = ()):
        with tempfile.TemporaryDirectory() as td:
            p = pathlib.Path(td) / ".env.toml"
            p.write_text(text, encoding="utf-8")
            return run_lint(*extra_args, str(p))

    def test_help_and_cli_arg_errors(self):
        proc = run_lint("--help")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("Usage:", proc.stdout)

        for args in (["--config-go"], ["--bogus"], ["a", "b", "c"]):
            with self.subTest(args=args):
                proc = run_lint(*args)
                self.assertEqual(proc.returncode, 2)
                self.assertIn("ERROR:", proc.stderr)
                self.assertIn("Usage:", proc.stderr)

    def test_shipped_env_toml_lints_cleanly(self):
        proc = run_lint(str(SHIPPED_ENV))
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertIn("0 error(s)", proc.stdout)

    def test_invalid_toml_exits_one(self):
        proc = self._run_with_modified_toml("[broken\n")
        self.assertEqual(proc.returncode, 1)
        self.assertIn("TOML parse error", proc.stdout)

    def test_missing_prompt_template_table_exits_one(self):
        text = self.base_text.replace(
            'types = ["trailer", "sports"]',
            'types = ["trailer", "sports", "doc"]',
        )
        proc = self._run_with_modified_toml(text)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("missing [prompt_templates.doc]", proc.stdout)

    def test_missing_default_type_exits_one(self):
        text = self.base_text.replace('default_type = "trailer"', 'default_type = "missing"')
        proc = self._run_with_modified_toml(text)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("default_type 'missing' is not listed", proc.stdout)

    def test_unknown_template_variable_exits_one(self):
        text = self.base_text.replace("{{ .VIDEO_LENGTH }}", "{{ .NO_SUCH_VAR }}", 1)
        proc = self._run_with_modified_toml(text)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("unknown template variable '{{ .NO_SUCH_VAR }}'", proc.stdout)

    def test_transcription_max_chunk_over_900_exits_one(self):
        text = self.base_text.replace("max_chunk_seconds = 840", "max_chunk_seconds = 1000")
        proc = self._run_with_modified_toml(text)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("exceeds the 900 s", proc.stdout)

    def test_unquoted_scene_threshold_exits_one(self):
        text = self.base_text.replace('scene_threshold = "0.3"', "scene_threshold = 0.3")
        proc = self._run_with_modified_toml(text)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("[segmentation].scene_threshold has type float, expected str", proc.stdout)

    def test_silence_noise_db_zero_warns(self):
        text = self.base_text.replace("silence_noise_db = -35", "silence_noise_db = 0")
        proc = self._run_with_modified_toml(text)
        self.assertEqual(proc.returncode, 0, proc.stdout)
        self.assertIn("WARN:", proc.stdout)
        self.assertIn("silence_noise_db=0", proc.stdout)

    def test_substring_shadowing_in_content_types_warns(self):
        extra = (
            '\n[prompt_templates.news]\n'
            'system_instructions = "s"\n'
            'summary = "{{ .VIDEO_LENGTH }} {{ .EXAMPLE_JSON }}"\n'
            'segment = "{{ .TIME_START }} {{ .TIME_END }} {{ .EXAMPLE_JSON }}"\n'
            '\n[prompt_templates.news_report]\n'
            'system_instructions = "s"\n'
            'summary = "{{ .VIDEO_LENGTH }} {{ .EXAMPLE_JSON }}"\n'
            'segment = "{{ .TIME_START }} {{ .TIME_END }} {{ .EXAMPLE_JSON }}"\n'
        )
        text = self.base_text.replace(
            'types = ["trailer", "sports"]',
            'types = ["news", "news_report"]',
        ).replace('default_type = "trailer"', 'default_type = "news"') + extra
        proc = self._run_with_modified_toml(text)
        self.assertEqual(proc.returncode, 0, proc.stdout)
        self.assertIn("is a substring of later 'news_report'", proc.stdout)

    def test_go_schema_type_mismatches_exit_one(self):
        cases = [
            ("float for int", "silence_noise_db = -35", "silence_noise_db = -35.5", "expected int"),
            ("bool for int", "window_seconds = 300", "window_seconds = true", "expected int"),
            ("string for []string", "language_codes = []", 'language_codes = "es"', "expected list[str]"),
            ("int for bool", "diarization = true", "diarization = 1", "expected bool"),
        ]
        for label, old, new, expected_msg in cases:
            with self.subTest(case=label):
                proc = self._run_with_modified_toml(self.base_text.replace(old, new, 1))
                self.assertEqual(proc.returncode, 1, proc.stdout)
                self.assertIn(expected_msg, proc.stdout)
                self.assertIn("would fail to decode at startup", proc.stdout)

    def test_non_finite_scene_threshold_exits_one(self):
        for bad in ('"NaN"', '"inf"', '"-Infinity"'):
            with self.subTest(value=bad):
                text = self.base_text.replace('scene_threshold = "0.3"', f"scene_threshold = {bad}")
                proc = self._run_with_modified_toml(text)
                self.assertEqual(proc.returncode, 1, proc.stdout)
                self.assertIn("must be a finite float", proc.stdout)

    def test_empty_content_type_entry_exits_one(self):
        text = self.base_text.replace('types = ["trailer", "sports"]', 'types = ["trailer", ""]')
        proc = self._run_with_modified_toml(text)
        self.assertEqual(proc.returncode, 1, proc.stdout)
        self.assertIn("must be a non-empty string", proc.stdout)

    def test_missing_or_empty_creative_flash_exits_one(self):
        no_cf = self.base_text.replace("[agent_models.creative-flash]", "[agent_models.other-flash]")
        proc = self._run_with_modified_toml(no_cf)
        self.assertEqual(proc.returncode, 1, proc.stdout)
        self.assertIn('[agent_models."creative-flash"] is missing', proc.stdout)

        empty_sys = re.sub(
            r'(\[agent_models\.creative-flash\].*?system_instructions\s*=\s*)""".*?"""',
            r'\1""',
            self.base_text,
            count=1,
            flags=re.DOTALL,
        )
        proc = self._run_with_modified_toml(empty_sys)
        self.assertEqual(proc.returncode, 1, proc.stdout)
        self.assertIn('[agent_models."creative-flash"].system_instructions must be non-empty', proc.stdout)

    def test_malformed_templates_exit_one(self):
        cases = [
            ("close before open", "}}{{", "before a matching"),
            ("nested open", "{{ {{ .VIDEO_LENGTH }} }}", "nested"),
            ("empty action", "{{ }}", "empty template action"),
            ("unclosed if", "{{ if .CATEGORIES }}missing end", "unclosed template block"),
            ("stray end", "{{ end }}", "without a matching opening block"),
        ]
        for label, bad_snippet, expected_msg in cases:
            with self.subTest(case=label):
                text = self.base_text.replace("{{ .VIDEO_LENGTH }}", bad_snippet, 1)
                proc = self._run_with_modified_toml(text)
                self.assertEqual(proc.returncode, 1, proc.stdout)
                self.assertIn(expected_msg, proc.stdout)

    def test_unparsable_go_schema_fails_closed(self):
        with tempfile.TemporaryDirectory() as td:
            bad_go = pathlib.Path(td) / "config.go"
            bad_go.write_text("package cloud\n// no structs here\n", encoding="utf-8")
            proc = run_lint("--config-go", str(bad_go), str(SHIPPED_ENV))
            self.assertEqual(proc.returncode, 1)
            self.assertIn("schema load failed", proc.stdout)

    def test_config_reference_parity_with_go_and_env_toml(self):
        ref_text = CONFIG_REF.read_text(encoding="utf-8")
        env = tomllib.loads(self.base_text)
        tags = parse_go_struct_tags(
            CONFIG_GO,
            ("Transcription", "Segmentation", "ContentType", "PromptTemplates", "Category"),
        )

        # Every struct tag in Go must appear in config_reference.md.
        for struct_name, keys in tags.items():
            self.assertTrue(keys, f"failed to parse tags for {struct_name}")
            for key in sorted(keys):
                with self.subTest(struct=struct_name, key=key):
                    self.assertIn(f"`{key}`", ref_text, f"{struct_name}.{key} missing from config_reference.md")

        # Parse Section 4 ([transcription]) and Section 5 ([segmentation]) default tables and verify values match .env.toml.
        def parse_table_defaults(heading: str) -> dict[str, str]:
            sec = ref_text.split(heading, 1)[1].split("\n## ", 1)[0]
            defaults: dict[str, str] = {}
            for line in sec.splitlines():
                if not line.startswith("| `"):
                    continue
                cols = [c.strip() for c in line.strip("|").split("|")]
                if len(cols) >= 2:
                    defaults[cols[0].strip("`")] = cols[1]
            return defaults

        tr_defaults = parse_table_defaults("## 4. `[transcription]` settings")
        self.assertEqual(set(tr_defaults), tags["Transcription"])
        for key, val in env["transcription"].items():
            if key == "model":
                # Prose intentionally avoids pinning model versions.
                self.assertNotIn("gemini-", tr_defaults[key].lower())
                continue
            expected_str = str(val).lower() if isinstance(val, bool) else str(val)
            with self.subTest(section="transcription", key=key):
                self.assertIn(expected_str, tr_defaults[key])

        seg_defaults = parse_table_defaults("## 5. `[segmentation]` settings")
        self.assertEqual(set(seg_defaults), tags["Segmentation"])
        for key, val in env["segmentation"].items():
            expected_str = f'"{val}"' if isinstance(val, str) else str(val)
            with self.subTest(section="segmentation", key=key):
                self.assertIn(expected_str, seg_defaults[key])


if __name__ == "__main__":
    unittest.main()
