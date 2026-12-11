#!/usr/bin/env python3
"""Parity benchmark helper for M1A-T6.

Runs bare-harness baseline tasks inside the exact audited OCI sandbox image
(never unrestricted on the host) and generates parity comparison reports from
real `summa42 --json case report <case-id>` output.
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import Any


REQUIRED_IMAGE_DIGEST_MARKER = "@sha256:"
PLACEHOLDER_CREDENTIAL = "s42-placeholder"

# The strict agentic write argv the Box runs for the `claude` harness
# (internal/ghtriage/climodel/profile.go allowedAgenticWriteArgs). The bare
# baseline must use the same argv, model and prompt transport.
CLAUDE_AGENTIC_WRITE_ARGS = [
    "-p",
    "--model",
    "{model}",
    "--output-format",
    "json",
    "--dangerously-skip-permissions",
    "--no-session-persistence",
    "--disable-slash-commands",
    "--strict-mcp-config",
]

# Telemetry suppression and proxy wiring the Box also sets for agentic Attempts.
BARE_HARNESS_ENV = {
    "ANTHROPIC_AUTH_TOKEN": PLACEHOLDER_CREDENTIAL,
    "ANTHROPIC_BASE_URL": "http://127.0.0.1/provider/anthropic",
    "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
    "DISABLE_TELEMETRY": "1",
    "DISABLE_AUTOUPDATER": "1",
    "DISABLE_ERROR_REPORTING": "1",
}


def bare_harness_argv(model: str) -> list[str]:
    """Return the exact `claude` write-mode argv Summa42 uses for the Attempt."""
    if not model.strip():
        raise ValueError("model must not be empty")
    return ["claude", *(model if arg == "{model}" else arg for arg in CLAUDE_AGENTIC_WRITE_ARGS)]


def build_bare_sandbox_docker_cmd(
    image: str,
    workspace: str,
    proxy_dir: str,
    harness_argv: list[str],
    pids: int = 256,
    memory_bytes: int = 2 * 1024 * 1024 * 1024,
    cpus: float = 2.0,
    tmpfs_bytes: int = 256 * 1024 * 1024,
    wall_seconds: int = 0,
    name: str = "",
) -> list[str]:
    """Return a hardened docker run argv matching Summa42 Step-1 OCI isolation.

    The same image entrypoint is used, so the bare harness reaches the Box proxy
    through the audited loopback bridge exactly as a Summa42 Attempt does.
    """
    if REQUIRED_IMAGE_DIGEST_MARKER not in image:
        raise ValueError("sandbox image must be pinned by @sha256: digest")
    if not Path(workspace).is_absolute() or not Path(proxy_dir).is_absolute():
        raise ValueError("workspace and proxy_dir must be absolute paths")
    if not harness_argv:
        raise ValueError("harness_argv must not be empty")
    if wall_seconds < 0:
        raise ValueError("wall_seconds must be non-negative")
    env = dict(BARE_HARNESS_ENV)
    if wall_seconds > 0:
        env["S42_WALL_SECONDS"] = str(wall_seconds)
    env_args: list[str] = []
    for key in sorted(env):
        env_args.extend(["-e", f"{key}={env[key]}"])
    name_args = ["--name", name] if name else []
    return [
        "docker",
        "run",
        "--rm",
        "--interactive",
        *name_args,
        "--init",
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
        "--shm-size=67108864",
        "--tmpfs",
        f"/tmp:rw,exec,nosuid,nodev,size={tmpfs_bytes},uid=65532,gid=65532",
        "--mount",
        f"type=bind,src={workspace},dst=/workspace",
        "--mount",
        f"type=bind,src={proxy_dir},dst=/run/s42-proxy,readonly",
        "--workdir=/workspace",
        *env_args,
        image,
        *harness_argv,
    ]


def read_bare_usage(path: Path) -> dict[str, int]:
    """Read the proxy's usage totals, refusing a file without real metering."""
    data = json.loads(path.read_text(encoding="utf-8"))
    for field in ("reserved_requests", "requests", "input_tokens", "output_tokens"):
        if not isinstance(data.get(field), int):
            raise ValueError(f"usage totals are missing integer {field!r}")
    return data


def parse_harness_output(stdout: str) -> dict[str, Any]:
    """Parse the `claude --output-format json` result, tolerating noise."""
    try:
        data = json.loads(stdout.strip())
    except json.JSONDecodeError:
        return {"json_ok": False, "is_error": True}
    if not isinstance(data, dict):
        return {"json_ok": False, "is_error": True}
    return {
        "json_ok": True,
        "is_error": bool(data.get("is_error", False)),
        "total_cost_usd": data.get("total_cost_usd"),
        "result": str(data.get("result", ""))[:4000],
    }


def start_bare_proxy(
    box_bin: str,
    socket_path: Path,
    oauth_cred_file: Path | None,
    attempt_id: str,
    usage_out: Path,
    log_path: Path,
    max_requests: int,
    max_seconds: int,
) -> tuple[subprocess.Popen[bytes], Any]:
    """Start the standalone credential-injecting proxy and wait for its socket."""
    socket_path.parent.mkdir(parents=True, exist_ok=True, mode=0o711)
    cmd = [
        box_bin,
        "agentic-proxy-serve",
        "--socket",
        str(socket_path),
        "--attempt-id",
        attempt_id,
        "--usage-out",
        str(usage_out),
        "--max-requests",
        str(max_requests),
        "--max-seconds",
        str(max_seconds),
    ]
    if oauth_cred_file is not None:
        cmd.extend(["--oauth-cred-file", str(oauth_cred_file)])
    log = log_path.open("wb")
    proc = subprocess.Popen(cmd, stdout=log, stderr=subprocess.STDOUT)
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        if socket_path.exists():
            return proc, log
        if proc.poll() is not None:
            log.close()
            raise RuntimeError(
                f"agentic-proxy-serve exited early; see {log_path}"
            )
        time.sleep(0.05)
    proc.terminate()
    proc.wait(timeout=10)
    log.close()
    raise RuntimeError(f"agentic-proxy-serve did not create {socket_path} within 30s")


def stop_bare_proxy(proc: subprocess.Popen[bytes], log: Any, timeout: int = 15) -> None:
    """Ask the proxy to shut down so it writes its usage totals, then close its log."""
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=timeout)
    log.close()


def run_container(cmd: list[str], stdin_bytes: bytes, timeout: int, name: str) -> subprocess.CompletedProcess[bytes]:
    """Run one sandbox container, removing it if the client times out."""
    try:
        return subprocess.run(cmd, input=stdin_bytes, capture_output=True, timeout=timeout)
    except subprocess.TimeoutExpired:
        subprocess.run(["docker", "rm", "-f", name], check=False, capture_output=True)
        raise


def run_bare_task(
    spec_path: Path,
    task_name: str,
    run_dir: Path,
    bare_out: Path,
    box_bin: str = "summa42-box",
    oauth_cred_file: Path | None = None,
) -> dict[str, Any]:
    """Run one bare-harness baseline in the audited image and record real metrics."""
    spec_path = spec_path.resolve()
    spec = json.loads(spec_path.read_text(encoding="utf-8"))
    image = str(spec.get("image") or "")
    model = str(spec.get("model") or "")
    budget = spec.get("budget") or {}
    wall_seconds = int(budget.get("wall_seconds", 0))
    max_requests = int(budget.get("max_requests", 0))
    task = next(
        (item for item in spec.get("tasks", []) if item.get("name") == task_name), None
    )
    if task is None:
        raise ValueError(f"task {task_name!r} is not in {spec_path}")
    workspace = (spec_path.parent / task["workspace"]).resolve()
    if not workspace.is_dir():
        raise ValueError(f"workspace {workspace} is not a directory")
    prompt = (spec_path.parent / task["prompt_file"]).read_bytes()

    task_dir = run_dir / task_name
    task_dir.mkdir(parents=True, exist_ok=True)
    proxy_dir = task_dir / "proxy"
    usage_out = task_dir / "usage.json"
    name = f"s42-parity-{task_name}-{os.getpid()}"
    proxy, log = start_bare_proxy(
        box_bin=box_bin,
        socket_path=proxy_dir / "proxy.sock",
        oauth_cred_file=oauth_cred_file,
        attempt_id=f"benchmark_bare_{task_name}",
        usage_out=usage_out,
        log_path=task_dir / "proxy.log",
        max_requests=max_requests,
        max_seconds=wall_seconds + 120,
    )
    started = time.monotonic()
    try:
        run = run_container(
            build_bare_sandbox_docker_cmd(
                image=image,
                workspace=str(workspace),
                proxy_dir=str(proxy_dir),
                harness_argv=bare_harness_argv(model),
                wall_seconds=wall_seconds,
                name=name,
            ),
            stdin_bytes=prompt,
            timeout=wall_seconds + 120,
            name=name,
        )
    finally:
        wall = time.monotonic() - started
        stop_bare_proxy(proxy, log)

    usage = read_bare_usage(usage_out)
    acceptance_argv = task.get("acceptance_argv")
    if not isinstance(acceptance_argv, list) or not acceptance_argv:
        raise ValueError(f"task {task_name!r} needs a non-empty acceptance_argv list")
    acceptance_dir = task_dir / "acceptance-proxy"
    acceptance_dir.mkdir(exist_ok=True)
    acceptance = run_container(
        build_bare_sandbox_docker_cmd(
            image=image,
            workspace=str(workspace),
            proxy_dir=str(acceptance_dir),
            harness_argv=[str(part) for part in acceptance_argv],
            wall_seconds=int(task.get("acceptance_timeout_seconds", 900)),
            name=name + "-accept",
        ),
        stdin_bytes=b"",
        timeout=int(task.get("acceptance_timeout_seconds", 900)) + 120,
        name=name + "-accept",
    )
    harness = parse_harness_output(run.stdout.decode("utf-8", "replace"))
    result = {
        "completed": acceptance.returncode == 0,
        "wall_seconds": round(wall, 3),
        "input_tokens": usage["input_tokens"],
        "output_tokens": usage["output_tokens"],
        "requests": usage["requests"],
        "reserved_requests": usage["reserved_requests"],
        "harness_exit_code": run.returncode,
        "harness_is_error": harness["is_error"],
        "harness_json_ok": harness["json_ok"],
        "harness_total_cost_usd": harness.get("total_cost_usd"),
        "acceptance_exit_code": acceptance.returncode,
        "acceptance_argv": [str(part) for part in acceptance_argv],
    }
    bare_out.parent.mkdir(parents=True, exist_ok=True)
    bare_out.write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
    (task_dir / "harness.json").write_bytes(run.stdout)
    (task_dir / "harness.stderr").write_bytes(run.stderr)
    (task_dir / "acceptance.log").write_bytes(acceptance.stdout + acceptance.stderr)
    return result


def run_summa42_acceptance(
    image: str,
    checkout: str,
    acceptance_argv: list[str],
    acceptance_timeout_seconds: int = 900,
) -> int:
    """Run the task's acceptance command in the same image on the candidate checkout.

    This is the Summa42 half's measure of "completed": the same `acceptance_argv`
    the bare half runs, in the same pinned image, against a checkout of the
    Summa42 candidate commit. Returns the acceptance exit code.
    """
    if not Path(checkout).is_absolute():
        raise ValueError("candidate checkout must be an absolute path")
    if not isinstance(acceptance_argv, list) or not acceptance_argv:
        raise ValueError("acceptance_argv must be a non-empty list")
    name = f"s42-parity-s42-accept-{os.getpid()}"
    with tempfile.TemporaryDirectory(prefix="s42-parity-s42-accept-") as proxy_dir:
        acceptance = run_container(
            build_bare_sandbox_docker_cmd(
                image=image,
                workspace=checkout,
                proxy_dir=proxy_dir,
                harness_argv=[str(part) for part in acceptance_argv],
                wall_seconds=acceptance_timeout_seconds,
                name=name,
            ),
            stdin_bytes=b"",
            timeout=acceptance_timeout_seconds + 120,
            name=name,
        )
    return acceptance.returncode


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
    summa42_acceptance_exit_code: int | None = None,
) -> dict[str, Any]:
    """Build one parity comparison row from bare baseline + real case report.

    `summa42_completed` is defined by the acceptance run on the Summa42
    candidate checkout, not by the case state alone: a case in
    READY_FOR_VERIFICATION whose acceptance fails is not completed. A
    candidate state with no measured acceptance is not completed either.
    """
    model_total = case_report.get("model_total") or {}
    interventions = case_report.get("owner_interventions") or {}
    waiting_on = case_report.get("waiting_on") or []
    s42_state = str(case_report.get("state") or "")
    has_candidate = s42_state in {"CLOSED", "READY_FOR_VERIFICATION"}
    s42_completed = has_candidate and summa42_acceptance_exit_code == 0
    bare_completed = bool(bare_result.get("completed", False))
    gap = ""
    if bare_completed and not s42_completed:
        gap = str(
            bare_result.get("gap_cause")
            or f"summa42 state={s42_state}, acceptance exit={summa42_acceptance_exit_code}"
        )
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
        "summa42_acceptance_exit_code": summa42_acceptance_exit_code,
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
        for field in ("name", "category", "case_id"):
            if field not in item:
                raise ValueError(f"benchmark task is missing required field {field!r}")
        if "bare_result_file" in item:
            path = Path(item["bare_result_file"])
            if not path.is_absolute():
                path = spec_path.parent / path
            bare = json.loads(path.read_text(encoding="utf-8"))
        elif "bare_result" in item:
            bare = item["bare_result"]
        else:
            raise ValueError(
                f"task {item['name']!r} needs bare_result or bare_result_file "
                "with real measurements (R4)"
            )
        for field in ("completed", "wall_seconds", "input_tokens", "output_tokens"):
            if field not in bare:
                raise ValueError(
                    f"task {item['name']!r} bare_result is missing {field!r}; "
                    "record real measurements (R4), do not leave zeros"
                )
        report = fetch_case_report(item["case_id"], summa42_bin=summa42_bin, home=home)
        state = str(report.get("state") or "")
        acceptance_exit_code: int | None = None
        if state in {"CLOSED", "READY_FOR_VERIFICATION"}:
            checkout = item.get("summa42_checkout")
            if not checkout:
                raise ValueError(
                    f"task {item['name']!r} is {state} but the spec has no "
                    "'summa42_checkout': the Summa42 candidate must be scored "
                    "by its acceptance run (F09)"
                )
            checkout_path = Path(str(checkout))
            if not checkout_path.is_absolute():
                checkout_path = spec_path.parent / checkout_path
            if not checkout_path.is_dir():
                raise ValueError(
                    f"task {item['name']!r} summa42_checkout "
                    f"{str(checkout_path)!r} is not a directory"
                )
            acceptance_argv = item.get("acceptance_argv")
            if not isinstance(acceptance_argv, list) or not acceptance_argv:
                raise ValueError(
                    f"task {item['name']!r} needs a non-empty acceptance_argv list"
                )
            image = str(spec.get("image") or "")
            if REQUIRED_IMAGE_DIGEST_MARKER not in image:
                raise ValueError(
                    "spec 'image' must be pinned by @sha256: digest so both "
                    "halves run in the same image (F09)"
                )
            acceptance_exit_code = run_summa42_acceptance(
                image=image,
                checkout=str(checkout_path.resolve()),
                acceptance_argv=[str(part) for part in acceptance_argv],
                acceptance_timeout_seconds=int(
                    item.get("acceptance_timeout_seconds", 900)
                ),
            )
        rows.append(
            summarize_case_comparison(
                task_name=item["name"],
                category=item["category"],
                bare_result=bare,
                case_report=report,
                summa42_acceptance_exit_code=acceptance_exit_code,
            )
        )
    return rows


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="M1A-T6 parity benchmark helper")
    parser.add_argument("--spec", type=Path, required=True, help="JSON file listing image, model, budget, tasks, case_id, and bare result")
    parser.add_argument("--out", type=Path, help="Output Markdown path in docs/superpowers/research/")
    parser.add_argument("--title", default="M1A-T6 Parity Benchmark Results", help="Markdown report title")
    parser.add_argument("--summa42-bin", default="summa42", help="Path to summa42 binary")
    parser.add_argument("--home", default=None, help="Summa42 Collective home directory")
    parser.add_argument("--run-bare", metavar="TASK", help="Run that task's bare-harness baseline instead of rendering the report")
    parser.add_argument("--run-dir", type=Path, help="Directory for proxy sockets, logs, and usage totals")
    parser.add_argument("--bare-out", type=Path, help="Write the real bare-run result JSON here")
    parser.add_argument("--box-bin", default="summa42-box", help="Path to summa42-box binary")
    parser.add_argument("--oauth-cred-file", type=Path, default=None, help="Private host-side Claude OAuth credential JSON")
    args = parser.parse_args(argv)

    if args.run_bare:
        if args.run_dir is None or args.bare_out is None:
            parser.error("--run-bare needs --run-dir and --bare-out")
        result = run_bare_task(
            spec_path=args.spec,
            task_name=args.run_bare,
            run_dir=args.run_dir,
            bare_out=args.bare_out,
            box_bin=args.box_bin,
            oauth_cred_file=args.oauth_cred_file,
        )
        print(json.dumps(result, indent=2))
        return 0

    if args.out is None:
        parser.error("--out is required unless --run-bare is set")
    rows = harvest_benchmark(args.spec, summa42_bin=args.summa42_bin, home=args.home)
    md = render_markdown_report(args.title, rows)
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(md, encoding="utf-8")
    return 0


if __name__ == "__main__":
    sys.exit(main())
