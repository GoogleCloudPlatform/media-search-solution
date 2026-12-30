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
"""Offline unit tests for scripts/preflight.sh."""

import os
import pathlib
import re
import stat
import subprocess
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).resolve().parent / "preflight.sh"
REPO_ROOT = SCRIPT.parents[4]
SHIPPED_ENV = REPO_ROOT / "configs" / ".env.toml"
EXAMPLE_TFVARS = REPO_ROOT / "build" / "terraform" / "terraform.tfvars.example"


def run_preflight(*args, env_overrides=None):
    env = os.environ.copy()
    if env_overrides:
        env.update(env_overrides)
    return subprocess.run(
        ["bash", str(SCRIPT), *args],
        capture_output=True,
        text=True,
        check=False,
        env=env,
    )


def write_executable(path: pathlib.Path, content: str):
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR)


def make_stub_tools(root: pathlib.Path) -> str:
    """Create stub binaries for required CLI tools so config tests run hermetically."""
    bin_dir = root / "stub_bin"
    bin_dir.mkdir(exist_ok=True)
    for name in ("git", "gcloud", "terraform", "bq", "curl"):
        p = bin_dir / name
        if not p.exists():
            write_executable(p, "#!/usr/bin/env bash\nexit 0\n")
    return f"{os.environ.get('PATH', '')}:{bin_dir}"


class PreflightTest(unittest.TestCase):
    def test_help_flags_exit_zero_to_stdout(self):
        for flag in ("-h", "--help"):
            with self.subTest(flag=flag):
                proc = run_preflight(flag)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertIn("Usage:", proc.stdout)
                self.assertEqual(proc.stderr, "")

    def test_bad_mode_and_extra_argument_exit_two(self):
        for args in (["bogus"], ["config", "extra"], ["--unknown"]):
            with self.subTest(args=args):
                proc = run_preflight(*args)
                self.assertEqual(proc.returncode, 2)
                self.assertIn("ERROR:", proc.stderr)
                self.assertIn("Usage:", proc.stderr)

    def test_config_mode_with_shipped_env_and_example_tfvars(self):
        with tempfile.TemporaryDirectory() as td:
            proc = run_preflight(
                "config",
                env_overrides={
                    "PATH": make_stub_tools(pathlib.Path(td)),
                    "TFVARS": str(EXAMPLE_TFVARS),
                    "CONFIG_FILE": str(SHIPPED_ENV),
                },
            )
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertIn("Vertex AI client location in pkg/cloud/state.go: global", proc.stdout)
        self.assertIn("tfvar empty or missing: project_id", proc.stdout)
        self.assertIn("preflight summary: 0 error(s)", proc.stdout)

    def test_config_mode_with_valid_empty_missing_and_malformed_toml(self):
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            stub_path = make_stub_tools(root)
            tfvars = root / "terraform.tfvars"
            tfvars.write_text(
                'project_id = "demo-proj"\n'
                'high_res_bucket = "hi-bkt"\n'
                'low_res_bucket = "lo-bkt"\n'
                'config_bucket = "cfg-bkt"\n'
                'region = "europe-west1"\n',
                encoding="utf-8",
            )

            # Valid TOML
            valid_toml = root / "valid.toml"
            valid_toml.write_text(
                '[transcription]\nenabled = true\nmodel = "demo-transcribe"\n'
                '[agent_models.creative-flash]\nmodel = "demo-flash"\n'
                '[embedding_models.multi-lingual]\nmodel = "demo-embed"\noutput_dimensionality = 768\n',
                encoding="utf-8",
            )
            proc = run_preflight(
                "config",
                env_overrides={"PATH": stub_path, "TFVARS": str(tfvars), "CONFIG_FILE": str(valid_toml)},
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertIn("agent_models.creative-flash: demo-flash", proc.stdout)
            self.assertIn("output_dimensionality=768", proc.stdout)
            self.assertIn("tfvar region: europe-west1", proc.stdout)

            # Empty TOML
            empty_toml = root / "empty.toml"
            empty_toml.write_text("", encoding="utf-8")
            proc = run_preflight(
                "config",
                env_overrides={"PATH": stub_path, "TFVARS": str(tfvars), "CONFIG_FILE": str(empty_toml)},
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertIn("transcription (enabled=None): <unset>", proc.stdout)

            # Missing TOML and missing tfvars
            proc = run_preflight(
                "config",
                env_overrides={
                    "PATH": stub_path,
                    "TFVARS": str(root / "missing.tfvars"),
                    "CONFIG_FILE": str(root / "missing.toml"),
                },
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertIn("not found", proc.stdout)
            self.assertIn("config file not found", proc.stdout)

            # Malformed TOML -> [FAIL], no Python traceback, continues to summary
            bad_toml = root / "bad.toml"
            bad_toml.write_text("[broken\n", encoding="utf-8")
            proc = run_preflight(
                "config",
                env_overrides={"PATH": stub_path, "TFVARS": str(tfvars), "CONFIG_FILE": str(bad_toml)},
            )
            self.assertEqual(proc.returncode, 1)
            self.assertIn("[FAIL] failed to parse TOML file", proc.stderr)
            self.assertNotIn("Traceback", proc.stderr)
            self.assertNotIn("Traceback", proc.stdout)
            self.assertIn("preflight summary: 1 error(s)", proc.stdout)

    def test_hash_inside_quoted_tfvar_value_preserved(self):
        with tempfile.TemporaryDirectory() as td:
            root = pathlib.Path(td)
            stub_path = make_stub_tools(root)
            tfvars = root / "terraform.tfvars"
            tfvars.write_text(
                '# project_id = "commented-out"\n'
                '// high_res_bucket = "cpp-commented-out"\n'
                'project_id = "proj#with#hash" # trailing comment\n'
                'high_res_bucket = "hi#bucket"\n'
                'low_res_bucket = "lo-bucket"\n'
                'config_bucket = "cfg-bucket"\n',
                encoding="utf-8",
            )
            proc = run_preflight(
                "config",
                env_overrides={"PATH": stub_path, "TFVARS": str(tfvars), "CONFIG_FILE": str(SHIPPED_ENV)},
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertIn("tfvar set: project_id=proj#with#hash", proc.stdout)
            self.assertIn("tfvar set: high_res_bucket=hi#bucket", proc.stdout)

    def test_gcp_mode_pre_deploy_warns_and_post_deploy_fails_on_missing_resources(self):
        all_apis = "\n".join(
            [
                "aiplatform.googleapis.com",
                "artifactregistry.googleapis.com",
                "bigquery.googleapis.com",
                "cloudbuild.googleapis.com",
                "cloudresourcemanager.googleapis.com",
                "eventarc.googleapis.com",
                "iam.googleapis.com",
                "iap.googleapis.com",
                "pubsub.googleapis.com",
                "run.googleapis.com",
                "storage.googleapis.com",
                "workflows.googleapis.com",
                "logging.googleapis.com",
                "monitoring.googleapis.com",
                "cloudtrace.googleapis.com",
            ]
        )
        with tempfile.TemporaryDirectory() as td:
            bin_dir = pathlib.Path(td) / "bin"
            bin_dir.mkdir()
            write_executable(
                bin_dir / "gcloud",
                "#!/usr/bin/env bash\n"
                'case "$*" in\n'
                '  *"auth list"*) echo "user@example.com"; exit 0 ;;\n'
                '  *"print-access-token"*) echo "tok"; exit 0 ;;\n'
                f'  *"services list"*) printf "%s\\n" "{all_apis}"; exit 0 ;;\n'
                '  *"storage buckets describe"*) [ "${STUB_STATE:-none}" = "none" ] && exit 1; echo "us-central1"; exit 0 ;;\n'
                '  *"workflows describe"*) [ "${STUB_STATE:-none}" = "none" ] && exit 1; echo "wf"; exit 0 ;;\n'
                '  *"eventarc triggers describe"*analyze-workflow-trigger*)\n'
                '    [ "${STUB_STATE:-none}" = "all" ] && { echo "trig"; exit 0; } || exit 1 ;;\n'
                '  *"eventarc triggers describe"*) [ "${STUB_STATE:-none}" = "none" ] && exit 1; echo "trig"; exit 0 ;;\n'
                '  *"run jobs describe"*) [ "${STUB_STATE:-none}" = "none" ] && exit 1; echo "job"; exit 0 ;;\n'
                '  *"run services describe"*) [ "${STUB_STATE:-none}" = "none" ] && exit 1; echo "https://svc"; exit 0 ;;\n'
                '  *"artifacts repositories describe"*) [ "${STUB_STATE:-none}" = "none" ] && exit 1; echo "repo"; exit 0 ;;\n'
                '  *) exit 1 ;;\n'
                "esac\n",
            )
            write_executable(
                bin_dir / "bq",
                "#!/usr/bin/env bash\n"
                '[ "${STUB_STATE:-none}" = "all" ] && exit 0 || exit 1\n',
            )
            base_env = {
                "PATH": f"{bin_dir}:{os.environ.get('PATH', '')}",
                "PROJECT": "demo-proj",
                "REGION": "us-central1",
                "SERVICE": "custom-svc",
                "HIRES": "hi-bkt",
                "LOWRES": "lo-bkt",
                "CONFIG_BUCKET": "cfg-bkt",
            }

            # Before first deploy: 0 resources exist -> missing resources are [WARN], exit 0.
            p_pre = run_preflight("gcp", env_overrides={**base_env, "STUB_STATE": "none"})
            self.assertEqual(p_pre.returncode, 0, p_pre.stdout + p_pre.stderr)
            self.assertIn("service: custom-svc", p_pre.stdout)
            self.assertIn("[WARN] not provisioned yet: BigQuery dataset demo-proj:media_ds", p_pre.stdout)
            self.assertIn("[WARN] not provisioned yet: Cloud Workflow analyze-workflow", p_pre.stdout)
            self.assertIn("[WARN] not provisioned yet: Eventarc trigger analyze-workflow-trigger", p_pre.stdout)

            # After deploy with partial resources missing (media_ds + analyze-workflow-trigger) -> [FAIL], exit 1.
            p_partial = run_preflight("gcp", env_overrides={**base_env, "STUB_STATE": "partial"})
            self.assertEqual(p_partial.returncode, 1)
            self.assertIn("[FAIL] missing resource: BigQuery dataset demo-proj:media_ds", p_partial.stderr)
            self.assertIn("[FAIL] missing resource: Eventarc trigger analyze-workflow-trigger", p_partial.stderr)
            self.assertIn("preflight summary: 2 error(s)", p_partial.stdout)

            # Healthy deployed project: all resources present -> [OK], exit 0.
            p_all = run_preflight("gcp", env_overrides={**base_env, "STUB_STATE": "all"})
            self.assertEqual(p_all.returncode, 0, p_all.stdout + p_all.stderr)
            self.assertIn("[OK]   exists: BigQuery dataset demo-proj:media_ds", p_all.stdout)
            self.assertIn("[OK]   exists: Cloud Run service custom-svc", p_all.stdout)
            self.assertIn("preflight summary: 0 error(s), 0 warning(s)", p_all.stdout)

    def test_preflight_script_contains_no_mutating_verbs(self):
        forbidden = re.compile(r"\b(create|enable|apply|delete|rm|update|deploy|destroy)\b", re.IGNORECASE)
        hits = []
        in_heredoc = False
        heredoc_end = ""
        for lineno, raw in enumerate(SCRIPT.read_text(encoding="utf-8").splitlines(), start=1):
            stripped = raw.strip()
            if in_heredoc:
                if stripped == heredoc_end:
                    in_heredoc = False
                continue
            m_hd = re.search(r"<<-?\s*'?([A-Za-z_][A-Za-z0-9_]*)'?", raw)
            if m_hd:
                in_heredoc = True
                heredoc_end = m_hd.group(1)
                continue
            if not stripped or stripped.startswith("#"):
                continue
            if forbidden.search(stripped):
                hits.append(f"line {lineno}: {stripped}")
        self.assertEqual(hits, [], f"preflight.sh must remain read-only; found mutating verb(s): {hits}")


if __name__ == "__main__":
    unittest.main()
