#!/usr/bin/env python3
"""Tests for scripts/parity_benchmark.py (M1A-T6 benchmark helper)."""

from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path
from typing import Any
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import parity_benchmark  # noqa: E402


class ParityBenchmarkTests(unittest.TestCase):
    def test_bare_sandbox_cmd_enforces_hardened_oci_flags(self) -> None:
        cmd = parity_benchmark.build_bare_sandbox_docker_cmd(
            image="ghcr.io/sofiaflux/sandbox@sha256:" + "a" * 64,
            workspace="/tmp/ws",
            proxy_dir="/tmp/proxy",
            harness_argv=["claude", "-p", "fix bug"],
        )
        self.assertIn("--network=none", cmd)
        self.assertIn("--read-only", cmd)
        self.assertIn("--cap-drop=ALL", cmd)
        self.assertIn("--security-opt=no-new-privileges", cmd)
        self.assertIn("--user=65532:65532", cmd)
        self.assertIn("--init", cmd)
        self.assertIn("--shm-size=67108864", cmd)
        self.assertIn("type=bind,src=/tmp/proxy,dst=/run/s42-proxy,readonly", cmd)
        self.assertIn("ANTHROPIC_AUTH_TOKEN=s42-placeholder", cmd)
        self.assertIn("ANTHROPIC_BASE_URL=http://127.0.0.1/provider/anthropic", cmd)

    def test_bare_sandbox_cmd_exports_wall_time(self) -> None:
        cmd = parity_benchmark.build_bare_sandbox_docker_cmd(
            image="ghcr.io/sofiaflux/sandbox@sha256:" + "a" * 64,
            workspace="/tmp/ws",
            proxy_dir="/tmp/proxy",
            harness_argv=["claude"],
            wall_seconds=5400,
        )
        self.assertIn("S42_WALL_SECONDS=5400", cmd)
        with self.assertRaises(ValueError):
            parity_benchmark.build_bare_sandbox_docker_cmd(
                image="ghcr.io/sofiaflux/sandbox@sha256:" + "a" * 64,
                workspace="/tmp/ws",
                proxy_dir="/tmp/proxy",
                harness_argv=["claude"],
                wall_seconds=-1,
            )

    def test_bare_sandbox_rejects_unpinned_image(self) -> None:
        with self.assertRaises(ValueError):
            parity_benchmark.build_bare_sandbox_docker_cmd(
                image="ghcr.io/sofiaflux/sandbox:latest",
                workspace="/tmp/ws",
                proxy_dir="/tmp/proxy",
                harness_argv=["claude"],
            )

    def test_harvest_rejects_missing_bare_measurements(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            spec_path = Path(tmp) / "spec.json"
            spec_path.write_text(
                json.dumps(
                    {
                        "tasks": [
                            {
                                "name": "bug-fix-1",
                                "category": "bugfix",
                                "case_id": "case_1",
                                "bare_result": {"completed": True},
                            }
                        ]
                    }
                ),
                encoding="utf-8",
            )
            with self.assertRaises(ValueError):
                parity_benchmark.harvest_benchmark(spec_path)

    def test_bare_harness_argv_matches_box_allowlist(self) -> None:
        self.assertEqual(
            parity_benchmark.bare_harness_argv("claude-sonnet-4-6"),
            [
                "claude",
                "-p",
                "--model",
                "claude-sonnet-4-6",
                "--output-format",
                "json",
                "--dangerously-skip-permissions",
                "--no-session-persistence",
                "--disable-slash-commands",
                "--strict-mcp-config",
            ],
        )
        with self.assertRaises(ValueError):
            parity_benchmark.bare_harness_argv("  ")

    def test_bare_sandbox_cmd_keeps_stdin_open_and_names_container(self) -> None:
        cmd = parity_benchmark.build_bare_sandbox_docker_cmd(
            image="ghcr.io/sofiaflux/sandbox@sha256:" + "a" * 64,
            workspace="/tmp/ws",
            proxy_dir="/tmp/proxy",
            harness_argv=["claude"],
            name="s42-parity-bugfix",
        )
        self.assertIn("--interactive", cmd)
        self.assertEqual(cmd[cmd.index("--name") + 1], "s42-parity-bugfix")

    def test_read_bare_usage_rejects_incomplete_totals(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            usage = Path(tmp) / "usage.json"
            usage.write_text(json.dumps({"requests": 3}), encoding="utf-8")
            with self.assertRaises(ValueError):
                parity_benchmark.read_bare_usage(usage)

    def test_parse_harness_output_tolerates_noise(self) -> None:
        self.assertEqual(
            parity_benchmark.parse_harness_output("not json")["json_ok"], False
        )
        parsed = parity_benchmark.parse_harness_output(
            json.dumps({"is_error": False, "result": "done"})
        )
        self.assertTrue(parsed["json_ok"])
        self.assertFalse(parsed["is_error"])

    def test_harvest_reads_bare_result_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            checkout = Path(tmp) / "candidate"
            checkout.mkdir()
            spec_path = Path(tmp) / "spec.json"
            (Path(tmp) / "bare.json").write_text(
                json.dumps(
                    {
                        "completed": True,
                        "wall_seconds": 61.5,
                        "input_tokens": 900,
                        "output_tokens": 250,
                    }
                ),
                encoding="utf-8",
            )
            spec_path.write_text(
                json.dumps(
                    {
                        "image": "ghcr.io/sofiaflux/sandbox@sha256:" + "a" * 64,
                        "tasks": [
                            {
                                "name": "feature-1",
                                "category": "feature",
                                "case_id": "case_2",
                                "acceptance_argv": ["go", "test", "./..."],
                                "summa42_checkout": str(checkout),
                                "bare_result_file": "bare.json",
                            }
                        ]
                    }
                ),
                encoding="utf-8",
            )
            fake_report = {
                "case_id": "case_2",
                "state": "CLOSED",
                "wall_seconds": 70.0,
                "model_total": {"input_tokens": 800, "output_tokens": 240},
                "owner_interventions": {"total": 0},
                "waiting_on": [],
            }
            fake_proc = mock.Mock(returncode=0, stdout=json.dumps(fake_report), stderr="")
            with mock.patch("parity_benchmark.subprocess.run", return_value=fake_proc):
                rows = parity_benchmark.harvest_benchmark(spec_path)
            self.assertEqual(rows[0]["bare_wall_seconds"], 61.5)
            self.assertEqual(rows[0]["summa42_completed"], True)

    def test_summa42_completed_requires_acceptance_pass(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            checkout = Path(tmp) / "candidate"
            checkout.mkdir()
            spec_path = Path(tmp) / "spec.json"
            image = "ghcr.io/sofiaflux/sandbox@sha256:" + "a" * 64
            spec_path.write_text(
                json.dumps(
                    {
                        "image": image,
                        "tasks": [
                            {
                                "name": "bugfix-1",
                                "category": "bugfix",
                                "case_id": "case_1",
                                "acceptance_argv": ["go", "test", "./..."],
                                "summa42_checkout": str(checkout),
                                "bare_result": {
                                    "completed": True,
                                    "wall_seconds": 42.0,
                                    "input_tokens": 1000,
                                    "output_tokens": 300,
                                },
                            }
                        ]
                    }
                ),
                encoding="utf-8",
            )
            fake_report = {
                "case_id": "case_1",
                "state": "READY_FOR_VERIFICATION",
                "wall_seconds": 55.0,
                "model_total": {"input_tokens": 1200, "output_tokens": 400},
                "owner_interventions": {"total": 0},
                "waiting_on": [],
            }

            def run_harvest(acceptance_exit):
                seen_cmds = []

                def fake_run(cmd, **kwargs):
                    seen_cmds.append(cmd)
                    if cmd[0] == "summa42":
                        return mock.Mock(
                            returncode=0,
                            stdout=json.dumps(fake_report),
                            stderr="",
                        )
                    return mock.Mock(
                        returncode=acceptance_exit, stdout=b"", stderr=b""
                    )

                with mock.patch(
                    "parity_benchmark.subprocess.run", side_effect=fake_run
                ):
                    rows = parity_benchmark.harvest_benchmark(spec_path)
                return rows, seen_cmds

            rows, cmds = run_harvest(1)
            self.assertEqual(rows[0]["summa42_state"], "READY_FOR_VERIFICATION")
            self.assertFalse(rows[0]["summa42_completed"])
            self.assertEqual(rows[0]["summa42_acceptance_exit_code"], 1)
            docker_cmds = [cmd for cmd in cmds if cmd[0] == "docker"]
            self.assertEqual(len(docker_cmds), 1)
            self.assertIn(image, docker_cmds[0])
            self.assertIn(f"type=bind,src={checkout},dst=/workspace", docker_cmds[0])
            self.assertEqual(docker_cmds[0][-3:], ["go", "test", "./..."])

            rows, _ = run_harvest(0)
            self.assertEqual(rows[0]["summa42_acceptance_exit_code"], 0)
            self.assertTrue(rows[0]["summa42_completed"])

    def _closed_case_task(self, **overrides: Any) -> dict[str, Any]:
        task: dict[str, Any] = {
            "name": "bugfix-1",
            "category": "bugfix",
            "case_id": "case_1",
            "acceptance_argv": ["go", "test", "./..."],
            "summa42_checkout": "candidate",
            "bare_result": {
                "completed": True,
                "wall_seconds": 42.0,
                "input_tokens": 1000,
                "output_tokens": 300,
            },
        }
        task.update(overrides)
        return task

    def _assert_harvest_guard_fails(
        self,
        tmp: str,
        task: dict[str, Any],
        image: str,
        message_re: str,
        state: str = "CLOSED",
    ) -> None:
        """Harvest a spec whose case is closed/verified and expect the guard's own error.

        The message is pinned with assertRaisesRegex (not a bare ValueError):
        the acceptance runner and the docker-command builder raise ValueError
        too, so only the harvest guard's message proves the guard itself fired.
        Docker must never be invoked: the guard is fail-closed.
        """
        spec_path = Path(tmp) / "spec.json"
        spec_path.write_text(
            json.dumps({"image": image, "tasks": [task]}), encoding="utf-8"
        )
        fake_report = {
            "case_id": task["case_id"],
            "state": state,
            "wall_seconds": 55.0,
            "model_total": {"input_tokens": 1200, "output_tokens": 400},
            "owner_interventions": {"total": 0},
            "waiting_on": [],
        }
        seen_cmds: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            seen_cmds.append(cmd)
            return mock.Mock(
                returncode=0, stdout=json.dumps(fake_report), stderr=""
            )

        with mock.patch("parity_benchmark.subprocess.run", side_effect=fake_run):
            with self.assertRaisesRegex(ValueError, message_re):
                parity_benchmark.harvest_benchmark(spec_path)
        self.assertFalse(
            any(cmd[0] == "docker" for cmd in seen_cmds),
            "fail-closed guard must raise before any docker call",
        )

    def test_harvest_closed_case_requires_summa42_checkout(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            task = self._closed_case_task()
            del task["summa42_checkout"]
            self._assert_harvest_guard_fails(
                tmp,
                task,
                "ghcr.io/sofiaflux/sandbox@sha256:" + "a" * 64,
                "spec has no 'summa42_checkout'",
            )

    def test_harvest_closed_case_rejects_missing_checkout_dir(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            task = self._closed_case_task(
                summa42_checkout=str(Path(tmp) / "missing")
            )
            self._assert_harvest_guard_fails(
                tmp,
                task,
                "ghcr.io/sofiaflux/sandbox@sha256:" + "a" * 64,
                "is not a directory",
            )

    def test_harvest_closed_case_requires_acceptance_argv(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / "candidate").mkdir()
            image = "ghcr.io/sofiaflux/sandbox@sha256:" + "a" * 64
            variants = [
                ("missing acceptance_argv", None),
                ("empty acceptance_argv", []),
            ]
            for label, argv in variants:
                with self.subTest(label):
                    task = self._closed_case_task()
                    if argv is None:
                        del task["acceptance_argv"]
                    else:
                        task["acceptance_argv"] = argv
                    self._assert_harvest_guard_fails(
                        tmp, task, image, "needs a non-empty acceptance_argv list"
                    )

    def test_harvest_closed_case_requires_pinned_image(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / "candidate").mkdir()
            task = self._closed_case_task()
            self._assert_harvest_guard_fails(
                tmp,
                task,
                "ghcr.io/sofiaflux/sandbox:latest",
                "spec 'image' must be pinned",
                state="READY_FOR_VERIFICATION",
            )

    def test_harvest_uses_real_case_report_json_and_records_gap(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            spec_path = Path(tmp) / "spec.json"
            spec_path.write_text(
                json.dumps(
                    {
                        "tasks": [
                            {
                                "name": "bug-fix-1",
                                "category": "bugfix",
                                "case_id": "case_1",
                                "bare_result": {
                                    "completed": True,
                                    "wall_seconds": 42.0,
                                    "input_tokens": 1000,
                                    "output_tokens": 300,
                                    "gap_cause": "exceeded 64-file cap before M1A-T5-a",
                                },
                            }
                        ]
                    }
                ),
                encoding="utf-8",
            )
            fake_report = {
                "case_id": "case_1",
                "state": "BLOCKED",
                "wall_seconds": 55.0,
                "model_total": {"input_tokens": 1200, "output_tokens": 400},
                "owner_interventions": {"total": 1},
                "waiting_on": [],
            }
            fake_proc = mock.Mock(returncode=0, stdout=json.dumps(fake_report), stderr="")
            with mock.patch("parity_benchmark.subprocess.run", return_value=fake_proc) as run_mock:
                rows = parity_benchmark.harvest_benchmark(spec_path, home="/tmp/home")
            run_mock.assert_called_once()
            self.assertEqual(len(rows), 1)
            self.assertEqual(rows[0]["summa42_state"], "BLOCKED")
            self.assertFalse(rows[0]["summa42_completed"])
            self.assertEqual(rows[0]["gap"], "exceeded 64-file cap before M1A-T5-a")

            md = parity_benchmark.render_markdown_report("Test Report", rows)
            self.assertIn("| bug-fix-1 | bugfix | True | 42.0 | BLOCKED | 55.0 | 1200/400 | 1 | exceeded 64-file cap before M1A-T5-a |", md)


if __name__ == "__main__":
    unittest.main()
