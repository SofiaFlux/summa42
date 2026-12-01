#!/usr/bin/env python3
"""Parity benchmark helper for M1A-T6.

Runs bare-harness baseline tasks inside the exact audited OCI sandbox image
(never unrestricted on the host) and generates parity comparison reports from
real `summa42 --json case report <case-id>` output.
"""

from __future__ import annotations

import argparse
import json
import subprocess
import sys
from pathlib import Path
from typing import Any


REQUIRED_IMAGE_DIGEST_MARKER = "@sha256:"


def build_bare_sandbox_docker_cmd(
    image: str,
    workspace: str,
    proxy_dir: str,
    harness_argv: list[str],
    pids: int = 256,
    memory_bytes: int = 2 * 1024 * 1024 * 1024,
    cpus: float = 2.0,
    tmpfs_bytes: int = 256 * 1024 * 1024,
) -> list[str]:
    """Return a hardened docker run argv matching Summa42 Step-1 OCI isolation."""
    if REQUIRED_IMAGE_DIGEST_MARKER not in image:
        raise ValueError("sandbox image must be pinned by @sha256: digest")
    if not Path(workspace).is_absolute() or not Path(proxy_dir).is_absolute():
        raise ValueError("workspace and proxy_dir must be absolute paths")
    if not harness_argv:
        raise ValueError("harness_argv must not be empty")
    return [
        "docker",
        "run",
        "--rm",
        "--network=none",
        "--read-only",
        "--cap-drop=ALL",
        "--security-opt=no-new-privileges",
        "--user=65532:65532",
        f"--pids-limit={pids}",
        f"--memory={memory_bytes}",
        f"--memory-swap={memory_bytes}",
        f"--cpus={cpus}",
        "--log-driver=none",
        "--tmpfs",
        f"/tmp:rw,exec,nosuid,nodev,size={tmpfs_bytes},uid=65532,gid=65532",
        "--mount",
        f"type=bind,src={workspace},dst=/workspace",
        "--mount",
        f"type=bind,src={proxy_dir},dst=/run/s42-proxy,readonly",
        "--workdir=/workspace",
        image,
        *harness_argv,
    ]


def fetch_case_report(
    case_id: str,
    summa42_bin: str = "summa42",
    home: str | None = None,
) -> dict[str, Any]:
    """Invoke `summa42 --json case report <case-id>` and parse its JSON report."""
    cmd = [summa42_bin, "--json", "case", "report", case_id]
    if home:
        cmd.extend(["--home", home])
    proc = subprocess.run(cmd, check=False, capture_output=True, text=True)
    if proc.returncode != 0:
        raise RuntimeError(
            f"summa42 case report failed ({proc.returncode}): {proc.stderr.strip()}"
        )
    data = json.loads(proc.stdout)
    if data.get("case_id") != case_id:
        raise ValueError(
            f"case report case_id={data.get('case_id')!r}, want {case_id!r}"
        )
    return data


def summarize_case_comparison(
    task_name: str,
    category: str,
    bare_result: dict[str, Any],
    case_report: dict[str, Any],
) -> dict[str, Any]:
    """Build one parity comparison row from bare baseline + real case report."""
    model_total = case_report.get("model_total") or {}
    interventions = case_report.get("owner_interventions") or {}
    waiting_on = case_report.get("waiting_on") or []
    s42_state = str(case_report.get("state") or "")
    s42_completed = s42_state in {"CLOSED", "READY_FOR_VERIFICATION"}
    bare_completed = bool(bare_result.get("completed", False))
    gap = ""
    if bare_completed and not s42_completed:
        gap = str(bare_result.get("gap_cause") or f"summa42 state={s42_state}")
    return {
        "task": task_name,
        "category": category,
        "bare_completed": bare_completed,
        "bare_wall_seconds": float(bare_result.get("wall_seconds", 0.0)),
        "bare_input_tokens": int(bare_result.get("input_tokens", 0)),
        "bare_output_tokens": int(bare_result.get("output_tokens", 0)),
        "summa42_case_id": case_report.get("case_id", ""),
        "summa42_state": s42_state,
        "summa42_completed": s42_completed,
        "summa42_wall_seconds": float(case_report.get("wall_seconds", 0.0)),
        "summa42_input_tokens": int(model_total.get("input_tokens", 0)),
        "summa42_output_tokens": int(model_total.get("output_tokens", 0)),
        "owner_interventions": int(interventions.get("total", 0)),
        "waiting_on_owner": len(waiting_on),
        "gap": gap,
    }


def render_markdown_report(title: str, rows: list[dict[str, Any]]) -> str:
    """Render harvested parity benchmark rows as Markdown."""
    lines = [
        f"# {title}",
        "",
        "| Task | Category | Bare OK | Bare Wall (s) | Summa42 State | Summa42 Wall (s) | Summa42 Tokens (in/out) | Owner Actions | Parity Gap |",
        "| --- | --- | --- | --- | --- | --- | --- | --- | --- |",
    ]
    for r in rows:
        tokens = f"{r['summa42_input_tokens']}/{r['summa42_output_tokens']}"
        gap = r["gap"] or "none"
        lines.append(
            f"| {r['task']} | {r['category']} | {r['bare_completed']} | {r['bare_wall_seconds']:.1f} | "
            f"{r['summa42_state']} | {r['summa42_wall_seconds']:.1f} | {tokens} | {r['owner_interventions']} | {gap} |"
        )
    lines.append("")
    return "\n".join(lines)


def harvest_benchmark(
    spec_path: Path,
    summa42_bin: str = "summa42",
    home: str | None = None,
) -> list[dict[str, Any]]:
    """Read benchmark spec JSON and harvest real `summa42 case report --json` rows."""
    spec = json.loads(spec_path.read_text(encoding="utf-8"))
    rows: list[dict[str, Any]] = []
    for item in spec.get("tasks", []):
        report = fetch_case_report(item["case_id"], summa42_bin=summa42_bin, home=home)
        rows.append(
            summarize_case_comparison(
                task_name=item["name"],
                category=item["category"],
                bare_result=item["bare_result"],
                case_report=report,
            )
        )
    return rows


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="M1A-T6 parity benchmark helper")
    parser.add_argument("--spec", type=Path, required=True, help="JSON file listing tasks, case_id, and bare sandbox result")
    parser.add_argument("--out", type=Path, required=True, help="Output Markdown path in docs/superpowers/research/")
    parser.add_argument("--title", default="M1A-T6 Parity Benchmark Results", help="Markdown report title")
    parser.add_argument("--summa42-bin", default="summa42", help="Path to summa42 binary")
    parser.add_argument("--home", default=None, help="Summa42 Collective home directory")
    args = parser.parse_args(argv)

    rows = harvest_benchmark(args.spec, summa42_bin=args.summa42_bin, home=args.home)
    md = render_markdown_report(args.title, rows)
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(md, encoding="utf-8")
    return 0


if __name__ == "__main__":
    sys.exit(main())
