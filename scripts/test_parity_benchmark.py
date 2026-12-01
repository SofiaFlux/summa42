#!/usr/bin/env python3
"""Tests for scripts/parity_benchmark.py (M1A-T6 benchmark helper)."""

from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path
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
        self.assertIn("type=bind,src=/tmp/proxy,dst=/run/s42-proxy,readonly", cmd)

    def test_bare_sandbox_rejects_unpinned_image(self) -> None:
        with self.assertRaises(ValueError):
            parity_benchmark.build_bare_sandbox_docker_cmd(
                image="ghcr.io/sofiaflux/sandbox:latest",
                workspace="/tmp/ws",
                proxy_dir="/tmp/proxy",
                harness_argv=["claude"],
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
