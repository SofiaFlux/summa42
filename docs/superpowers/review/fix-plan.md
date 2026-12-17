# Review results, recommendations and fix plan

Scope: every change from the development plan (`2db7d4a`, 2026-11-11) to `c68858f` (2026-12-03), reviewed in eight
clusters. The findings are in `C1.md` to `C8.md` in this directory. A reference like `C5.md:21` points to the finding
that starts at that line.

This file has three parts:

1. Verdicts and a recommendation for each review.
2. Rules for the agent that fixes the code. They are written so that Sonnet or a cheaper model can follow them.
3. Fix cards, in order of execution.

## 1. Verdicts and recommendations

| Cluster | Scope | Verdict | H | Recommendation |
|---|---|---|---|---|
| C5 | M1A-T3 agentic implement | BLOCK | 3 | Do not run `agentic: required/preferred` on any real repository until F01, F02, F10 to F14 are merged. Mark the README row "partly wired" now (F48). |
| C6 | M1A-T4 checkpoints, T7 dependency gate, T5 large/greenfield | BLOCK | 2 | Get the Owner's decision on the T5 spec first (F00). Then close the two holes that widen authority: F02 (sub-task scope) and F03 (dependency gate fails open). Until then, keep `publish_mode: git_push` and fan-out disabled in manifests. |
| C8 | M2 Projects | REVISE | 3 | Run multi-project `serve` with one Project only until F05 and F06 are merged. Do not use `data_class: private` with fallback reviewers until F07 is merged. |
| C4 | M1A-T2 leases, M1A-T8 proxy | REVISE | 1 | M1A-T2 is fine and can stay. The proxy needs F04 (one line, do it first), then F18 to F22. |
| C3 | M9 containment | REVISE | 1 | F08 is a one-line fix that unblocks every install, so do it immediately. The rest are hardening (F34 to F37). |
| C7 | M1A-T6 parity benchmark, #193 audit | REVISE | 1 | Do not start live benchmark runs until F09 and F45 are merged: the numbers would favour Summa42 for the wrong reasons. Correct the README claims now (F48). |
| C1 | #186 guardrails, backups, notifications | REVISE | 0 | The gates work. The real control (CODEOWNERS and required checks) is narrower than the gate, which needs the Owner (F41, F42). Do not rely on `backup restore` for a live recovery until F43 is merged. |
| C2 | Approval outlives Attempt | REVISE | 0 | The core is sound. Add the missing lifecycle (F38 to F40). These are small, low-risk cards. |

General observations, for the next round of implementation:

- **Mock-only tests.** The main pattern behind the BLOCKs is that tests passed against a fake `docker`, a stub runner or a direct function call, while the production path was never exercised. A new card should not be accepted without one test that goes through the `cmd/` entry point (R3) and, for OCI, one real-daemon test (F12).
- **Fail-open defaults.** These recur in 8 places: errors swallowed with `_ =`, a nil recorder, a missing file read as an empty list, and an interface check that returns "allow". Section 2 makes "fail closed on error" a rule for every card.
- **Claim drift.** The README and `current_state.md` were updated to "Runs" on the strength of mock tests. F48 fixes the text now, and each card updates its own README row when it lands.
- **Process.** The T5 BUILD cards merged on a spec still marked Draft (R10). Several commits exceed R8. Several named card tests do not exist. The fixer should check the card's named tests as part of Done.

## 2. Rules for the fixing agent

Read this section and AGENTS.md before every card. Plan rules R1 to R12 still apply.

1. **One card per branch and draft PR.** Branch name: `fix/<card-id>-<short-name>`, from the current `main`. Do not mix cards.
2. **Test first.** Write the test named in the card. Run it and see it fail for the reason the finding gives. Then change the code. Then see the test pass. Paste both runs, the failing one and the passing one, into the PR body.
3. **Stay inside the card.** Change only the files the card lists, plus their `_test.go` files. If a fix needs another file, stop and write down why in the PR. Do not refactor nearby code.
4. **Fail closed.** When something cannot be read, parsed, verified or recorded, return an error, hold or refuse. Never `continue`, never `_ =` on a gate, and never default to "allow".
5. **Verification before Done:**
   ```
   export GOCACHE=/tmp/summa42-full-go-cache
   gofmt -l . ; go build ./... && go vet ./... && go test ./<touched packages> -count=1
   ```
   As root, tests that use `summa42-validate-test` fail with "can read ... refusing to start". That is environment noise. Run those tests as a non-root user, or say in the PR that they could not run. Never mark them as passed.
6. **Docs.** If the card changes behaviour that README.md or `docs/superpowers/specs/current_state.md` describes, fix that sentence in the same PR. Run `python3 scripts/verify_docs.py <changed .md files>`.
7. **Tiers.** Each card has a tier:
   - `S`: Sonnet or a cheaper model can do it alone.
   - `S+`: Sonnet does it, and Opus (or a second, different model) reviews the diff before merge.
   - `O`: needs a design decision. Opus or the Owner writes a short decision note first, in the card's PR or a spec amendment. After that, the build part is `S`.
   - `OWNER`: touches a protected path (R5), or needs the Owner's signature or decision. Prepare the PR, but do not merge it.

   A weaker model must skip `O` and `OWNER` cards rather than guess. Section 2.1 lists exactly when to stop and hand over.
8. **Ordering.** Waves run in order. Cards inside a wave are independent unless `After:` says otherwise, so they can be done in parallel or in any order.
9. **Done.** The card is done when all of these hold: its test passes, verification passes, the docs are fixed, and the finding lines in the card are addressed. Then set the card's status in the table at the end of this file.

### 2.1 Stop and hand over to Opus

This applies to Antigravity, Gemini, Sonnet, DeepSeek, Big Pickle and every other model that is not Opus. When any
trigger below fires, **stop writing code at once**. Do not try a workaround, do not guess, and do not "fix it a little".
Write the handover described below, set the card's status to `needs Opus`, and end the session. Stopping is the correct
outcome, not a failure.

**Stop before starting the card if:**

- S1. The card's tier is `O`, and the card's PR has no decision note from Opus or the Owner yet.
- S2. The card's tier is `OWNER`. Prepare the branch if the card says so, but do not merge, and say that the Owner must act.
- S3. An `After:` card is not merged yet.

**Stop during the card if:**

- S4. The test-first step cannot be made to fail for the reason the finding gives. Either the test passes on unchanged
  code, or it fails for another reason. The finding may be wrong or the code may have moved.
- S5. The code at the cited `file:line` does not match the finding, and you cannot find the same code within about
  50 lines or by grep.
- S6. The fix needs a file the card does not list, or a new migration, or a new package. The exception is a `_test.go`
  file next to a listed file.
- S7. The fix touches a protected path (`scripts/check_protected_paths.py` lists them). Examples: `AGENTS.md`,
  `internal/modelrun/`, `internal/approvals/`, `internal/emergency/`, `.github/`, `go.mod`, `Makefile`,
  `scripts/setup-model-user.sh`.
- S8. The fix would change what a gate allows, beyond what the card's Change line says. A gate is a security check,
  scope check, policy, approval, data class or containment check.
- S9. Two attempts to make the new test pass have failed. Another attempt means a third.
- S10. An existing test fails, other than the known root noise ("can read ... refusing to start"), and the cause is not
  obvious from the card's change.
- S11. The card, the spec and the code disagree on what the behaviour should be.
- S12. You are not sure. If you would have to write "I assume", "probably" or "it seems" in the PR, that is a stop.

**Stop after the card if:**

- S13. The card's tier is `S+`. Open the PR as a draft, fill in the handover with "ready for Opus review", and do not
  merge. Opus (or the Owner) reviews the diff and merges.

**Handover.** Put it at the top of the draft PR body, or in `docs/superpowers/review/handover/<card>.md` when there is no
PR yet:

```
## HANDOVER TO OPUS
Card: F<nn>   Trigger: S<n>   Model: <your model name>
Branch / commit: <branch> @ <sha>
Done so far: <one line per finished step; "nothing" is fine>
Stopped because: <the exact observation: file:line, command, output (shortest relevant part)>
Question for Opus: <one question that, once answered, lets a cheap model continue>
Do not: <anything you suspect is a trap, e.g. "do not widen the scope check">
```

Then set the card's row in the status table to `needs Opus (S<n>)`.

When Opus answers, it writes the decision under the handover. The card goes back to `todo` with the same tier, or to
`S` if the decision removes the need for judgement, and any model can continue from the decision.

## 3. Fix cards

Card format: **Findings** (lines in C*.md), **Files**, **Test first**, **Change**, **Done when**.

### Wave 0: decisions (no code)

**F00 `OWNER`: decisions. Done on 2026-12-07.** The Owner decided:
- (a) The M1A-T5 spec is **approved with amendments**. They are recorded in its §7 (one scope, F02; shared limits, F26; full greenfield, F27; separate registry and fetch caps, F21).
- (b) The planner does **not** produce `sub_tasks` until F02 is merged. Production refuses a plan carrying them (new card F49).
- (c) Registry and fetch requests are **not** charged to the model envelope. They get their own per-Attempt request and byte caps (F21).
- (d) Notifications go **through `internal/operations`**: a send is an external operation with reconciliation, and no deviation is accepted (F44 becomes `O` then `S+`).
- (e) Greenfield grounding is **implemented in full**, per spec §3.1 and §3.2.3 (F27 becomes `O` then `S+`).
- (f) A multi-project `serve` pass **starts or continues a lease and yields**. Execution runs under its own lease and the manifest wall time, not under the pass deadline (F32 becomes `S+`).

### Wave 1: authority and security holes (H findings, small fixes first)

**F04 `S`: fetch uses the repository's effective data class.**
- Findings: C4.md:18.
- Files: `cmd/summa42-box/ghimplement.go` (around line 177).
- Test first: `TestFetchRefusedForPrivateRepoInPublicProject`. The Project is `public` and the repository is `private`. A `/s42/fetch` call must be refused.
- Change: `DataClass: string(r.EffectiveDataClass(m.DataClass))`.
- Done when: the test passes, and grep shows no other `string(m.DataClass)` passed to fetch or registry config.

**F08 `S`: setup script exits 0 after a successful run.**
- Findings: C3.md:22.
- Files: `scripts/setup-model-user.sh` (around line 479), `scripts/test_setup_model_user.py`.
- Test first: a Python test that defines a bash function which calls `purge_overscoped_logins` and then returns. Under `set -u`, the exit status must be 0.
- Change: remove the `trap ... RETURN`. Call `rm -f -- "$tmp"` explicitly before every `return` in that function.
- Done when: the test passes and `bash -n` is clean.

**F03 `S`: dependency gate fails closed and parses real cases.**
- Findings: C6.md:32, C6.md:37.
- Files: `internal/repoworkspace/dependency_gate.go`, `internal/repoworkspace/dependency_gate_test.go`.
- Test first:
  - `TestUnreadableManifestHolds`: a `package.json` larger than 256 KiB, a non-UTF-8 file, and invalid JSON. Each case must produce a hold packet.
  - `TestAliasAndUrlSpecsHold`: `npm:evil@4.0.0`, `git+https://...`, `file:../x`.
  - `TestTildeEqualsMajorChangeHolds`: `foo~=1.2` changed to `foo~=2.0`.
  - `TestRequirementsOptionLinesHold`: new `-e`, `--extra-index-url` and `-r` lines.
  - `TestCargoAllDependencyTables`: dev, build and `[dependencies.x]` tables.
- Change:
  - Where the tip manifest is changed but unreadable or unparseable, emit an "unparseable manifest" packet. Do not `continue`.
  - Any version spec that is not a plain semver range holds.
  - Fix the operator list typo `~=,>=`.
  - Hold on option lines.
  - Parse every Cargo dependency table.
- Done when: all five tests pass and the existing T7 tests still pass.

**F07 `S`: private Projects never use non-ZDR fallback reviewers.**
- Findings: C8.md:19.
- Files: `internal/project/manifest.go` (validation near lines 323-329), `cmd/summa42-box/project_manifest.go` (around lines 245-247), tests.
- Test first:
  - `TestPrivateProjectRejectsFallbackReviewers`: the manifest validation fails.
  - `TestManifestModeNeverUsesDefaultFallbackFile`: in manifest mode the default file is not used.
- Change: in validation, refuse a non-empty `fallback_reviewers_file` when the effective data class of any repository is `private`. In manifest mode, never fall back to the `~/.summa42/fallback-reviewers.json` default.
- Done when: both tests pass.

**F05 `S+`: a Project pass runs only that Project's tasks.**
- Findings: C8.md:17.
- Files: `internal/scheduler/service.go` (`loadEligibleTasks`), `cmd/summa42-box/main.go` (`runWorker` flags), `cmd/summa42-box/serve.go` (around lines 478-490).
- Test first: `TestProjectPassDoesNotLeaseOtherProjectsTask`. Create two Projects, each with one eligible task. Run `runWorker --once --project A`. It must lease A's task and leave B's task `ELIGIBLE`.
- Change: add a `--project` filter that reaches `scheduler.Next`, using a `WHERE` clause on the resolved project id. Multi-project `serve` passes it for each pass.
- Done when: the test passes through `runWorker`, not through a stub.

**F06 `S+`: the fairness cursor survives across passes.**
- After: F05.
- Findings: C8.md:18.
- Files: `internal/scheduler/service.go`, `cmd/summa42-box/serve.go`, a new migration (next free number), and the acceptance schema test.
- Test first: `TestBusyProjectDoesNotStarveQuietOneAcrossPasses`. Project A has 5 tasks and Project B has 1. Run real `runWorker --once` passes. B's task must be leased within 2 passes.
- Change: since F05 makes each pass project-scoped, the fairness order lives in `serve`'s coordinator: rotate through Projects and remember the last served Project in the coordinator, not in `scheduler.Service`. Add a migration only if the order must survive a restart. Recommended: in memory in the coordinator, because `serve` is one process.
- Done when: the test passes with real tasks, not a stub runner.

**F02 `O` then `S+`: one scope function for collection, replay and fan-out.**
- Findings: C5.md:22, C6.md:28, C6.md:33, C6.md:51.
- Decision (Opus): the allowed scope is (plan `AllowedPaths`) ∩ (manifest `allowed_paths` ∪ `allowed_prefixes`), minus pipeline paths. An empty scope refuses. Greenfield replaces only the manifest part, and only for a repository marked greenfield in the signed manifest. Sub-task paths must be a subset of this scope.
- Files: `internal/ghtriage/implementation.go` (`pathInOwnerScope`), `internal/ghtriage/agentic_implement.go` (lines 174-175, 450-451), `internal/repoworkspace/bundle_collect.go:405` (`pathPermitted`), `internal/ghtriage/agentic_fanout.go:123-133`, `internal/ghtriage/plan.go` (`pathOutside`).
- Test first:
  - `TestAgenticCandidateOutsidePlanScopeRefused`
  - `TestEmptyScopeRefuses`
  - `TestSubTaskPathOutsidePlanScopeRejectedAtPlanning`
  - `TestReplayUsesSameScopeAsCollection`
- Change: add a function `OwnerScope(plan, manifest) Scope` in one place and call it from all four sites.
- Done when: the four tests pass, and grep shows no other scope check in those files.

**F01 `S+`: the write-mode gate uses real evidence.**
- Findings: C5.md:21, C5.md:32.
- Files: `internal/ghtriage/agentic_implement.go:355`, `cmd/summa42-box/agentic_probe.go` (copy its pattern from around line 206), `internal/teb` (probe).
- Test first: `TestWriteArgsRefusedWithoutEgressAssessment`. When the inspect or the egress probe fails, `ResolveWriteArgs` is not reached and the Attempt fails closed.
- Change: run the pre-start inspect and an in-container negative egress probe (a public IP and the host must be unreachable) first. Pass the real `InspectVerified` and `egress.Verified()` values. Set `DirectGeneralEgressBlocked` from the probe, not from the inspect.
- Done when: the test passes, and grep finds no literal `true, true` passed to `ResolveWriteArgs`.

**F09 `S`: parity halves are scored by the same measure.**
- Findings: C7.md:27.
- Files: `scripts/parity_benchmark.py`, `scripts/test_parity_benchmark.py`.
- Test first: `test_summa42_completed_requires_acceptance_pass`. A case in `READY_FOR_VERIFICATION` whose acceptance command fails must be `completed: false`.
- Change: run the same `acceptance_argv` in the same image on a checkout of the Summa42 candidate commit. Define `summa42_completed` from that exit code.
- Done when: the test passes.

**F49 `S`: production refuses `sub_tasks` until F02 is merged.**
- Decision F00(b).
- Findings: C6.md:33, C6.md:40.
- Files: `internal/ghtriage/plan.go` (plan validation), `internal/ghtriage/agentic_implement.go:161`.
- Test first: `TestPlanWithSubTasksRefusedInProduction`. A plan carrying `sub_tasks` fails validation, and no fan-out runs.
- Change: reject a non-empty `SubTasks` in plan validation, with an error naming this card. The fan-out tests construct their input directly and keep running.
- Done when: the test passes. F02's PR removes this refusal, and says so in its body.

### Wave 2: make the agentic path real (C5)

**F13 `S`: agentic config errors fail closed.**
- Findings: C5.md:24.
- Files: `cmd/summa42-box/ghimplement.go:129-145`.
- Test first: `TestAgenticRequiredFailsClosedOnConfigError`. When `VerifyActiveManifest` fails for a Project that binds this repository, the command exits non-zero, and no JSON-stage implementation runs.
- Change: return these errors. When the result is `preferred` and a fallback happens, record `implementation.fallback.v1` evidence.

**F10 `S`: the agent receives the accepted plan.**
- Findings: C5.md:23.
- Files: `internal/ghtriage/agentic_implement.go:355-376`, `internal/teb/oci.go` (mount).
- Test first: `TestAcceptedPlanReachesHarness`. The fake docker script must find the plan text in the read-only mounted file, or on stdin, and fail otherwise.
- Change: write the plan to a Box-owned file, mount it read-only at `/task/plan.md`, and pass the prompt "Implement the plan in /task/plan.md" as the harness's task argument. Follow the fan-out `extraEnv` pattern in `agentic_fanout.go:147` for the variable name.

**F11 `S`: no provider route without a credential.**
- Findings: C5.md:25, C4.md:21.
- Files: `internal/teb/agentic_proxy.go:104-113`, `cmd/summa42-box/ghimplement.go:154-183`.
- Test first:
  - `TestProviderRouteWithoutTokenProviderRefused`: the constructor returns an error.
  - `TestImplementRouteInjectsOAuth`: the route built in `cmd/` carries the T8-b `TokenProvider`.
- Change: require a `TokenProvider` on every provider route. Wire the OAuth provider in `cmd/summa42-box`. Add the `/v1/messages/count_tokens` route.

**F14 `S`: image audit and helper containers fail closed and are killable.**
- Findings: C5.md:30, C5.md:31.
- Files: `internal/teb/image_audit.go`, `internal/teb/bundle_export.go:80`.
- Test first:
  - `TestImageAuditFailsWithoutOKSentinel`: empty output gives `Passed: false`.
  - `TestExportContainerKilledOnFreeze`.
- Change: require the `OK` line and exit code 0. Mount an empty temp directory instead of the workspace. Run both containers through `WatchAndRun` with the Attempt's `CheckAlive`.

**F15 `S`: checkpoints do not block the kill check, and failures are signalled.**
- Findings: C5.md:33, C6.md:35, C6.md:45.
- Files: `internal/teb/sandbox_watcher.go:241-249`, `internal/ghtriage/agentic_checkpoint.go`.
- Test first:
  - `TestKillLatencyBoundedDuringCheckpoint`: a freeze during a slow checkpoint kills the sandbox within 5 s.
  - `TestRejectedCheckpointEmitsHygieneSignal`.
  - `TestCheckpointNotStoredAfterLeaseLoss`.
- Change:
  - Run the checkpoint in its own goroutine with a context that is cancelled when `CheckAlive` fails.
  - Pass the error to a handler that records evidence and emits the hygiene signal.
  - Check the fence inside the transaction that stores the checkpoint.

**F16 `S`: workspace size is bounded.**
- Findings: C5.md:29.
- Files: `internal/teb/oci.go`, `cmd/summa42-box/ghimplement.go:164-169`.
- Test first: `TestDockerArgsCarryFsizeUlimit`. The argv includes `--ulimit fsize=<workspace_quota_bytes>`.
- Change: pass the manifest's `workspace_quota_bytes` as `--ulimit fsize` and set `nofile`. A real quota-backed volume is left to F12.

**F12 `O` then `S+`: real-daemon OCI test and workspace ownership.**
- Findings: C5.md:26, C5.md:27, C5.md:28.
- Decision (Opus): pick an ownership scheme from spec §2.1.3, `chown` to 65532 or a group-writable checkout, that works on rootful Docker (CI) and on rootless Docker.
- Files: `internal/repoworkspace/candidate.go`, `internal/ghtriage/agentic_implement.go`, `.github/workflows/ci.yml`. CI is a protected path, so this card is also `OWNER`.
- Test first: `TestOCIAgentBuildsGoModuleAndCommits` behind `-tags=oci`. It uses the real audited image and a fake model through the proxy that writes one file and commits. The candidate bundle must be collected. Add the missing named tests: `TestNoCredentialReachableInside`, `TestOnlyAllowlistedHostsReachable`, `TestDockerArgsRefusesNonPlaceholderCredentialEnv`.
- Done when: the tagged test runs in CI against a real daemon, and README.md:122 matches what is tested.

**F51 `S+`: the planner and plan review check sub-tasks against the manifest scope.**
- After: F02.
- Findings: F02 OPUS DECISION (c) in `docs/superpowers/review/handover/F02.md`; C5.md:22, C6.md:33.
- Problem: planning checks sub-tasks only against the plan contract (`planner.go:305`), never against the manifest. A sub-task inside the plan but outside the manifest passes planning and plan review, and fails deterministically only later, at the fan-out pre-check. That is fail-closed, but the cost is one planning model call, one review model call and one failed Attempt for a plan that was doomed at planning time.
- Files: `internal/ghtriage/planner.go`, `internal/ghtriage/planreview.go`, `cmd/summa42-box/main.go` (planner wiring), `cmd/summa42-box/ghplan_review.go`.
- Test first:
  - `TestPlannerRejectsSubTaskOutsideManifestScope`: a plan naming a sub-task inside the plan contract but outside the manifest scope is rejected at planning, before any review call.
  - `TestPlanReviewRejectsSubTaskOutsideManifestScope`: the same plan is rejected at plan review when the planner is bypassed.
- Change: give `Planner` (and, if wanted, `PlanReviewer`) the verified manifest for the repository, and reject at planning any sub-task outside `OwnerScope(plan, manifest)`. The manifest present at implementation time still governs the write; the planner check is an early failure, not a replacement. This card is for whoever writes the decision on turning sub-tasks on in the planner prompt (spec §7 item 2): until the prompt asks for `sub_tasks`, the check is dormant but tested.
- Done when: both tests pass, and a plan with an out-of-manifest sub-task fails before any model review call or Attempt starts.

**F53 `OWNER`: the egress probe runs in CI against a real daemon and the sandbox image.**
- After: F01.
- Findings: PR #208 (F01) review, 2026-12-11. No C5.md line: found while reviewing F01.
- Problem: `ProbeEgress` (`internal/teb/egress_probe.go:145`) was never run against a real Docker daemon with the real sandbox image. The probe script runs `python3 -c` in the image; the image has python3 and its entrypoint starts the bridge before the command, so Opus expects it to work — but that is an expectation, not evidence. F01's test is mock-only (fake docker).
- Note: `.github/workflows/ci.yml` is a protected path. Prepare the change; the Owner merges.
- Files: `.github/workflows/ci.yml` (`oci-acceptance` job).
- Test first: the CI step itself is the test. Add a step to the `oci-acceptance` job that builds `summa42-box` and runs `summa42-box agentic-probe --image <audited sandbox image>` against the real daemon (`cmd/summa42-box/agentic_probe.go` runs the image audit and `ProbeEgress`, and fails closed when the probe is inconclusive or negative). The step must fail the job when direct egress is reachable or the probe cannot run.
- Change: add the step, using the same pinned sandbox image reference F12's test uses (built or pulled the same way; record which in the PR).
- Done when: the step runs in CI on a real daemon, and the job goes red when the probe reports direct egress reachable.
- Extension (Owner decision, 2026-12-12): the same PR also makes CI faster, because the `test` job re-runs the whole suite twice (plain + `-race`) on one runner, and every branch push runs both a push run and a PR run. Scope, all in `.github/workflows/ci.yml`:
  1. Triggers: `pull_request` unchanged (green CI still required); `push` replaced by `workflow_dispatch` (manual runs on main) — the same commit already passed CI in its PR, so safety does not drop and the duplicate runs go away.
  2. Parallelism: split the `test` job into separate jobs (plain Go tests, `-race` Go tests, acceptance tests, Python tests, vet/build, smoke bootstrap) on separate runners; keep a `test` gate job that needs them all so the required-check name does not change.
  3. Cache: cache `GOCACHE` between runs (next to the module cache from `setup-go`).
  4. Docs-only fast path, strict: heavy jobs (including `oci-acceptance`) are skipped only when the PR diff contains exclusively `.md` files under `docs/`; a `changes` job lists the changed files and the gate fails when the list is anything else. An empty file list is not docs-only (fail closed, so empty-commit retriggers re-run the full suite). `protected-paths` always runs (it comes from the base commit and a PR cannot switch it off).
- Files (extension): `scripts/check_docs_only.py`, `scripts/test_check_docs_only.py`.
- Test first (extension): `test_check_docs_only.py` — 9 cases (all-md-under-docs passes, nested md passes, script under docs fails, md outside docs fails, code file fails, workflow file fails, empty list fails closed, uppercase extension fails, bare `docs` entry fails). For parallelism and cache the verification is the CI run itself (green runs on the PR).
- Change (probe step, corrected): build the sandbox image in CI from `deploy/sandbox/Dockerfile` at the PR head (F12's test does not exist yet, so there is no F12 image reference to reuse), resolve its digest with `docker image inspect`, and pass `sha256:<digest>` to `agentic-probe --image`. The step first runs `summa42 init` in a temporary `SUMMA42_HOME` (the probe opens the Owner Box, which needs an initialized home). The step asserts on the probe JSON (`egress_verified`, `image_audit_passed`, `inspect_verified`, `exit_code`, empty `enforcement_problem`): `agentic-probe` reports the assessment in JSON and exits 0 on a negative probe, so the plain command alone cannot fail the job.
- Done when (extension): the probe step runs in CI on a real daemon against the image built from the PR tree, and the job goes red when the probe reports direct egress reachable; the `test` gate is green on a PR that only splits the jobs; a docs-only PR runs only `changes`, `protected-paths` and the gate; a manual dispatch on main runs the full suite.

**F57 `OWNER`: CI triggers match the Owner's intent: push to main runs CI, PR commits do not.**
- After: F53.
- Findings: Owner decision 2026-12-12. F53 (PR #217) merged the triggers backwards: `pull_request` + `workflow_dispatch`, no `push`. The intent is: a push to main runs CI; a PR requires green CI (branch protection); but commits in a PR do not auto-trigger the pipeline — the human dispatches the build manually when ready, e.g. after 10 commits. The PR's green CI then comes from a manual dispatch on the PR branch head.
- Note: `.github/workflows/ci.yml` is a protected path. Prepare the change; the Owner merges.
- Files: `.github/workflows/ci.yml`, `scripts/ci_changed_files.py`, `scripts/test_ci_changed_files.py`.
- Test first: `test_ci_changed_files.py` — the helper lists the changed files for the event that triggered the run:
  - `test_push_lists_files_since_before`: a push with `before=<A>` and head `<B>` lists exactly the files `A...B` changed.
  - `test_push_zero_before_lists_nothing`: `before` all zeros (a push that creates a branch) lists nothing, so the checker fails closed to the full suite.
  - `test_dispatch_lists_files_since_merge_base_with_main`: a dispatch on a branch lists exactly the files `merge-base(main, HEAD)...HEAD` changed.
  - `test_dispatch_on_main_lists_nothing`: a dispatch on main itself lists nothing (the merge-base is HEAD), so the full suite runs.
  - `test_dispatch_docs_only_branch_lists_only_docs`: a dispatch on a branch whose diff against main is only docs lists only those files, so the unchanged skip conditions run only `changes`, `protected-paths` and the gate.
  - `test_unknown_event_lists_nothing`: any other event lists nothing (fail closed).
  For the `protected-paths` job the verification is the CI run itself (no script change: the gate already takes `--base`/`--head` and `PR_LABELS`).
- Change:
  - Triggers: `on: push: branches: [main]` + `workflow_dispatch`; remove the `pull_request` trigger. The required check `test` is unchanged; a PR gets its green CI from a manual dispatch on the PR branch head.
  - `changes` job: replace the PR-only diff with `scripts/ci_changed_files.py`, which prints the changed files for the event (push: `before...sha`; dispatch: `merge-base(origin/main, HEAD)...HEAD`, fetched first). The job feeds the list to `scripts/check_docs_only.py` as before; an empty list fails closed to the full suite. On any git error the helper prints nothing (full suite) and reports to stderr; it never fails the job.
  - `protected-paths` job: it currently runs only on `pull_request`, so removing that trigger would silently drop the Owner gate from PRs. Make it run on `workflow_dispatch` too: resolve the open PR for the dispatched branch via the API (`pulls?head=<owner>:<branch>&state=open`), then run the base commit's gate with that PR's base/head SHAs and labels (read live, so a re-run after the Owner sets the label sees it). On a push to main, or a dispatch on a branch with no open PR, there is no PR to check, so the job passes with a message. The gate script itself does not change.
- Done when: YAML parses; the new tests pass; `verify_docs.py` passes; pushing a commit to the PR branch starts no workflow run; a manual dispatch on the PR branch runs the full pipeline and the `test` gate is green on the PR head; a dispatch on a PR touching `.github/workflows/ci.yml` without the label fails `protected-paths`, and passes after the Owner sets `owner-approved-protected`.

### Wave 3: proxy correctness (C4)

**F18 `S`: SSE is streamed.**
- Findings: C4.md:19.
- Files: `internal/teb/agentic_proxy.go:402-410`.
- Test first: `TestSSEFirstEventArrivesWhileUpstreamHoldsStream`. The client reads the first event within 1 s while the upstream keeps the stream open.
- Change: add `Unwrap() http.ResponseWriter` and `Flush()` to `statusRecorder`.

**F19 `S`: settlement survives client disconnect.**
- Findings: C4.md:20, C4.md:32.
- Files: `internal/teb/agentic_proxy.go:290`, `registry_proxy.go:129`, `mediated_fetch.go:146,233`, `internal/runtime/proxy_usage.go:107`.
- Test first: `TestEarlyDisconnectSettlesUnknown`. The client closes mid-stream. The reservation must not stay `HELD`, and the usage row must be `UNKNOWN`.
- Change: settle with `context.WithoutCancel(r.Context())` and a 10 s timeout. Log settlement errors and raise a signal on them. Never use `_ =`.

**F20 `S`: fetch evidence is required.**
- Findings: C4.md:22.
- Files: `internal/teb/mediated_fetch.go:220-228`, `internal/runtime/proxy_usage.go:148-150`, `cmd/summa42-box/ghimplement.go:150-153`, `cmd/summa42-box/agentic_proxy.go:96-99`.
- Test first: `TestFetchRefusedWhenEvidenceCannotBeRecorded`.
- Change: `newMediatedFetcher` refuses a nil recorder. A recording error refuses the response and settles `UNKNOWN`.

**F22 `S`: OAuth credential file is safe across processes.**
- Findings: C4.md:26 to C4.md:29.
- Files: `internal/teb/oauth_token.go`.
- Test first:
  - `TestConcurrentRefreshRotatesOnce`: two providers on one file perform one refresh.
  - `TestRefreshPersistsBeforeSwap`
  - `TestRefreshWithoutExpiresInRefused`
  - `TestCredentialFileSymlinkRefused`
- Change: take an exclusive `flock`, re-read the file, and refresh only if the token is still expired. Write the file first, then swap the in-memory credentials. Open with `O_NOFOLLOW` and `fstat` the mode and UID.

**F21 `S+`: wire the registry proxy.**
- Decision F00(c): registry and fetch requests have their own caps and are not charged to the model envelope.
- Findings: C4.md:23 to C4.md:25.
- Files: `cmd/summa42-box/ghimplement.go:154-182`, `internal/teb/registry_proxy.go`, `internal/teb/agentic_proxy.go:333-335`.
- Test first:
  - `TestImplementConfigBuildsRegistryFromManifest`
  - `TestScopedNpmPackageAllowed` (request path `/@scope%2fname`)
  - `TestRegistryCapsSeparateFromModelEnvelope`
- Change: build `RegistryConfig` from `registry_allowlist`, `EffectiveDataClass` and the pinned BaseSHA. Set `GOPROXY` and `npm_config_registry` in the container. Decode one `%2f` after `@scope` on the npm route. Add separate request and byte counters, and wrap the body in `io.LimitReader`.

### Wave 4: checkpoints, fan-out, large work (C6)

**F23 `S`: a resumed Attempt must add a commit.**
- Findings: C6.md:34.
- Files: `internal/ghtriage/agentic_implement.go:432-442`, `internal/ghtriage/agentic_checkpoint.go:49-60`.
- Test first: `TestResumedAttemptWithNoNewCommitIsNotAResult`. Attempt 2 exits 0 without committing, and the result must be refused.
- Change: call `ValidateAttemptCheckpointResult` on the production path, and refuse when the tip equals the resume commit.

**F25 `S`: fan-out obeys the parent's lease and real verdicts.**
- After: F02.
- Findings: C6.md:38, C6.md:39, C6.md:42, C6.md:53.
- Files: `internal/ghtriage/agentic_fanout.go`.
- Test first:
  - `TestParentLeaseLossCancelsChildren`, which freezes through the execution service, not through a context cancel.
  - `TestChildrenNotAcceptedBeforeParentValidation`
  - `TestChildCheckpointsEnabled`
- Change: when renewal fails, call `cancelChildren()` and fail. Accept children only with the parent's combined validation evidence. Set `enableCheckpoints: true` for each child.

**F24 `O` then `S`: dependency approvals release the held candidate.**
- Findings: C6.md:36.
- Decision (Opus): record approved `(ecosystem, name, major)` tuples as Owner-signed evidence. The gate consults them. A held candidate is resumed from its stored bundle, not re-run. `Held` exits with a distinct non-zero code.

**F26 `S` (shared defaults) / `O` (chunked review).**
- Findings: C6.md:41.
- `S` part: one constant for the path and byte limits, shared by implement and review, in `internal/repoworkspace/review.go` and `internal/ghtriage/codereview.go`. Test: `TestImplementAndReviewLimitsMatch`.
- `O` part: the chunked review projection from spec §2.2. Until it exists, refuse limits above the review limits in manifest validation.

**F28 `S`: create-only push and publish mode.**
- Findings: C6.md:48 to C6.md:50.
- Files: `internal/repoworkspace/push.go:76-91`, `internal/ghtriage/publication.go:237-266`, `internal/ghtriage/agentic_fanout.go:219-224`.
- Test first:
  - `TestPushRefusesBranchCreatedConcurrently`
  - `TestApiModeNeverFallsBackToPush`
  - `TestMergedCandidateCountsDiffBytes`
- Change: use `--force-with-lease=refs/heads/<head>:`. Fall back to push only when the mode allows it and the cause is the size limit. Compute the merged diff bytes.

**F27 `O` then `S+`: full greenfield grounding.**
- Decision F00(e): implement spec §3.1 and §3.2.3 in full.
- Findings: C6.md:43.
- Decision (Opus), before the build: a short note in the PR fixing what `Capture` pins for an empty or scaffold-only repository (marker file or empty-tree snapshot), how the planner grounds on it, and how replay checks it.
- Files: `internal/repoworkspace` (`Capture`), `internal/ghtriage/planner.go`, the greenfield tests.
- Test first:
  - `TestGreenfieldEmptyRepositoryPlansAndPublishes`: starts from an empty repository, not a seeded one.
  - `TestGreenfieldScaffoldOnlyGrounding`
  - `TestGreenfieldPinnedSnapshotCheckedOnReplay`
- Done when: the tests pass, and the spec's §3 matches the code.

**F52 `S`: checkpoint collection uses the owner scope.**
- After: F02.
- Findings: F02 OPUS DECISION (e) in `docs/superpowers/review/handover/F02.md`.
- Files: `internal/ghtriage/agentic_checkpoint.go:141-148` (`CollectBundleOptions`).
- Test first: `TestCheckpointCollectionUsesOwnerScope`, where an edit to a manifest path that the plan does not name is discarded at checkpoint time.
- Change: pass `OwnerScope(input.Plan, i.agentic).Paths` (no prefixes, `Greenfield: false`) to `CollectBundleOptions` in `agentic_checkpoint.go`, instead of the manifest scope alone.
- Done when: the test passes, and a checkpoint bundle contains only plan-named paths. A checkpoint is stored only as evidence and replay still checks the record against `OwnerScope`, so this is defence in depth, not a live leak fix.

**F54 `S`: fan-out children also receive the mounted plan.**
- After: F10.
- Findings: PR #210 (F10) review, 2026-12-11. No C5.md line: found while reviewing F10.
- Problem: the same defect F10 fixed on the parent path exists for fan-out children. A child container gets its sub-task objective only through the `SUMMA42_SUBTASK_OBJECTIVE` environment variable (`internal/ghtriage/agentic_fanout.go:157`), and nothing in the repository reads that variable; the harness argv carries no prompt, so the child agent never sees the accepted plan. F10's plumbing (`sandboxBundleParams.planText`, `teb.PlanFile`, read-only mount at `/task/plan.md`, `SUMMA42_PLAN_PATH`) is already in place — the fan-out call site just does not use it.
- Files: `internal/ghtriage/agentic_fanout.go`.
- Test first: `TestChildPlanReachesHarness`, mirroring F10's `TestAcceptedPlanReachesHarness`: the fake docker fails a child container unless a read-only mount `dst=/task/plan.md` is present whose file contains the accepted plan text, the harness argv carries the prompt "Implement the plan in /task/plan.md", and the env carries `SUMMA42_PLAN_PATH=/task/plan.md`.
- Change: pass the parent plan text as `planText` in the child's `sandboxBundleParams` (the same `input.Plan.Canonical()` the parent path uses). Mount only when there is plan text, as F10 does (`len(planText) > 0`); a child with no plan text keeps the current behaviour. Do not put the plan file inside the child workspace checkout.
- Done when: the test passes, and a child sandbox receives the same mounted plan as the parent sandbox.

**F58 `O`, `OWNER`: large work is recognised and reconnoitred before planning.**
- After: F21, F51.
- Related, not blocking: F02 (`OwnerScope`), F25 and F54 (fan-out execution), F26 (shared limits, chunked review), F27 (greenfield grounding), F03 (dependency gate). This card uses them as they are and does not take over their scope.
- Findings: Owner discussion, 2026-12-17. No C*.md line: this is a new capability, not a review finding. No other card covers it. The nearest existing piece is the planner's read mode (below), which reads inside the grounding budget and cannot report that the work is too large.
- Problem: Summa42 learns that a task is too large only when a stage fails, after model calls were spent. Established from the repository on 2026-12-17:
  - Grounding is bounded: at most 32 files and 256 KiB of context (`internal/repoworkspace/source.go:25-26`, `internal/ghtriage/grounding.go:37`). The planner selects at most 32 context files and 1 to 64 allowed paths (`internal/ghtriage/plan.go:397`). Read mode gives the planner at most 4 read turns under `allowed_prefixes` (`internal/ghtriage/plan_read_loop.go:20-21`), and fails when the pinned files alone exceed the byte budget (`:58`).
  - Larger work fails late: at grounding, at collection (`Oversized`, `internal/repoworkspace/bundle_collect.go:255`), at the dependency gate, or at the scope check. Nothing tells the Owner up front that the manifest scope is missing or too narrow, which dependencies are unknown, or that the work should be split.
  - `sub_tasks` exist (`plan.go:66`, at most 8, `plan.go:134`) and are checked against the manifest scope (F51), but no planner prompt asks for them, so fan-out is dormant (`planner.go:118-120`, spec §7 item 2).
- Assumptions (true today; the decision keeps them and does not change them):
  - No code index: grep finds no symbol, ctags or embedding index in `internal/` or `cmd/`. Recon reads files from the pinned commit.
  - Full checkout: `repoworkspace` clones the whole repository and checks out the full tree at the pinned commit (`internal/repoworkspace/source.go:204`). No shallow or sparse checkout.
  - Single-host fan-out: spec `2026-12-01-large-and-greenfield-work-design.md` §4.1; cross-host is a non-goal there (§5). `max_parallel_sandboxes` defaults to 2 (`internal/ghtriage/agentic_fanout.go:71-73`).
  - `sub_tasks` are dormant, as above.
- Lesson from F21 (draft PR #229, not merged): its Opus review finding B1 was that ordinary npm and Go client traffic (npm `/-/` audit and update-notifier, Go `/sumdb/`, `golang.org/toolchain/`) raised a High rogue signal at the registry proxy. The PR answers these paths with a plain 404 and no signal. Recon must not repeat that mistake.
- Scope of the decision (the Owner's idea):
  1. **Complexity estimator before planning.** A deterministic estimate, without a model call, from signals such as: the number and size of files and packages the issue likely touches; whether grounding would exceed its budget; lockfile size; a manifest scope that is missing or narrower than the touched area; dependencies not covered by the lockfile or `registry_allowlist`. Output: a class (for example `small` or `large`) and the signal values, recorded as evidence.
  2. **Read-only recon Attempt for large work.** It maps modules, dependencies, tests and the repository's existing tools (build files, test commands, linters; CI files are read, never changed). Output: a recon report and a proposed manifest scope (`allowed_paths` or `allowed_prefixes`, `registry_allowlist`, validation commands).
  3. **Tools and dependencies only through existing gates.** Registry access goes only through the F21 registry proxy and its allowlist. A new tool or dependency is a proposal in the manifest for the Owner to sign. Recon never widens a scope, an allowlist or a grant by itself.
  4. **Proposed `sub_tasks` split.** Each sub-task has a per-area scope that is a subset of the proposed manifest scope (the F02 rule). The Owner approves the split before any plan carries it. This is the input that fan-out (spec §4, §7) needs.
- Non-goals:
  - No code in this card. Implementation goes into build cards that the decision names.
  - No code index, no shallow or sparse checkout, no cross-host fan-out. They stay assumptions; any of them is future work with its own card.
  - No change to `OwnerScope` (F02), the dependency gate (F03) or the registry proxy (F21).
  - This card does not turn on `sub_tasks` in the planner prompt. That stays the separate decision of spec §7 item 2; this card only defines what recon hands to it.
  - No automatic manifest change, approval or signature. Recon proposes; the Owner signs.
- Decisions needed (Opus drafts, the Owner approves), before any code:
  1. **Estimator signals and thresholds.** Which signals, how each is measured without a model call, the threshold for `large`, and how the thresholds are calibrated. Recommended: start from the existing hard limits (32 files and 256 KiB of grounding, 64 paths and 512 KiB of review), and record every estimate next to the case outcome so the thresholds are recalibrated from evidence, not guessed.
  2. **When recon is mandatory and when optional.** Recommended: mandatory when the estimate is `large` or any scope or dependency signal fires; optional otherwise, by a manifest setting or an Owner label; never skipped or requested by a model.
  3. **Who approves the proposed manifest scope and the `sub_tasks` split.** Recommended: the Owner, through the existing signed manifest apply (`summa42 project apply`, which shows every authority field after F31). A delegation (M5) cannot approve a wider scope.
  4. **Where the recon report is stored and how it is shown.** Recommended: Box-stored evidence on the case (one evidence kind, hashed, bounded size), projected into the next planning prompt only as evidence (R12), and shown to the Owner in the case report.
  5. **Caps and what happens when one is hit.** Wall time, tokens and cost (and which envelope pays), files and bytes read, read turns, directory depth, report size. Recommended: at any cap, recon stops, records a partial report marked incomplete, and the case is held for the Owner. Planning never continues on a partial view.
  6. **Relation to the grounding budget.** Recommended: recon has its own caps, outside `MaxContextBytes`. The planner keeps its budget and receives the recon report as a bounded summary, not as raw files.
  7. **Where recon runs and what it may read.** The host read-only path on the pinned commit (as the planner reads today) or a read-only OCI sandbox; whether recon may read outside the current `allowed_prefixes` (that widens what a model sees, so it is an Owner decision under R6); how `data_class` applies to a private repository (F04, F07).
  8. **Recon traffic and rogue signals (F21 B1).** Benign recon traffic must not emit rogue or containment signals. Recommended: recon has no network except the model provider; it reads lockfiles and manifests from the pinned commit and does not call the registry proxy. If the decision allows registry metadata lookups, they go through the F21 proxy only after F21 (with its B1 fix) is merged, and a test shows that recon's request set raises no signal.
  9. **Fail closed.** What happens on an estimator error, an unreadable file, a missing approval, or a plan that does not match the approved split. Recommended: hold and hand to the Owner. No guess and no widening.
  10. **Mechanism.** Whether the estimator and recon are deterministic, model-assisted or both; whether recon is a new Attempt kind, a workflow stage or a planner mode; and which `cmd/` entry point calls it (R3).
- Files (decision only): a new DESIGN spec `docs/superpowers/specs/<date>-large-work-recon-design.md` (recommended, because this is a new capability and R6 asks for an Owner-approved spec), or an amendment to §7 of `2026-12-01-large-and-greenfield-work-design.md`. Plus this card's row in the status table.
- Test first: none for this card, because it changes no code. The decision names the tests of each build card, at least: `TestEstimatorClassifiesFromRecordedSignals`, `TestReconNeverWidensManifestOrAllowlist`, `TestReconCapExceededHoldsForOwner`, `TestReconTrafficRaisesNoRogueSignal`, `TestUnapprovedSubTaskSplitRefused`.
- Done when:
  - The decision note answers decisions 1 to 10, each with the chosen option and its reason, and the Owner has approved it.
  - It separates the assumptions (no code index, full checkout, single host, dormant `sub_tasks`) from future work, and names any future-work card as out of scope.
  - It splits the build into cards in this file (tier, wave, `After:`, files, named tests), each within R8 and each with a `cmd/` caller (R3).
  - No build card turns recon on before F21 is merged, and no build card hands a split to fan-out before the decision of spec §7 item 2 is made.

### Wave 5: Projects (C8)

**F29 `S`: pause stops everything.**
- Findings: C8.md:20.
- Files: `internal/project/manifest.go:665-667` (`VerifyActiveManifest`), `cmd/summa42-box/serve.go:275-291`, `internal/execution/service.go:809` (`insertTaskTx`), `internal/ghtriage/planner.go`.
- Test first:
  - `TestIntakeRefusedForPausedProject`
  - `TestPlannerSkipsPausedProject`
  - `TestServeProjectRechecksStateEachTick`
- Change: refuse `PAUSED` in `VerifyActiveManifest` and in `insertTaskTx`. Have the planner check Project state. Have `serve --project` re-verify state and hash on every tick.

**F30 `S`: legacy envelopes belong to the default Project.**
- Findings: C8.md:21.
- Files: a new migration (next free number), `internal/ghissue/observe.go:340`.
- Test first: `TestPauseDefaultStopsLegacyEnvelopeWork`.
- Change: set `project_id = 'project_default'` on rootless envelopes, and handle the lookup error.

**F31 `S`: the Owner sees all authority before signing.**
- Findings: C8.md:22.
- Files: `internal/project/manifest.go:715-725`, `cmd/summa42/project_cmd.go:237-243`.
- Test first: `TestApplyPromptListsEveryAuthorityField`. Every authority-bearing field of a fixture manifest must appear in the prompt.
- Change: print the canonical JSON, or every authority field, before the `yes` prompt.

**F33 `S`: board sync and pause tests.**
- Findings: C8.md:24, C8.md:25.
- Files: `internal/workflowcase/assessment.go:173-177`, `internal/project/lifecycle_test.go:211-229`.
- Test first:
  - `TestBoardMoveFailureIsReconciled`
  - `TestDispatchOnPausedProjectReturnsErrProjectPaused` (the lease is still valid, and the test asserts with `errors.Is`)
  - the same test for `Prepare`
- Change: move the card inside the assessment transaction, or reconcile on replay.

**F32 `S+`: a Project pass starts work and yields.**
- After: F05, F06.
- Decision F00(f): the pass only starts or continues a lease and moves to the next Project. Execution runs under its own lease and the manifest wall time.
- Findings: C8.md:23.
- Files: `cmd/summa42-box/serve.go` (lines 348 and 425-426), `cmd/summa42-box/project_manifest.go:263-265`.
- Test first: `TestLongWorkerStepNotCancelledByPassTimeout`. A worker step longer than `--project-timeout` keeps running, and the next Project's pass still starts on time.
- Change: launch the worker step detached from the pass context. The step is bound by its lease and wall time. Track running steps per Project so that a Project with a running step is not started twice.

**F50 `O` then `S+`: gh-pipeline per-case stages run only the pass Project's cases.**
- After: F05.
- Findings: PR #204 (F05) review, threads 14 and 25. No C8.md line: found while reviewing F05.
- Problem: a pipeline scoped with `--project-id` scopes only its recover and worker stages. Triage-review, plan, plan-review, implement, code-review and publish pick cases by Mission (`workflowcase.Service.ListActive` and the other list methods), and `workflow_cases` has no `project_id`. Projects share the collective Mission, so Project A's pass can process Project B's cases, send B's issue text to A's model, and publish B's change with A's `--repository` and `--credential-file`. This is the same leak class as F05, outside the scheduler.
- Decision needed (Opus or Owner), before any code:
  - Where a case's Project comes from. Recommended: record it at intake from the observing Project (`internal/ghissue/observe.go:303`, `EnsureAndMaterialize`) and store it on the case. Existing rows are backfilled from their task's Project or envelope, else `project_default`.
  - What a scoped pass does with another Project's case. Recommended: skip it, never fail or hold it.
- Files: a new migration (next free number), `internal/workflowcase/service.go` (`Case`, `Ensure`, the insert, the list methods), `internal/ghissue/observe.go`, `cmd/summa42-box/ghpipeline.go` (`implementationCases` and each stage's case selection), `internal/ghtriage/driver.go:77`, `internal/ghtriage/planning.go:59`, `internal/ghtriage/planreview.go:157`, and the acceptance schema test.
- Test first:
  - `TestIntakeRecordsCaseProject`: a case observed by Project A carries A's id.
  - `TestScopedPipelineSkipsOtherProjectsCases`: two Projects share one Mission, each with an ACTIVE case at implementation. A `run-gh-pipeline --once --project-id <B>` pass advances only B's case. A's case keeps its phase and gets no new evidence.
  - `TestScopedPipelineNeverPublishesOtherProjectsCase`: A's case is never published with B's `--repository` or `--credential-file`.
- Change: add `project_id` to `workflow_cases` with the backfill. When the pipeline is scoped, filter every case selection by that Project, with the same resolved-Project rule as the scheduler.
- Done when: the tests pass through `runGHPipeline` and the real stages, not through stubs, and grep shows no Mission-only case selection left on the scoped pipeline path.

### Wave 6: containment (C3)

**F34 `S`: login scope audit uses an allowlist.**
- Findings: C3.md:23, C3.md:27.
- Files: `scripts/setup-model-user.sh:180,195-223`, `scripts/test_setup_model_user.py`.
- Test first:
  - `test_repo_status_scope_dropped`
  - `test_unparseable_json_login_dropped`
- Change: keep only `read:*` scopes and an explicit read-only list. Drop everything else. A JSON login file that fails to parse is dropped.

**F35 `S`: role-home probes are registered per command.**
- Findings: C3.md:24.
- Files: `cmd/summa42-box/main.go:1081-1094,1136`, `cmd/summa42-box/ghpipeline.go:480-481`.
- Test first: `TestWorkerLoopRestartKeepsPipelineProbe`.
- Change: pass the homes in `Spec.Unreadable` for each launch, and remove the global `RegisterRoleHomes`.

**F36 `S`: standalone review commands require a distinct producer user.**
- Findings: C3.md:25.
- Files: `cmd/summa42-box/main.go:1042-1078`.
- Test first: `TestStandaloneReviewRefusesWithoutProducerUser`.
- Change: require `SUMMA42_MODEL_USER` or `--producer-user`, and refuse when it does not resolve.

**F37 `S`: hygiene covers sub-tasks and scans only added lines.**
- Findings: C3.md:26, C3.md:28.
- Files: `internal/ghtriage/hygiene.go`.
- Test first:
  - extend `TestReviewerDirectedInstructionFlagged` with a case in `sub_tasks`
  - `TestExistingDirectiveTextInTouchedFileNotFlagged`
- Change: scan `SubTasks[].objective` and `done_when`. Scan only lines that are new relative to `Before`.

### Wave 7: approvals (C2)

**F38 `S`: approvals end with their Task.**
- Findings: C2.md:32.
- Files: `internal/casereport/report.go:233-255`, `internal/approvals/service.go`, `internal/notify/notify.go:143`.
- Test first:
  - `TestApprovalOfFailedTaskNotListedAsWaiting`
  - `TestNotifySkipsExpiredApproval`
- Change: list only approvals whose newest operation is `PREPARED` and whose Task is not terminal. Add `expires_at > now` to notify. Void approvals when their slot's Task ends.

**F39 `S`: an already-signed approval is never discarded.**
- Findings: C2.md:40.
- Files: `internal/operations/approval_gate.go:221-224`.
- Test first: `TestApprovedWithTenMinutesLeftIsAdopted`.
- Change: apply the 15-minute floor only to `PENDING`. When a fresh request replaces an old one, mark the old one `EXPIRED`.

**F40 `S`: adoption binds attributes and risk.**
- Findings: C2.md:46, plus the test gaps in C2.md:57.
- Files: `internal/operations/approval_gate.go:198-232`.
- Test first:
  - `TestAdoptionRefusedWhenAttributesDiffer`
  - `TestAdoptionRefusedWhenRiskDiffers`
  - `TestDispatchRefusesForgedSubjectFromOtherSlot`
- Change: pass the attributes and risk into `adoptableApprovalInTx`, and require that they equal the subject operation's stored values.

### Wave 8: guardrails (C1)

**F41 `OWNER`: CODEOWNERS covers everything the gate protects.**
- Findings: C1.md:18.
- Files: `.github/CODEOWNERS`, `scripts/check_protected_paths.py`, `scripts/test_check_protected_paths.py`.
- Test first: `test_codeowners_equals_json_derived_set`.
- Change: derive the patterns from `protected_pipeline_paths.json`, and fail when the JSON is missing (C1.md:80, C5.md:41).

**F42 `OWNER`: the CI gate is required and fails closed.**
- Findings: C1.md:27, C1.md:53.
- Files: `.github/workflows/ci.yml`, plus the runbook text for M0-T5.
- Change:
  - Fail when the base commit lacks the script, unless the base is the commit that introduced it.
  - Add `verify_docs.py` over all tracked `.md` files to the `test` job.
  - The Owner adds `protected-paths` to the required checks.

**F43 `S+`: restore neutralises open operations.**
- Findings: C1.md:35.
- Files: `internal/backup/backup.go:363-432`, `cmd/summa42/backup_cmd_test.go`.
- Test first: `TestRestoreReconcilesInsteadOfReplaying`. After a restore, a `PREPARED` operation is `OUTCOME_UNKNOWN` with `reconciliation_required = 1`, and approvals consumed after the backup are not usable.
- Change: mark open operations for reconciliation during restore. Refuse a backup older than the newest known one unless `--allow-older` is given.

**F44 `O` then `S+`: notifications go through the commitment boundary.**
- Decision F00(d): a notification send is an external operation in `internal/operations` (LOW risk), and a lost acknowledgement is reconciled. No deviation is accepted.
- Findings: C1.md:46, plus the L findings at C1.md:65 and C1.md:69.
- Decision (Opus), before the build: name the provider and descriptor type for a Discord send, decide what the reconciliation lookup is (Discord gives no lookup by our ID, so a lost acknowledgement may have to become "sent at most once, outcome UNKNOWN, shown to the Owner"), and decide how the existing outbox rows migrate.
- Files: `internal/notify`, `cmd/summa42-box/notifier.go`, `internal/operations` (a new provider registration).
- Test first:
  - `TestNotificationDispatchedThroughOperation`
  - `TestLostNotificationAckIsReconciledNotDropped`
  - `TestUnknownNotificationVisibleInStatus`
- Change: route each send through `Prepare`/`Dispatch`. Add the "backup fails" event kind. Set `CheckRedirect` to refuse redirects.

### Wave 9: benchmark and docs (C7)

**F45 `S`: the parity runner is honest.**
- After: F09.
- Findings: C7.md:37, C7.md:49, C7.md:59, C7.md:66, C7.md:74, C7.md:81.
- Files: `scripts/parity_benchmark.py`, its test, `internal/casereport/report.go` (`proxy_usage` totals).
- Tests first: one test per finding. Examples:
  - `test_inline_bare_result_rejected`
  - `test_stale_usage_json_rejected`
  - `test_missing_budget_rejected`
  - `test_acceptance_must_fail_on_pristine`
  - `test_bare_run_uses_pull_never`
  - `test_case_report_includes_proxy_usage`
- Change: as each finding's Fix line says. Record the image digest, model, harness version and timestamp in every result.

**F46 `S`: the proxy-serve socket is private.**
- Findings: C7.md:90.
- Files: `cmd/summa42-box/agentic_proxy_serve.go:176`.
- Test first: `TestProxyServeSocketNotWorldWritable`.
- Change: set the socket to 0660 in a directory owned by the runner's group, or use a private mount as the Box does with `ProxyDir`.

**F47 `S`: the sandbox image is reproducible and verified.**
- Findings: C7.md:97, plus the L findings at C7.md:119 and C7.md:126.
- Files: `deploy/sandbox/Dockerfile`, `deploy/sandbox/README.md`.
- Change:
  - Verify the harness tarball against the registry `dist.integrity` (sha512), or against a committed checksum.
  - Pin the base images as `tag@sha256:...`.
  - Drop `|| true` from the setuid strip and add a `find -perm /6000` assertion.
  - Remove the third-party mirror advice.
- Done when: the image builds and `agentic-probe` passes. If no Docker is available, say so in the PR.

**F48 `S`: correct the README and current_state claims now.**
- Do this first, in parallel with Wave 1.
- Findings: the claim-drift table in C7.md:152-179, C7.md:105, C7.md:114, C3.md:35.
- Files: `README.md`, `docs/superpowers/specs/current_state.md`, `docs/superpowers/specs/process_state.md`.
- Change: every row in the C7 table becomes "Partly wired" or names the open card (F01, F02, ...). Fix README.md:209, :256 and :354. Set `process_state.md` to "M1A blocked by review C5/C6".
- Done when: `verify_docs.py` passes, and a grep for "Runs" in README.md lists only the rows that have a real end-to-end test.

### L findings

The L findings in C1.md to C8.md are not cards. After Waves 1 to 9, give one session per cluster with the instruction:
"Fix the L findings of C<n>.md that touch only one file each. One commit per finding, with a test where the finding names one. Skip any that need a design decision and list them."
Tier `S`.

## 4. Status

| Card | Tier | Status |
|---|---|---|
| F00 | OWNER | done (2026-12-07) |
| F01 | S+ | done (#208) |
| F02 | O→S+ | done (#207) |
| F03 | S | done (#202) |
| F04 | S | done (#199) |
| F05 | S+ | done (#204) |
| F06 | S+ | done (#206) |
| F07 | S | done (#203) |
| F08 | S | done (#200) |
| F09 | S | done (#209) |
| F10 | S | done (#210) |
| F11 | S | todo |
| F12 | O→S+, OWNER | todo |
| F13 | S | todo |
| F14 | S | todo |
| F15 | S | todo |
| F16 | S | todo |
| F18 | S | todo |
| F19 | S | todo |
| F20 | S | todo |
| F21 | S+ | todo |
| F22 | S | todo |
| F23 | S | todo |
| F24 | O→S | todo |
| F25 | S | todo |
| F26 | S / O | todo |
| F27 | O→S+ | todo |
| F28 | S | todo |
| F29 | S | todo |
| F30 | S | todo |
| F31 | S | todo |
| F32 | S+ | todo |
| F33 | S | todo |
| F34 | S | todo |
| F35 | S | todo |
| F36 | S | todo |
| F37 | S | todo |
| F38 | S | todo |
| F39 | S | todo |
| F40 | S | todo |
| F41 | OWNER | todo |
| F42 | OWNER | todo |
| F43 | S+ | todo |
| F44 | O→S+ | todo |
| F45 | S | todo |
| F46 | S | todo |
| F47 | S | todo |
| F48 | S | done (#198) |
| F49 | S | done (#201) |
| F50 | O→S+ | todo |
| F51 | S+ | todo |
| F52 | S | todo |
| F53 | OWNER | todo |
| F54 | S | todo |
| F58 | O, OWNER | todo |

Recommended start for cheap models: F48, F04, F08, F49, F03, F07, F18, F39 (each under an hour, no design needed).
Opus time is best spent on the decision notes of F02, F12, F24, F27 and F44, and on reviewing the `S+` diffs.
