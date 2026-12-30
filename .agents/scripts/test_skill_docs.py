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
"""Generic offline doc validator for agent skills under .agents/skills/.

Validates SKILL.md YAML frontmatter, runs `bash -n` on every fenced bash/sh
snippet (and any .sh scripts under scripts/), compiles every fenced or embedded
Python snippet (and any .py scripts under scripts/) in SKILL.md, TEST.md, and
references/*.md, and flags drifted file:line citations or internal tokens.

Set SKILL_DIR=.agents/skills/<skill> to validate a single skill directory, or
omit SKILL_DIR to validate every skill directory under .agents/skills/.
"""

import os
import pathlib
import re
import subprocess
import sys
import types
import unittest
from unittest import mock

try:
    import yaml  # type: ignore
except ModuleNotFoundError:
    yaml = None

AGENTS_DIR = pathlib.Path(__file__).resolve().parent.parent
SKILLS_ROOT = AGENTS_DIR / "skills"
FENCE_OPEN_RE = re.compile(r"^([ \t]*)(`{3,})([A-Za-z0-9_-]*)\s*$")
HEREDOC_PY_RE = re.compile(
    r"python3?\b[^\n]*<<-?\s*(['\"]?)([A-Za-z_][A-Za-z0-9_]*)\1[^\n]*\n(.*?)\n[ \t]*\2(?:\n|$)",
    re.DOTALL,
)
INLINE_PY_SINGLE_RE = re.compile(r"python3?\b[^\n]*?-c\s+'((?:[^'\\]|\\.)*)'", re.DOTALL)
INLINE_PY_MARKER_RE = re.compile(r"python3?\b[^\n]*(?:-c\s|<<)")
LINE_CITE_RE = re.compile(r"\b[A-Za-z0-9_./-]+\.(?:go|py|tf|sh|toml):[0-9]+(?:-[0-9]+)?\b")
FORBIDDEN_RE = re.compile(r"(?<![A-Za-z0-9_-])(?:TAG=|CONV=)|(?i:corp\.google\.com|g3doc/)")


def target_skill_dirs() -> list[pathlib.Path]:
    env = os.environ.get("SKILL_DIR")
    if env:
        return [pathlib.Path(env).resolve()]
    if not SKILLS_ROOT.is_dir():
        return []
    return sorted(p for p in SKILLS_ROOT.iterdir() if p.is_dir() and (p / "SKILL.md").is_file())


def parse_frontmatter(text: str) -> dict[str, str]:
    """Strictly parse simple YAML frontmatter (name, description, etc.) without third-party deps."""
    lines = text.splitlines()
    if not lines or lines[0].strip() != "---":
        raise ValueError("SKILL.md must start with a '---' YAML frontmatter delimiter")
    end_idx = None
    for idx in range(1, len(lines)):
        if lines[idx].strip() == "---":
            end_idx = idx
            break
    if end_idx is None:
        raise ValueError("SKILL.md frontmatter is missing a closing '---' delimiter")

    raw_block = "\n".join(lines[1:end_idx])
    if yaml is not None:
        try:
            parsed_yaml = yaml.safe_load(raw_block)
        except yaml.YAMLError as exc:
            raise ValueError(f"frontmatter is not valid YAML: {exc}") from exc
        if not isinstance(parsed_yaml, dict):
            raise ValueError("SKILL.md frontmatter must parse as a YAML mapping")

    fields: dict[str, str] = {}
    for lineno, line in enumerate(lines[1:end_idx], start=2):
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        if line[0].isspace():
            raise ValueError(f"frontmatter line {lineno}: unexpected indentation")
        if ":" not in line:
            raise ValueError(f"frontmatter line {lineno}: expected 'key: value'")
        key, raw_val = line.split(":", 1)
        key = key.strip()
        val = raw_val.strip()
        if not key:
            raise ValueError(f"frontmatter line {lineno}: empty key")
        if key in fields:
            raise ValueError(f"frontmatter line {lineno}: duplicate key {key!r}")
        if not val:
            raise ValueError(f"frontmatter line {lineno}: empty value for {key!r}")

        if val[0] == '"':
            if len(val) < 2 or val[-1] != '"':
                raise ValueError(f"frontmatter line {lineno}: unclosed double-quoted scalar")
            inner = val[1:-1]
            if re.search(r'(?<!\\)"', inner):
                raise ValueError(f"frontmatter line {lineno}: unescaped double quote in scalar")
            val = inner.replace('\\"', '"').replace("\\\\", "\\")
        elif val[0] == "'":
            if len(val) < 2 or val[-1] != "'":
                raise ValueError(f"frontmatter line {lineno}: unclosed single-quoted scalar")
            inner = val[1:-1]
            if re.search(r"(?<!')'(?!')", inner):
                raise ValueError(f"frontmatter line {lineno}: unescaped single quote in scalar")
            val = inner.replace("''", "'")
        else:
            # In YAML plain scalars, ': ' or a trailing ':' starts a nested mapping (syntax error).
            if ": " in val or val.endswith(":"):
                raise ValueError(
                    f"frontmatter line {lineno}: unquoted ': ' in plain scalar for {key!r} (quote the value)"
                )
            if " #" in val:
                raise ValueError(
                    f"frontmatter line {lineno}: unquoted ' #' in plain scalar for {key!r} (quote the value)"
                )
        fields[key] = val
    return fields


def validate_skill_frontmatter(skill_dir: pathlib.Path, text: str) -> dict[str, str]:
    fields = parse_frontmatter(text)
    for req in ("name", "description"):
        if not fields.get(req):
            raise ValueError(f"SKILL.md frontmatter missing required key {req!r}")
    if fields["name"] != skill_dir.name:
        raise ValueError(
            f"SKILL.md frontmatter name {fields['name']!r} does not match directory {skill_dir.name!r}"
        )
    desc_low = fields["description"].lower()
    if "use when" not in desc_low:
        raise ValueError("SKILL.md description must say when to use the skill ('Use when ...')")
    if "don't use" not in desc_low and "do not use" not in desc_low:
        raise ValueError("SKILL.md description must say when not to use the skill (\"Don't use ...\")")
    return fields


def extract_fenced_blocks(text: str) -> list[tuple[str, int, str]]:
    """Return [(lang, start_lineno, content)] for every fenced code block in Markdown."""
    blocks: list[tuple[str, int, str]] = []
    lines = text.splitlines()
    i = 0
    while i < len(lines):
        m = FENCE_OPEN_RE.match(lines[i])
        if not m:
            i += 1
            continue
        indent, ticks, lang = m.group(1), m.group(2), m.group(3).lower()
        start_line = i + 2
        body: list[str] = []
        i += 1
        close_re = re.compile(rf"^[ \t]*`{{{len(ticks)},}}[ \t]*$")
        while i < len(lines) and not close_re.match(lines[i]):
            line = lines[i]
            if indent and line.startswith(indent):
                line = line[len(indent):]
            body.append(line)
            i += 1
        if i >= len(lines):
            raise ValueError(f"unclosed fenced code block starting near line {start_line - 1}")
        blocks.append((lang, start_line, "\n".join(body)))
        i += 1
    return blocks


def extract_python_snippets(blocks: list[tuple[str, int, str]]) -> list[tuple[int, str]]:
    """Extract standalone Python fences plus embedded python3 heredocs and -c snippets."""
    snippets: list[tuple[int, str]] = []
    for lang, start_line, content in blocks:
        if lang in ("python", "python3", "py"):
            snippets.append((start_line, content))
        elif lang in ("bash", "sh", "shell"):
            for m in HEREDOC_PY_RE.finditer(content):
                offset = content[: m.start(3)].count("\n")
                snippets.append((start_line + offset, m.group(3)))
            for m in INLINE_PY_SINGLE_RE.finditer(content):
                offset = content[: m.start(1)].count("\n")
                snippets.append((start_line + offset, m.group(1)))
    return snippets


def skill_markdown_files(skill_dir: pathlib.Path) -> list[pathlib.Path]:
    files: list[pathlib.Path] = []
    for name in ("SKILL.md", "TEST.md"):
        p = skill_dir / name
        if p.is_file():
            files.append(p)
    refs_dir = skill_dir / "references"
    if refs_dir.is_dir():
        files.extend(sorted(refs_dir.glob("*.md")))
    return files


def check_bash_syntax(code: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["bash", "-n"],
        input=code,
        capture_output=True,
        text=True,
        check=False,
    )


class SkillDocValidatorSelfTest(unittest.TestCase):
    """Self-tests verifying the validator catches broken frontmatter and snippets."""

    def test_rejects_unquoted_colon_space_in_frontmatter(self):
        bad = (
            "---\n"
            "name: demo\n"
            "description: Handles pipeline: ingesting files. Use when needed. Don't use otherwise.\n"
            "---\n"
        )
        with self.assertRaisesRegex(ValueError, r"frontmatter is not valid YAML|unquoted ': '"):
            validate_skill_frontmatter(pathlib.Path("/tmp/demo"), bad)

    def test_frontmatter_stdlib_fallback_path(self):
        bad = (
            "---\n"
            "name: demo\n"
            "description: Handles pipeline: ingesting files. Use when needed. Don't use otherwise.\n"
            "---\n"
        )
        good = (
            "---\n"
            "name: demo\n"
            'description: "Handles pipeline: ingesting files. Use when needed. Don\'t use otherwise."\n'
            "---\n"
        )
        with mock.patch.object(sys.modules[__name__], "yaml", None):
            with self.assertRaisesRegex(ValueError, "unquoted ': '"):
                validate_skill_frontmatter(pathlib.Path("/tmp/demo"), bad)
            fields = validate_skill_frontmatter(pathlib.Path("/tmp/demo"), good)
            self.assertEqual(fields["name"], "demo")

    def test_frontmatter_pyyaml_path(self):
        bad = (
            "---\n"
            "name: demo\n"
            "description: Handles pipeline: ingesting files. Use when needed. Don't use otherwise.\n"
            "---\n"
        )
        good = (
            "---\n"
            "name: demo\n"
            'description: "Handles pipeline: ingesting files. Use when needed. Don\'t use otherwise."\n'
            "---\n"
        )
        if yaml is not None:
            with self.assertRaisesRegex(ValueError, "frontmatter is not valid YAML"):
                validate_skill_frontmatter(pathlib.Path("/tmp/demo"), bad)
            fields = validate_skill_frontmatter(pathlib.Path("/tmp/demo"), good)
            self.assertEqual(fields["name"], "demo")
            return

        class FakeYAMLError(Exception):
            pass

        def fake_safe_load(raw: str):
            if "pipeline: ingesting" in raw and '"Handles pipeline:' not in raw:
                raise FakeYAMLError("mapping values are not allowed here")
            return {"name": "demo", "description": "ok"}

        fake_yaml = types.SimpleNamespace(YAMLError=FakeYAMLError, safe_load=fake_safe_load)
        with mock.patch.object(sys.modules[__name__], "yaml", fake_yaml):
            with self.assertRaisesRegex(ValueError, "frontmatter is not valid YAML"):
                validate_skill_frontmatter(pathlib.Path("/tmp/demo"), bad)
            fields = validate_skill_frontmatter(pathlib.Path("/tmp/demo"), good)
            self.assertEqual(fields["name"], "demo")

    def test_accepts_quoted_colon_space_in_frontmatter(self):
        good = (
            "---\n"
            "name: demo\n"
            'description: "Handles pipeline: ingesting files. Use when needed. Don\'t use otherwise."\n'
            "---\n"
        )
        fields = validate_skill_frontmatter(pathlib.Path("/tmp/demo"), good)
        self.assertEqual(fields["name"], "demo")
        self.assertIn("pipeline: ingesting", fields["description"])

    def test_rejects_missing_use_when_or_dont_use(self):
        no_use_when = "---\nname: demo\ndescription: Does stuff. Don't use for X.\n---\n"
        with self.assertRaisesRegex(ValueError, "Use when"):
            validate_skill_frontmatter(pathlib.Path("/tmp/demo"), no_use_when)
        no_dont_use = "---\nname: demo\ndescription: Does stuff. Use when doing Y.\n---\n"
        with self.assertRaisesRegex(ValueError, "Don't use"):
            validate_skill_frontmatter(pathlib.Path("/tmp/demo"), no_dont_use)

    def test_detects_broken_bash_and_python_snippets(self):
        proc = check_bash_syntax("if true; then\n  echo missing fi\n")
        self.assertNotEqual(proc.returncode, 0)
        with self.assertRaises(SyntaxError):
            compile("def broken(:\n", "<snippet>", "exec")


class SkillDocsTest(unittest.TestCase):
    """Validates target skill frontmatter, shell blocks, Python snippets, and docs."""

    def setUp(self):
        self.skill_dirs = target_skill_dirs()
        self.assertTrue(self.skill_dirs, "no skill directories found to validate")

    def test_skill_frontmatter_is_valid(self):
        for skill_dir in self.skill_dirs:
            with self.subTest(skill=skill_dir.name):
                skill_md = skill_dir / "SKILL.md"
                self.assertTrue(skill_md.is_file(), f"missing {skill_md}")
                validate_skill_frontmatter(skill_dir, skill_md.read_text(encoding="utf-8"))

    def test_bash_snippets_and_scripts_pass_bash_n(self):
        for skill_dir in self.skill_dirs:
            checked = 0
            for path in skill_markdown_files(skill_dir):
                blocks = extract_fenced_blocks(path.read_text(encoding="utf-8"))
                for lang, start_line, code in blocks:
                    if lang not in ("bash", "sh", "shell"):
                        continue
                    checked += 1
                    with self.subTest(skill=skill_dir.name, file=path.name, line=start_line):
                        proc = check_bash_syntax(code)
                        self.assertEqual(
                            proc.returncode,
                            0,
                            f"bash -n failed for {path}:{start_line}:\n{proc.stderr}",
                        )
            scripts_dir = skill_dir / "scripts"
            if scripts_dir.is_dir():
                for sh in sorted(scripts_dir.glob("*.sh")):
                    checked += 1
                    with self.subTest(skill=skill_dir.name, script=sh.name):
                        proc = subprocess.run(["bash", "-n", str(sh)], capture_output=True, text=True, check=False)
                        self.assertEqual(proc.returncode, 0, f"bash -n failed for {sh}:\n{proc.stderr}")
            self.assertGreater(checked, 0, f"expected at least one bash snippet or script under {skill_dir}")

    def test_python_snippets_compile(self):
        for skill_dir in self.skill_dirs:
            compiled = 0
            expects_inline = False
            for path in skill_markdown_files(skill_dir):
                text = path.read_text(encoding="utf-8")
                blocks = extract_fenced_blocks(text)
                for lang, _, code in blocks:
                    if lang in ("python", "python3", "py") or (
                        lang in ("bash", "sh", "shell") and INLINE_PY_MARKER_RE.search(code)
                    ):
                        expects_inline = True
                for start_line, snippet in extract_python_snippets(blocks):
                    compiled += 1
                    with self.subTest(skill=skill_dir.name, file=path.name, line=start_line):
                        compile(snippet, f"{path.name}:{start_line}", "exec")
            scripts_dir = skill_dir / "scripts"
            if scripts_dir.is_dir():
                for py in sorted(scripts_dir.glob("*.py")):
                    compiled += 1
                    with self.subTest(skill=skill_dir.name, script=py.name):
                        compile(py.read_text(encoding="utf-8"), str(py), "exec")
            if expects_inline:
                self.assertGreater(compiled, 0, f"found inline python3 snippet under {skill_dir} but extracted 0")

    def test_no_line_citations_or_internal_tokens(self):
        for skill_dir in self.skill_dirs:
            for path in skill_markdown_files(skill_dir):
                text = path.read_text(encoding="utf-8")
                with self.subTest(skill=skill_dir.name, file=path.name):
                    self.assertEqual(LINE_CITE_RE.findall(text), [], f"found file:line citations in {path}")
                    self.assertEqual(FORBIDDEN_RE.findall(text), [], f"found forbidden token in {path}")


if __name__ == "__main__":
    unittest.main()
