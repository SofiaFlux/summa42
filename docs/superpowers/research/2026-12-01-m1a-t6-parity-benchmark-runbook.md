# M1A-T6 Parity Benchmark Runbook (`OWNER` with `agent`)

**Status:** Ready for live Owner execution (zero fabricated results; Rule R4).

The Owner starts the runs and approves the image digest. The agent prepares the
image, the fixtures and the helper scripts. No result row is written until both
halves of a task have really run.

## 0. What "parity" compares

Each task runs twice, with the **same model, the same pinned sandbox image, the
same hardened container flags and the same prepaid budget**:

1. **Bare harness** — `claude` alone in the audited container, reached through
   the host-side credential proxy. No Summa42 pipeline.
2. **Summa42** — the task as a GitHub issue through `summa42-box`, with the
   Project's model profile and budget.

The comparison records completion, wall time, input/output tokens, Owner
actions and every task the bare harness completes while Summa42 does not.

## 1. Prerequisites

| Input | Why |
| --- | --- |
| Docker with `--security-opt`, cgroup and seccomp support | runs both halves |
| Sandbox image pushed and pinned by `@sha256:` digest | Project manifests reject tags |
| Owner approval of that digest | images are Owner-approved data |
| `~/.summa42` home with a Project and a `PREPAID_QUOTA` model profile | Summa42 half |
| Prepaid subscription budget and request cap | both halves spend it |
| Private Claude OAuth credential file, mode `0600`, owned by `summa42-model` | host-side injection; credentials never enter the sandbox |
| Built `summa42` and `summa42-box` binaries | Box and reporter |

The dedicated model account and its copied login are created by
`sudo scripts/setup-model-user.sh`; the credential path its Claude copy uses is
`~summa42-model/.claude/.credentials.json`. Export it to the shape
`agentic-proxy-serve --oauth-cred-file` expects (the same JSON the Box's
existing `agentic-proxy-check --oauth-cred-file` consumes).

If the OS user does not exist yet, create it before the first run:

```bash
sudo scripts/setup-model-user.sh
```

Current prerequisite gap (recorded, not worked around): the prepaid money
ledger card `M3-T2` does not exist yet, so the budget is enforced per run by
the proxy's request cap plus the Owner's subscription plan. State that in the
results file instead of inventing a dollar figure.

## 2. Fixed suite

| Task | Category | Shape | Acceptance (example) |
| --- | --- | --- | --- |
| `bugfix-1` | bugfix | one small defect in an existing package | `go test ./...` |
| `feature-1` | feature | one feature touching more than one package, with tests | `go test ./...` |
| `greenfield-1` | greenfield | new small application from a single prompt | `go build ./...`, `go test ./...` |

Fixtures live in one benchmark repository (the existing
`SofiaFlux/summa42-sandbox` repo or the Owner's choice). Each task is an issue
whose body is also the benchmark prompt file, plus a pristine checkout for the
bare half.

The repository must be usable with `--network=none`: the bare baseline's proxy
route allows only `/v1/messages`, so no dependency downloads happen in either
half. Keep fixtures stdlib-only, or vendor dependencies in the fixture. Note
this in the results file when a task needs a dependency.

The bare half starts from a **pristine copy** of the task workspace. Reset it
between rounds so the two halves do not share model-written state:

```bash
git -C "$WORKSPACE" fetch origin
git -C "$WORKSPACE" reset --hard origin/main
git -C "$WORKSPACE" clean -fdx
```

## 3. Build, publish and audit the image

Follow `deploy/sandbox/README.md`:

```bash
docker build -f deploy/sandbox/Dockerfile \
  -t ghcr.io/sofiaflux/summa42-sandbox:2026-12-02 .
docker push ghcr.io/sofiaflux/summa42-sandbox:2026-12-02
docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' \
  ghcr.io/sofiaflux/summa42-sandbox:2026-12-02
```

Record the resulting digest and have the Owner approve it. Then run the Box's
real image audit plus a container create/inspect/start before spending budget:

```bash
go build -o /tmp/summa42-box ./cmd/summa42-box

/tmp/summa42-box agentic-probe \
  --image ghcr.io/sofiaflux/summa42-sandbox@sha256:<digest> \
  -- claude --version
```

Both halves must use this exact digest. A finding (`SETUID:`, `CLI:`, `AUTH:`,
`VOLUME`, wrong entrypoint) means rebuild the image, never waive the finding.

## 4. Benchmark spec

`scripts/parity_benchmark.py` reads one JSON file. Relative paths resolve
against the spec's directory.

```json
{
  "image": "ghcr.io/sofiaflux/summa42-sandbox@sha256:<digest>",
  "model": "claude-sonnet-4-6",
  "budget": {"wall_seconds": 14400, "max_requests": 400},
  "tasks": [
    {
      "name": "bugfix-1",
      "category": "bugfix",
      "workspace": "work/bugfix-1",
      "prompt_file": "prompts/bugfix-1.md",
      "acceptance_argv": ["go", "test", "./..."],
      "acceptance_timeout_seconds": 900,
      "summa42_checkout": "work/bugfix-1-summa42",
      "case_id": "case_<real-summa42-case-id>",
      "bare_result_file": "runs/bugfix-1/bare.json"
    }
  ]
}
```

`budget.wall_seconds` and `budget.max_requests` must equal the limits the
Summa42 Project gives the same task. `bare_result_file` is produced by the
runner below; it is not hand-written.

`summa42_checkout` is the path to the checkout of the candidate commit
produced by Summa42 for that task — the code whose acceptance run scores the
Summa42 half, not the bare baseline workspace. Like the other relative paths
in the spec, it resolves against the spec's directory, and it must point to a
directory. When the case state is `CLOSED` or `READY_FOR_VERIFICATION`, the
harvest (`scripts/parity_benchmark.py`, F09) runs the task's
`acceptance_argv` in that checkout via `run_summa42_acceptance`, in the same
pinned image as the bare half, and requires the same acceptance command to
exit `0` for the case to count as completed. If the case is in one of those
states and the spec has no `summa42_checkout`, the harvest refuses with a
clear error instead of scoring the bare workspace or guessing a checkout.
Set the field for every task whose case may reach `CLOSED` or
`READY_FOR_VERIFICATION` before harvesting.

## 5. Run the bare baseline

Build the Box and run the standalone credential proxy through the helper. The
helper starts the proxy, waits for its socket, runs the harness in the hardened
container with the prompt on stdin, stops the proxy, reads the real usage
totals, then runs the acceptance command in a fresh container.

```bash
go build -o /tmp/summa42-box ./cmd/summa42-box
go build -o /tmp/summa42 ./cmd/summa42

python3 scripts/parity_benchmark.py \
  --spec /path/to/benchmark-spec.json \
  --run-bare bugfix-1 \
  --run-dir /path/to/runs/bugfix-1 \
  --bare-out /path/to/runs/bugfix-1/bare.json \
  --box-bin /tmp/summa42-box \
  --oauth-cred-file ~summa42-model/.claude/.credentials.json
```

Repeat with `--run-bare feature-1` and `--run-bare greenfield-1`.

The helper records, from the run itself:

- `completed` — acceptance command exit code is `0`;
- `wall_seconds` — measured around the container run;
- `input_tokens` / `output_tokens` / `requests` — the proxy's settled totals;
- `harness_exit_code`, `harness_is_error`, `harness_json_ok` and the
  acceptance exit code for diagnosis;
- the harness output, stderr and acceptance log under `--run-dir`;

and it refuses to continue if the usage file is missing an integer total. A
harness killed by the entrypoint's `timeout -s KILL` wall limit exits `137`
(`128+SIGKILL`); that is recorded, not retried silently.

## 6. Run the Summa42 half

For each task, file the issue in the benchmark repo, let `summa42-box` run it
with the Project manifest's `sandbox_image` pinned to the same digest, the same
model profile and the same budget, and keep the case ID.

The Project manifest needs, at minimum, the real fields (see
`internal/project/manifest.go`):

```json
{
  "schema_version": 1,
  "project": "m1a-t6-parity",
  "agentic": "required",
  "sandbox_image": "ghcr.io/sofiaflux/summa42-sandbox@sha256:<digest>",
  "data_class": "public",
  "workspace_root": "/path/to/workspaces",
  "repositories": [
    {
      "id": "benchmark",
      "host": "github.com",
      "repository": "SofiaFlux/summa42-sandbox",
      "local_path": "/path/to/summa42-sandbox",
      "base_branch": "main",
      "validation": {"commands": [["go", "test", "./..."]], "user": "summa42-validate"}
    }
  ],
  "models": {
    "producer": {"profile": "claude", "model": "claude-sonnet-4-6"},
    "reviewer": {"profile": "claude", "model": "claude-sonnet-4-6"}
  },
  "limits": {"max_steps": 40, "remaining_budget": 400, "max_repairs": 2},
  "sandbox_limits": {
    "pids": 256,
    "memory_bytes": 2147483648,
    "cpus": 2,
    "tmpfs_bytes": 268435456,
    "max_attempt_wall_time": "4h"
  }
}
```

`limits.remaining_budget` is in the Box's budget unit; the benchmark spec's
`budget.max_requests` is the proxy's per-run request cap. Record both, and keep
them the same for both halves.

Do not start the Summa42 half from a workspace the bare half already modified:
greenfield and feature runs each get their own repository state or issue.

## 7. Generate the official results file

Only after every task has a real `case_id` and a real `bare_result_file`:

```bash
python3 scripts/parity_benchmark.py \
  --spec /path/to/benchmark-spec.json \
  --home ~/.summa42 \
  --out docs/superpowers/research/2026-12-01-m1a-t6-parity-benchmark-results.md
```

The reporter shells out to `summa42 --json case report <case-id>` for every
row and refuses a task whose bare result is missing a measurement. It never
calls the model and never edits a report by hand.

Then, and only then, add the narrative sections around the generated table:

- model and harness versions, image digest, budget, date;
- every task where `bare_completed` is true and `summa42_completed` is false,
  with its root cause;
- for each such gap, the executor change that closes it (never a relaxed
  control);
- known limits (no money ledger yet, stdlib-only fixtures, single host).

## 8. Repeat

Re-run the suite when the model, the harness, the sandbox image, the proxy, the
executor or the budget enforcement changes. Keep prior results files; do not
overwrite them.

## 9. Troubleshooting

| Symptom | Cause | Action |
| --- | --- | --- |
| `listen on 127.0.0.1:80` error | runtime does not set `ip_unprivileged_port_start=0` | use a runtime that does; do not add capabilities |
| `proxy bridge not started` in acceptance logs | acceptance runs without a proxy socket | expected; acceptance must not need the model |
| proxy exits before its socket appears | bad credential path, port, or flags | read `<run-dir>/proxy.log` |
| harness exits `137` | entrypoint wall limit reached (`timeout -s KILL`) | record the timeout; inspect the acceptance result |
| `request_cap` refusals | `budget.max_requests` reached | record the cap hit; raise the budget only by Owner decision |
| `claude native binary not installed` during build | npm skipped the platform package | rebuild with `--build-arg NPM_REGISTRY=https://registry.npmmirror.com` |
| `summa42 case report` fails | wrong `--home` or case ID | fix the spec; do not hand-write the row |
