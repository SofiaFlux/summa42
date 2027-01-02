# Current State

Reverse-engineering audit of the codebase as inherited on 2026-12-02, before any
new implementation work, at `main` @ `d9a4ff8`. The statements about what is wired
and which fix cards are open were brought up to `main` @ `ef729c6` on 2026-12-21;
the verification section keeps both runs apart.

This document records what exists, what is verified, and what new code must
respect. Where it disagrees with `README.md`, the disagreement is listed under
Tech Debt; the plan (`docs/superpowers/plans/2026-11-11-development-plan.md`)
remains the binding statement of intent.

## Architecture

One Go module (`github.com/SofiaFlux/summa42`), a local-first single-Cube
monolith with two binaries:

- `cmd/summa42` — Owner/operator CLI (cobra): init, status, mission, project,
  envelope, approvals, approve/reject, board, task, cases/case, inspect,
  emergency, policy, feedback, experience, backup.
- `cmd/summa42-box` — the Box runtime and the flag-driven `run-*` pipeline
  drivers plus `serve`; 71 Go files (22 non-test) covering GitHub,
  repo/greenfield, ADO, triage, plan, implement, validate, review, publish,
  agentic sandbox, notifier and inbox intake.

The Box composition root is `internal/runtime/box.go`; it opens the SQLite
store and wires every kernel service into a `Box` struct. SQLite is the sole
source of truth (WAL, `synchronous=FULL`, foreign keys, `BEGIN IMMEDIATE`),
with 41 goose migrations (`internal/state/sqlite/migrations`, latest `00041`,
next free `00042`). Evidence lives beside the database; the Owner home
(`$SUMMA42_HOME`, default `~/.summa42`) holds keys and config (mode `0600`).

Execution model: Collective → Project (M2) → Mission → Case/Task → fenced
Attempt lease → model call or deterministic executor → Evidence → independent
verification → review → publication through the external-operation boundary.
Agentic implementation is partly wired behind an OCI sandbox path with
`--network=none`, a Unix-socket proxy, an audited image, offline bundle export
and `git fsck`. CI runs it end to end on a real Docker daemon with the real sandbox
image and a scripted model provider (`F12`, `F53`); no run with a live model is
recorded. A deterministic large-work estimator (`F58a` Part 1) runs before the
first planning model call in shadow mode and holds nothing: it records
a `small`/`large`/`unknown` verdict with its signals as evidence,
measured against the signed manifest scope even when the Project is
`agentic: off` (`F64`; the gates still ignore that scope), and
`summa42-box large-work-report --mission <id>` prints the estimates
beside structured case facts, counting a case without a record as a
gap. Greenfield grounding (`F27`) pins the whole tree of an empty or
scaffold-only repository under a separate snapshot schema, with the signed
manifest's `sandbox.greenfield` mark as the authority and the pinned tree
re-checked at implement, code review and publication. The C5 cards of the fix plan are merged except the follow-up `F56`; open
for M1A are `F60`, `F61` and `F63`
(`docs/superpowers/review/fix-plan.md`).

```text
cmd/summa42 (CLI)             cmd/summa42-box (Box, run-* drivers, serve)
        \                         /
         \-- internal/control ---/
                     |
             internal/runtime (Box)
   ┌──────────┬──────┴───────┬──────────────┬───────────────┐
 state/sqlite  purpose/project  execution/     ghtriage        teb
 (41 migr.)    board/scheduler  workflowcase   (GitHub loop)   (OCI, proxy)
                     |              |
        policy/approvals/operations/evidence/verification/audit
```

## Tech Stack

- Go 1.27.0 (toolchain 1.27.1), single module; no web framework.
- SQLite via `modernc.org/sqlite` (pure Go) + `pressly/goose` migrations.
- Embedded OPA (`open-policy-agent/opa`) for policy v2; Ed25519 principals;
  MCP Go SDK for the read-only ADO adapter; cobra/pflag for the CLI.
- Linux-first runtime (systemd unit under `deploy/`), OCI through Docker/Podman
  for the strong enforcement profile; native paths are explicitly
  `UNENFORCED`/`PARTIAL`.
- Tests: standard `testing`, real SQLite through `internal/testutil`, plus
  cross-cutting `tests/acceptance`; 1,559 `Test*` functions. CI (GitHub
  Actions) runs on a push to `main` and on manual dispatch, not on PR commits
  (`F57`): gofmt, Python tests, acceptance, `go test ./...`, a bootstrap smoke
  test, `-race`, `go vet`, build, SQLite spike, an OCI acceptance job with the
  real-daemon agentic tests and the egress probe (`F12`, `F53`), and the
  protected-path gate. Open: `F41` (narrower `CODEOWNERS`) and `F42` (no check is
  required on `main`, the gate passes without an open PR, and CI does not run
  `scripts/verify_docs.py`).

## Module Map

| Module | Responsibility | Key files |
|---|---|---|
| `cmd/summa42` | Owner CLI surface | `main.go`, `root.go`, `project_cmd.go`, `approvals_cmd.go`, `emergency_cmd.go` |
| `cmd/summa42-box` | Box startup, `run-*` pipeline, `serve`, agentic proxy/collect, project manifest wiring | `main.go`, `serve.go`, `ghpipeline.go`, `ghimplement.go`, `agentic_proxy.go`, `project_manifest.go` |
| `internal/runtime` | Composition root, Box lifecycle, leases, wake loop, run-manifest snapshot | `box.go`, `build_manifest.go` |
| `internal/state/sqlite` | Persistence, migrations, guarded transactions | `store.go`, `migrate.go`, `migrations/*.sql` |
| `internal/domain` | IDs, shared DTOs, time formatting | `id.go`, `types.go` |
| `internal/purpose` / `project` | Collective/Mission; Project records, signed manifest, child envelopes | `purpose/service.go`, `project/service.go`, `project/manifest.go` |
| `internal/board` / `scheduler` / `wake` | Work queue, fairness/round-robin, wake semantics | `board/service.go`, `scheduler/service.go`, `wake/service.go` |
| `internal/execution` / `workflowcase` / `workflow` | Attempt leasing and fencing; durable workflow ledger; step validation | `execution/service.go`, `workflowcase/service.go` |
| `internal/policy` / `approvals` / `operations` / `identity` | Fail-closed OPA, durable Owner approvals, external-operation boundary, Ed25519 | `policy/engine.go`, `approvals/service.go`, `operations/service.go`, `identity/signer.go` |
| `internal/evidence` / `verification` / `audit` / `resources` | Hash-bound evidence, independent verification, audit, resource ledger | `evidence/store.go`, `verification/service.go`, `resources/service.go` |
| `internal/emergency` / `containment` / `quarantine` / `detection` / `capacity` | Break glass, dead man switch, containment ladder, rogue signals, capacity limits | `emergency/service.go`, `containment/service.go`, `detection/detector.go` |
| `internal/ghtriage` (+ `climodel`) | GitHub issue → triage → plan → review → implement → validate → review → publish; agentic implement, checkpoint/resume, fan-out | `driver.go`, `agentic_implement.go`, `agentic_fanout.go`, `climodel/profile.go` |
| `internal/ghissue` / `ghpublish` | Issue intake as workflow cases; create-only draft-PR publication | `ghissue/observe.go`, `ghpublish/*.go` |
| `internal/repoworkspace` | Pinned checkout, candidate construction, bundle export/collect, Git-push publication, protected pipeline paths, dependency gate | `source.go`, `bundle_collect.go`, `push.go`, `dependency_gate.go` |
| `internal/teb` | OCI sandbox lifecycle, agentic proxy, registry proxy, mediated fetch, sandbox watcher | `provider.go`, `agentic_proxy.go`, `registry_proxy.go`, `mediated_fetch.go` |
| `internal/modelrun` / `executors` | Single model-launch point (separate OS users, emergency gate); deterministic/Codex executor adapters | `modelrun/*.go`, `executors/*.go` |
| `internal/adoreview` / `adomcp` / `adoeffects` | Azure DevOps observation, read-only MCP, PR effects | `adoreview/driver.go`, `adomcp/server.go`, `adoeffects/*.go` |
| `internal/fieldfeedback` / `feedbackgithub` / `experience` | Local dogfooding, sanitized export, learned executor preference | `fieldfeedback/*.go`, `experience/service.go` |
| `internal/notify` / `backup` / `casereport` | Discord notifier, local backup/restore, per-case report | `notify/notify.go`, `backup/backup.go`, `casereport/report.go` |
| `internal/company` / `obligation` / `invariant` / `attention` | Company OS profile: constructed in `runtime.Open`, no behavioural caller on a running path | `company/service.go`, `obligation/*.go`, `invariant/*.go` |
| `internal/runmanifest` | Immutable Attempt Run Manifest and provenance joins (not Context Projection) | `runmanifest/service.go` |
| `adapters/mcp` | Read-only MCP adapter (not wired into a command) | `server.go`, `tools.go` |
| `tests/acceptance` | Cross-cutting acceptance and architecture guardrails (R3/R5) | `architecture_test.go`, `vertical_slice_test.go`, `board_intake_pipeline_test.go` |
| `scripts` | Protected-path check, parity benchmark harness/runbook, docs link check, model-user setup, ACP bridge | `check_protected_paths.py`, `parity_benchmark.py`, `verify_docs.py` |

## Patterns to Follow

- **One package, one clear layer.** Kernel services are `internal/*` structs
  constructed in `runtime.Open`; command wiring lives in `cmd/*`; adapters are
  outside `internal` only when they are not part of the kernel.
- **Fail closed (target rule; open fixes tracked in `fix-plan.md`).** Policy
  compile/evaluation errors, unreadable emergency state, unknown outcomes and
  mismatched digests deny rather than default. Fail-open paths still open:
  board sync (`F33`). Errors are
  wrapped with `%w` (~1,000 sites); panics are limited to embedded data/ID
  invariants.
- **No fabricated state.** Evidence,
  verdicts, enforcement levels and "runs" claims must come from a real call or
  test (R4/R7). SQLite records are the only truth; model prose is untrusted
  input. The two gaps the review found (`F01`, `F25`) are merged.
- **Every effect goes through `internal/operations`, with one Owner exception.**
  Models never hold a credential and never call providers directly; the Box
  dispatches prepared operations after policy + approval. Open hardening cards
  track env token scope checks (`F37`). The exception (Owner, 2026-12-30,
  `F44`): the notifications `frozen` and `safe-mode` are sent directly, because
  a stopped Collective dispatches no operation. A third needs a new decision.
- **Migrations are append-only.** Add the next numbered file; never edit an
  applied one. No schema outside `internal/state/sqlite/migrations`.
- **Tests use the real kernel.** `internal/testutil` opens a real SQLite store;
  tests call real services, assert on persisted state and acceptance paths.
- **Configuration is explicit.** `$SUMMA42_HOME`, CLI flags and `SUMMA42_*`
  variables; per-Project behaviour is data in the Owner-signed
  `projects/<slug>/project.json`, not code.
- **CLI conventions.** `summa42` is cobra with `--json` stable DTOs; the Box is
  a flag-driven daemon/worker set (`run-*`, `serve`) without a subcommand tree.
- **Docs live under `docs/superpowers/`:** specs, plans, research, tasks,
  architecture; user-visible behaviour goes to `README.md` in the same change.

## Tech Debt (Do Not Introduce More)

1. **README drift (R7) — fixed in this change.** `README.md:273` said OCI TEB
   and `internal/runmanifest` were "Library only: not wired into execution",
   while `run-gh-implement` runs the OCI agentic path (`ghimplement.go`,
   `agentic_*.go`) and Run Manifests are written by `runtime.Open`. The same row
   called `internal/runmanifest` a "context projection compiler", which it is
   not. The M1A-T5/T7/T8 merges changed execution behaviour without touching the
   README table; the publication section still claimed the 64-file API limit
   after trusted `git push` publication landed.
2. **Projects partly wired (`F29`, `F31`–`F33`).** M2-T2…T5 shipped
   `summa42 project`, signed manifests, child envelopes and fair multi-Project
   `serve`; manifest mode resolves the plan stage's base commit per pass from
   the tip of `base_branch` in the manifest's `local_path` (`F62`), with no
   fetch, so keeping that clone current stays the Owner's job. The worker is scoped to its Project and
   private Projects never use fallback reviewers (`F05`–`F07`, merged). A case keeps the Project that registered it, and every
   stage of a scoped pipeline takes only that Project's cases (`F50`). Still
   open: long steps are cut by the pass timeout (`F32`), and `PAUSED` enforcement, the
   signing prompt and board sync (`F29`, `F31`, `F33`); legacy rootless
   envelopes belong to the default Project (`F30`).
3. **R3 gate checks imports, not calls.** `tests/acceptance/architecture_test.go`
   only proves a package is a `go list -deps` dependency of `cmd/...`. Company OS
   packages (`company`, `obligation`, `invariant`, `attention`) pass because
   `runtime.Open` constructs them, yet the README states they are never called
   by a running path. The guardrail therefore does not detect shelfware by
   itself. Code only tests call today: `ContextCompiler` and
   `MediatedCapabilityAuthorizer` (`internal/runmanifest/compiler.go`),
   `executors.NewCommandExecutor`, `teb.NewConnectProxy`; code nothing calls:
   `withPipelineValidatedUsers` (`cmd/summa42-box/main.go`) and `mcpSession`
   (`internal/adoeffects/effects.go`).
4. **Dependency direction is fuzzy at the composition root.** The plan says the
   Company OS profile may depend on the kernel, never the reverse, but
   `internal/runtime` (kernel) imports `company`, `obligation`, `invariant` and
   `attention` to construct them. It is wiring-only today; keep it that way.
5. **Plan section 1 is stale.** "Where the project stands" predates M2,
   M3-T3/T4, M9-T6/T8 and the wired OCI path. The plan is a protected document
   (R5), so only the Owner may refresh it.
6. **Claim drift is not tested.** `scripts/verify_docs.py` validates links, not
   whether README statements still match behaviour; nothing enforces R7 in CI.
7. **Agentic parity is unproven.** M1A-T6 is an `OWNER` card: the harness and
   runbook exist (`docs/superpowers/research/2026-12-01-m1a-t6-parity-benchmark-runbook.md`),
   but no live benchmark results file exists. Do not claim parity or
   "hours-long unattended application build" until the Owner runs it.
8. **Concentration and branch hygiene.** `internal/ghtriage` is ~27k lines in
   84 files and `cmd/summa42-box` has 71 files; the plan's R8 (~400 changed
   non-test lines per card) is the main defence. There are ~75 remote
   branches, mostly stale PR branches, and no release tags.
9. **`summa42-box --help` starts the Box** instead of printing help (flag-driven
   main). Use explicit flags; `--help` is not a safe discovery command.

## Integration Rules

Hard constraints for any new feature (from plan section 3, binding):

- **R1** one task card → one branch → one draft PR; never merge or mark ready.
- **R2** tests first, against real kernel services; a test that only checks its
  own inputs is a defect.
- **R3** every new package/table has a caller under `cmd/` in the same change,
  with an acceptance test; new migrations use the next number (`00042` today).
- **R4** never fabricate model output, verdicts, confidence, usage or success.
- **R5** protected paths need the Owner; do not touch them without a card that
  says so (`docs/VISION.md` is never changed by an agent).
- **R6** authority only narrows; no new `go.mod` dependency without a card.
- **R7** update the README row in the same PR that makes a claim true.
- **R8** keep non-test diffs to roughly 400 lines; split instead of growing.
- **R9** run `make verify-fast` while working and `make verify` before a PR,
  with `GOCACHE=/tmp/summa42-full-go-cache`, as an unprivileged user.
- **R10** stop on unmet dependencies, unanswered Owner questions, mismatched
  code/card, unrelated failing tests, or a protected-path change.
- **R11** PR body cites `Closes #<card issue>` / `Part of #<epic>`; do not
  manage issues or discussions.
- **R12** no agent-to-agent channel: only Box evidence may cross Attempts; no
  shared writable role directory, no model-held effect credential.

## Verification Evidence, 2026-12-21

Run on `main` @ `ef729c6`:

- `go build ./...`, `go vet ./...` — pass; `gofmt -l .` — empty.
- `go test ./... -count=1` — pass for every package. `internal/ghtriage` and
  `internal/repoworkspace` were run as an unprivileged user; as root they refuse
  to start their validation-user tests (fix plan §2 rule 5).
- `python3 -m unittest discover -s scripts -p 'test_*.py'` — 152 tests, pass.
- `scripts/verify_docs.py` over all tracked Markdown — all links valid.
- CI on the push of `ef729c6` — every job green, `go-race` and `oci-acceptance`
  included.

Not run: `govulncheck` (its database was not reachable), a live model run, and the
parity benchmark.

## Verification Evidence, 2026-12-02

Run on 2026-12-02 against `d9a4ff8`:

- `go build ./...` — pass.
- `go test ./... -count=1 -timeout 30m` — pass (all packages, exit 0).
- `go vet ./...` — pass; `gofmt -l .` — empty.
- `python3 -m unittest discover -s scripts -p 'test_*.py'` — 124 tests, pass.
- `git ls-files -z '*.md' | xargs -0 python3 scripts/verify_docs.py` — all
  links valid.
- `go list -deps ./cmd/...` vs `go list ./internal/...` — 53 of 57 internal
  packages reachable from `cmd/`; the four exceptions are exactly the
  architecture-test allowlist (test helpers/security corpus).

Not run in this review: `go test -race ./...`, the Docker OCI acceptance job,
`make verify` end-to-end, and any live model/parity benchmark.
