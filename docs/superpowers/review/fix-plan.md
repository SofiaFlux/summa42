# Review results, recommendations and fix plan

Scope: every change from the development plan (`2db7d4a`, 2026-11-11) to `c68858f` (2026-12-03), reviewed in eight
clusters. The findings are in `C1.md` to `C8.md` in this directory. A reference like `C5.md:21` points to the finding
that starts at that line.

This file has three parts:

1. Verdicts and a recommendation for each review.
2. Rules for the agent that fixes the code. They are written so that Sonnet or a cheaper model can follow them.
3. Fix cards, in order of execution.

## 1. Verdicts and recommendations

The verdicts and recommendations below are as written on 2026-12-07 and are kept as history. Which cards are merged is in
the status table (§4); the order for the cards that are left is at the start of §3.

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
8. **Ordering.** `After:` lines come first, then the order table at the start of §3, then the wave number. Cards with no `After:` between them are independent, unless the order table says they share a file.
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

### Order of the remaining cards (2026-12-21, `main` @ `ef729c6`)

A review of the whole repository on 2026-12-21 checked the cards that are left against the code. Several could not be done
in wave order. "2026-12-21 review" in a card's Findings line means that review; it has no C*.md file, so each card states
its evidence itself.

**Update 2026-12-30, `main` @ `923215c`** ([review](2026-12-30-review-since-ef729c6.md)): chain 1 is merged and F59 is in review.
Next, in this order: **F62, F63**, then F30 and F50 (chain 3), then the table below. F62 comes first because without it no
Project can plan. Large-work and ADO code waits until one real issue has gone through one Project. This order is a proposal
until the Owner confirms it.

| Order | Chain | Why |
|---|---|---|
| 1 | F55 → F28 → F26 (`S` part) → F58a (Part 1, also after F27) | Publish cannot know its mode while the config error is swallowed (F55). F28 fixes when the size limit may select push, and F26 then changes the limits. F58a reads F26's shared constant. |
| 2 | F59 | One file, no dependency: a containment signal can be lost for good. |
| 3 | F30 → F50 | F50's backfill reads the envelope's Project, which F30 corrects. F50 is an isolation hole between Projects, so it comes before the other Wave 5 cards. |
| 4 | F35 → F32 | F32 lets steps of several Projects overlap, and the role-home probe registration is process-global until F35. |
| 5 | F60, F61 | F61 must be merged before `sub_tasks` are turned on in the planner prompt (spec §7 item 2). |
| 6 | F56 → F45 | Both change `scripts/parity_benchmark.py`. |
| 7 | F29, F31, F33, F36, F37, F39, F40, F43, F46, F47 | No dependency on an unmerged card. |

- Need the Owner to merge (protected path, R5): F34, F35, F38, F41, F42.
- Need a decision note before any code (S1): F44, F61, and F58a Part 2 and F58b. The notes of F26, F27 and F50 are in `handover/`.
- Not in parallel, because they change the same file: F29 with F32 (`serve.go`); F35 with F36 (`cmd/summa42-box/main.go`);
  F39 with F40 (`approval_gate.go`); F38 with F45 and F58a (`casereport/report.go`); F27, F29 and F58a (`planner.go`).
- F30 and F50 each add a migration with the next free number, and F44 may need one: take the number when the branch is rebased.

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

**F55 `S`: code review and publish also fail closed on agentic config errors.**
- After: F13 (merged in #213). Before F28.
- Findings: independent review of PR #213 (F13), 2026-12-12; 2026-12-21 review. No C5.md line: found while reviewing F13; same class as C5.md:24.
- Problem: F13 makes `run-gh-implement` return agentic configuration errors, but `run-gh-code-review` (`cmd/summa42-box/ghcode_review.go:84`) and `run-gh-publish` (`cmd/summa42-box/ghpublish.go:94`) still ignore the error from `projectRepoAgenticConfig` (`err == nil && agCfg != nil`) and continue without an agentic config. Then:
  - replay checks the record against the plan scope only, which is wider than plan ∩ manifest (F02);
  - review drops the manifest's `max_changed_paths` and `max_diff_bytes`;
  - publish drops `publish_mode`: `usePush` requires `p.agentic != nil` (`internal/ghtriage/publication.go:238`), so a `git_push` Project silently publishes through the API.
- Trigger: a manifest that does not verify, but since F11 also just a missing `SUMMA42_OAUTH_CRED_FILE`, because `projectAgenticImplementConfig` builds the model provider route first (`cmd/summa42-box/ghimplement.go:196`).
- Files: `cmd/summa42-box/ghcode_review.go`, `cmd/summa42-box/ghpublish.go`, `cmd/summa42-box/ghimplement.go` (`projectRepoAgenticConfig`, `projectAgenticImplementConfig`).
- Test first:
  - `TestCodeReviewFailsClosedOnAgenticConfigError`: through the `run-gh-code-review` entry point, with the same corrupted-manifest setup as F13's `TestAgenticRequiredFailsClosedOnConfigError`, the command returns the agentic configuration error and reviewer replay does not run.
  - `TestPublishFailsClosedOnAgenticConfigError`: through the `run-gh-publish` entry point, with the same setup, the command returns the agentic configuration error and publication does not run.
  - `TestReviewAndPublishKeepManifestScopeWithoutOAuthCredential`: with a valid manifest and no `SUMMA42_OAUTH_CRED_FILE`, both commands get the manifest scope, limits and publish mode, and no error.
- Change: split the configuration. `projectRepoAgenticConfig` returns the manifest part (scope, limits, publish mode, greenfield) without building the provider route; only implement builds the route. Return its error in both commands before `reviewer.Review` and `pub.Publish`. A legitimately absent agentic config (`nil, nil`) still continues without one, as today.
- Do not: only return today's error. Review and publish would then refuse to run without an OAuth credential they never use.
- Done when: the three tests pass, an agentic configuration error ends both commands before replay or publication, and `run-gh-implement` still refuses without the credential (F11's tests pass unchanged).

**F56 `S`: the parity benchmark does not assume `--oauth-cred-file` is optional.**
- After: F11 (merged in #215). Before F45, which changes the same script.
- Findings: PR #215 (F11) independent review, 2026-12-12. No C5.md line: found while reviewing F11.
- Problem: `scripts/parity_benchmark.py` treats `--oauth-cred-file` as optional in three places: the flag itself (`default=None`), `run_bare_task` (default `None`), and `start_bare_proxy`, which passes the flag to `agentic-proxy-serve` only when a file is given. Since F11, `agentic-proxy-serve` requires `--oauth-cred-file` and exits early with a clear error without it. A bare benchmark run without the flag therefore fails at proxy start with the generic `agentic-proxy-serve exited early; see <log>` instead of a clear config error. This is hygiene, not security: the run fails, it does not silently run without a credential.
- Files: `scripts/parity_benchmark.py`, `scripts/test_parity_benchmark.py`.
- Test first: `test_bare_proxy_requires_oauth_cred_file`: starting the bare proxy (or running a bare task) without a credential file fails closed with a clear config error naming the missing credential file, before any container work.
- Change: require a credential file for the bare half — either make `--oauth-cred-file` required, or read `SUMMA42_OAUTH_CRED_FILE` the way F11's `cmd/` path does — and refuse with a clear error naming the missing credential before launching `agentic-proxy-serve`.
- Done when: the test passes, and a bare benchmark run without a credential file fails with a clear config error instead of the generic early-exit message.

### Wave 3: proxy correctness (C4)

**F59 `S`: a denied-egress signal is not lost when the client disconnects.**
- After: none. F19 (merged in #224) fixed the same fault for settlement only.
- Findings: 2026-12-21 review, finding 4. No C4.md line.
- Problem: `RecordEgressDenied` (`internal/runtime/proxy_usage.go:158-176`) puts the attempt, host and reason in its `denied` map before it writes the containment signal, and it writes on the caller's context. The three callers pass the request context (`internal/teb/agentic_proxy.go:413`, `internal/teb/registry_proxy.go:338`, `internal/teb/mediated_fetch.go:279`). When the client disconnects, the write fails with `context canceled`, the caller only logs it, and every later identical denial returns nil without writing. The request is still refused; what is lost is the containment escalation.
- Evidence: a throwaway test on `ef729c6` called the sink with a cancelled context, then twice with a live one. Cancelled: error, 0 containment events. Same host again: nil error, still 0 events. Another host: 1 event. This was shown at the sink, not through a proxy handler.
- Files: `internal/runtime/proxy_usage.go`.
- Test first, in `internal/runtime/proxy_usage_test.go`:
  - `TestEgressDeniedSignalSurvivesCancelledContext`: one call with a cancelled context leaves one containment event.
  - `TestEgressDeniedFailedWriteIsRetried`: when the write fails, the error is returned, and the next identical denial writes the event.
  - `TestEgressDeniedWithoutDetectorIsAnError`: a sink with no detector returns an error, as `RecordFetchEvidence` does without a store.
- Change: write on a context detached from the caller's cancellation and bounded in time, as `SettleRequest` does in the same file. Take the dedup entry back when the write fails.
- Do not: remove the dedup or move the mark after the write. Two identical denials at the same time would then both count and escalate containment twice.
- Done when: the tests pass and `TestProxyUsageSinkRecordEgressDeniedEscalatesAndDedups` still passes.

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

**F24 (parent): dependency approvals release the held candidate. Split into F24a and F24b on 2026-12-20.**
- Findings: C6.md:36.
- Decision (Opus, original): record approved `(ecosystem, name, major)` tuples as Owner-signed evidence. The gate consults them. A held candidate is resumed from its stored bundle, not re-run. `Held` exits with a distinct non-zero code.
- Decision (Opus, 2026-12-20): `docs/superpowers/review/handover/F24.md`, OPUS DECISION, answers the five handover questions. In short: decisions are a new evidence kind signed by the Owner with `summa42 dependency approve|reject` and re-verified by the gate on every read; approvals are per repository and per major, and anything without a plain semver major is approvable only for the held candidate; the held candidate is stored as a bundle in evidence, the case stays `ACTIVE` with its card on `HELD`, and the same `Prepare` resumes it under a new Attempt without a sandbox; `Held` exits 4 and is a skip in the pipeline. F24 is no longer a card to work on (status `split`).

**F24a `S+`: Owner-signed dependency decisions, and the gate consults them.**
- After: nothing open (F03 merged in #202). Wave 4.
- Findings: C6.md:36, first half (nothing reads the packets; the gate ignores approvals). Decision: F24 OPUS DECISION 1, 2 and 5.
- Files:
  - `internal/attention/dependency_decision.go` (new file in an existing package; no migration, no new table).
  - `internal/repoworkspace/dependency_gate.go`.
  - `internal/ghtriage/agentic_deps.go`.
  - `internal/ghtriage/agentic_implement.go`: only to pass `input.Plan.Repository` to `enforceDependencyGate`.
  - `cmd/summa42/dependency_cmd.go` (new) and `cmd/summa42/root.go` (register it).
  - `README.md`: one sentence on how the Owner answers a dependency packet.
  - Their `_test.go` files.
- Not in scope: `internal/approvals/` and `internal/identity/` (protected, R5; use `identity.NewLocalEd25519` as it is), `internal/control/` (no control API route: the command works on the local store, as `summa42 emergency` does), the resume and the exit code (F24b).
- Test first:
  - `internal/repoworkspace`: `TestDependencyApprovalKey`, a table. go `github.com/google/uuid` `v1.6.0` added → scope `major`, major 1. npm `^4.17.21` → 4. pypi `Foo.Bar` `~=2.0` → canonical name `foo_bar`, major 2. `v0.9.1` → major 0. `npm:evil-pkg@4.0.0`, `git+https://x/y.git`, `file:../x`, `unpinned`, a requirements option line, and `unparseable_manifest` → scope `candidate`, no major.
  - `internal/attention`:
    - `TestDependencyDecisionSignatureVerifies`: an Owner-signed decision verifies; a changed major, a changed repository, another key, and a non-Owner principal each fail.
    - `TestDependencyDecisionMustMatchPacket`: signed fields that differ from the packet parameters are refused; so are a packet whose action is not `APPROVE_DEPENDENCY`, a packet that is not sovereign-required, and an `issued_at` older than 5 minutes.
    - `TestDependencyDecisionIdempotentPerPacket`: a second call for a packet that already has a linked record writes no second record and resolves the packet to the first record's decision; a different decision for the same packet is refused.
  - `internal/ghtriage` (mirror `TestNewDependencyHoldsCandidate` in `agentic_deps_test.go`):
    - `TestApprovedDependencyTupleReleasesGate`: an Owner-signed `APPROVED` decision for `(o/r, go, github.com/google/uuid, 1)` exists before the run. A candidate that adds `uuid v1.6.0` is not held: `Record` is set, no packet is submitted, and a gate record cites the decision's evidence ID.
    - `TestApprovalScopedToRepositoryAndMajor`: an approval for `o/other`, or for major 1 when the change goes to major 2, does not release: held, one packet.
    - `TestCandidateScopeApprovalNeverReleasesAFreshRun`: a `candidate`-scope approval for an alias spec does not release a new run with the same change.
    - `TestForgedDependencyDecisionFailsClosed`: a decision record with a bad signature, put straight into the evidence store as the newest for the tuple, makes the gate return an error. The candidate is not validated or recorded.
    - `TestNewestTupleDecisionWins`: approve, then reject, the same tuple → held.
    - `TestHoldPacketCarriesApprovalKey`: the packet parameters carry `repository`, `canonical_name`, `approval_scope`, `approval_major` and `hold_evidence_id`.
  - `cmd/summa42` (R3): `TestDependencyApproveCommandRecordsSignedDecision`. A temp home with an initialised Collective and `keys/owner.key`, and one pending `APPROVE_DEPENDENCY` packet with the F24a parameters. Run the root command `dependency approve <packet> --reason ok --yes` with `SUMMA42_APPROVE_NONINTERACTIVE=1`: no error, the packet is `APPROVED`, and `DependencyDecisionForPacket` returns a record whose signature verifies. The same for `reject`. `dependency list` prints the pending packet with its scope and major.
- Change:
  - `repoworkspace`: add `DependencyApprovalKey(change DependencyChange) (name, scope string, major int, ok bool)`, built only from `canonicalDepKey`, `isPlainSemverRange` and `parseMajorInt`. No new parsing. Scope `major` only for `added` and `major_upgrade` whose new spec is a plain semver range; every other change has scope `candidate`.
  - `attention/dependency_decision.go`:
    - `KindDependencyDecision = "attention.dependency_decision.v1"`.
    - `DependencyDecision`: event ID, packet ID, decision (`APPROVED` or `REJECTED`), repository, ecosystem, canonical name, scope, major, hold evidence ID, version, manifest path, change kind, licence shown, reason, principal, issued-at, signature.
    - `DependencyDecisionSigningMessage(collectiveID, d)`: domain `summa42.dependency.decision.v1`, then one field per line, every field above except the signature.
    - `NewDependencyDecision(signer, collectiveID, packet, decision, reason, now)`: the tuple fields come only from the packet parameters.
    - `(*Service).RecordDependencyDecision(ctx, store *evidence.Store, d) (domain.ID, error)`, in this order: verify the signature and that the principal is the Owner → freshness (`project.CommandMaxAge`) → packet checks → an existing link for the packet makes it idempotent → `Put` → `LinkSubject(kind, "packet:"+packetID)` → `ResolveDecision`. The gate trusts the signed record, not the packet status, so a refusal at the last step (attention budget) leaves a valid decision and a pending packet, which the next run of the command resolves.
    - `(*Service).DependencyDecisionForPacket(ctx, store, packetID)` and `(*Service).NewestDependencyDecision(ctx, store, repository, ecosystem, name, major)`. The second walks `FindByKind` newest first, limit 1024, scope `major` only. Both re-verify the signature of the record they return, and return an error, not "not found", when it does not verify.
    - The Owner key comes from `collective_metadata` JOIN `principals`, as in `project.Service.loadOwnerKey`.
  - `agentic_deps.go`: `enforceDependencyGate` takes the repository. A change is released when `DependencyApprovalKey` gives scope `major` and `NewestDependencyDecision` is `APPROVED`. A verification error fails the gate (return it; `finalize` fails the Attempt). When every change is released, write a `DependencyGateRecord` with `released_by` (the decision evidence IDs) and no packets, and go on to validation. Otherwise hold as today, with packets only for the changes not released, and with the five new parameters. With `i.attention` nil and at least one change, hold as today.
  - `cmd/summa42/dependency_cmd.go`: `summa42 dependency list` (pending `APPROVE_DEPENDENCY` packets, from `GetOwnerSummary`), `approve <packet-id>` and `reject <packet-id>`. `--reason` is required, `--owner-key` defaults to `<home>/keys/owner.key`, and the `--yes` / TTY rule is that of `summa42 approve`. It opens `state` and `evidence` from `localconfig` as `summa42 board` does, and prints what it signs (repository, ecosystem, name, scope, major or exact spec, licence, vulnerabilities) before signing.
- Done when: the named tests pass; verification passes; `grep -rn APPROVE_DEPENDENCY` finds a reader outside the code that writes packets; no file outside the list changed; the README says how the Owner answers a dependency packet.

**F24b `S+`: the held candidate is stored, resumed from its bundle, and exits 4.**
- After: F24a. Uses F25 (merged in #235).
- Findings: C6.md:36, second half (a re-run starts a new sandbox; `Held` exits 0), and the F25 follow-up for held fan-out children (C6.md:39). Decision: F24 OPUS DECISION 3, 4 and 5.
- Files:
  - `internal/ghtriage/agentic_deps.go`: the hold record, bundle storage, hold status, resume.
  - `internal/ghtriage/agentic_implement.go`: `finalizeAgenticCandidate` takes the hold being resumed and the child evidence IDs.
  - `internal/ghtriage/agentic_fanout.go`: pass the child evidence IDs to finalize; move the child-acceptance loop into one helper that resume also calls.
  - `internal/ghtriage/implementation.go`: one call in `Prepare`, before `tryPrepareAgentic`, and the `ImplementationResult` comment.
  - `cmd/summa42-box/ghimplement.go` (`implementOutcome`) and `cmd/summa42-box/ghpipeline.go` (`errHeld`, `heldExitCode`, `exitStatus`, `pass`).
  - `README.md`, and `docs/superpowers/specs/current_state.md` if it describes the hold.
  - Their `_test.go` files.
- Not in scope: `internal/repoworkspace` (use `CreateCleanCheckpointBundle` and `CollectBundleCandidate` as they are; if either refuses the stored bundle, stop: S6), `internal/workflowcase` (no unblock path: the case stays `ACTIVE`), checkpoints (resume does not call `latestCheckpoint`), and F24a's files other than `agentic_deps.go`.
- Test first. `internal/ghtriage` tests reuse the `readyDependencyImplementation` and `writeCheckpointMockDocker` harness from `agentic_deps_test.go`; the mock docker appends one line to a counter file each time it runs.
  - `TestHeldCandidateStoresBundle`: after the hold, the gate record has `bundle_evidence_id`, `tree_sha`, `changed_paths`, `repository` and `plan_evidence_id`; the bundle evidence, collected into a new directory, has that tree; the held Attempt is `FAILED`; the case is `ACTIVE`, not `BLOCKED`; its board card is `HELD`. Replace the `BLOCKED` check in `TestNewDependencyHoldsCandidate` with these.
  - `TestHeldCandidatePendingDoesNotRunSandbox`: a second `Prepare` while packets are pending returns `Held`, starts no Attempt, and leaves the docker counter unchanged.
  - `TestHeldCandidateResumesFromStoredBundle`: sign `APPROVED` for both packets with F24a's helper, delete the first run's workspace root so only evidence remains, and call `Prepare` with a new root. The docker counter is unchanged; a new Attempt with a new fence completes; the recorded candidate's tree SHA equals the hold's `tree_sha`; the validation commands ran; `AllPassed`; the case moved to `REVIEW`.
  - `TestResumeRefusesNarrowedScopeOrOtherTree`: (a) after the hold, the manifest `AllowedPaths` no longer include `code.go` → resume fails closed and records nothing; (b) a gate record whose `tree_sha` differs from the stored bundle's tree → refused.
  - `TestRejectedDependencyBlocksHeldCase`: one packet `REJECTED` → `Prepare` assesses `Unknown` with `implementation-held:dependency-rejected`; the case is `BLOCKED`; no Attempt, no sandbox.
  - `TestResumedGateRequiresExactlyHeldChanges`: the resumed gate finds a change set that differs from the hold's entries (fixture: a hold record with one entry removed) → refused.
  - `TestHeldFanOutChildrenAcceptedOnResume` (F25 follow-up; mirror `TestChildrenNotAcceptedBeforeParentValidation`): a fan-out whose merged candidate adds a dependency is held, and its children stay completed-but-unaccepted. After approval, a resume with passing validation accepts each child with `[child evidence, resumed implementation evidence]`. With failing validation they stay unaccepted.
  - `cmd/summa42-box` (R3): `TestHeldExitsNonZero`: `exitStatus(implementOutcome(ImplementationResult{Held: true, HeldReason: "..."}))` is 4 and stderr starts with `held`. Add a `held` row to the pipeline table test (`ghpipeline_test.go:208`): `implement` returns `errHeld`, the pass succeeds and reports `skipped=held`.
- Change:
  - Hold, in `enforceDependencyGate` before any packet: `CreateCleanCheckpointBundle(boxRepo, baseSHA, candidateSHA)`, `Put` as `implementation.dependency_hold.bundle.v1`. Add the five fields above, plus `child_task_ids` and `child_evidence_ids`, to `DependencyGateRecord`. If the bundle or the record cannot be written, fail the Attempt: there is no hold without a stored bundle. Keep `FailAttempt(..., "implementation:dependency-gate")`. Replace the `Unknown` assessment with `moveBoardColumn(..., board.ColumnHeld, ...)` citing the gate record.
  - `Prepare`: for an `ELIGIBLE` task, before `tryPrepareAgentic`, find the newest `KindDependencyGate` record with `bundle_evidence_id` set for this case, work, task, plan evidence ID and base SHA (`FindByKind`, newest first, limit 128 as in `latestCheckpoint`). None: the path is unchanged. Found: look up each entry with F24a's functions (an entry with a packet: that packet's decision; an entry released by a tuple at hold time: the newest tuple decision).
    - Any `REJECTED`, or a released entry that is no longer approved: assess `Unknown` with `implementation-held:dependency-rejected`, citing the decisions, and return `ErrDependencyRejected` (exit 1).
    - Any pending: return `Held` with reason `implementation-held:awaiting-owner (<n> of <m> pending)`, the gate record ID and the pending packet IDs.
    - All approved: resume.
  - Resume:
    - Refuse when agentic is not configured or the owner scope is empty.
    - `StartAttempt` on the task (holder `github-issue-dependency-resume`, the normal implementation lease). If it fails and the task is no longer `ELIGIBLE`, return `Busy`, as `runAgenticAttempt` does.
    - Write the bundle to `<root>/<attempt>-<hex>/out/candidate.bundle` (created as `createAttemptParent` does, removed on return). `CollectBundleCandidate` into `<root>/box-<new attempt>` with `OwnerScope(plan, manifest).Paths`, no prefixes, `Greenfield: false`, and `ExtraPipelinePaths` and `AllowExecutableEdits` from the manifest. Refuse unless the tree SHA and the changed paths equal the hold record's.
    - `finalizeAgenticCandidate` with the new Attempt, the hold record (the gate then requires exactly the held changes, all approved, and otherwise returns an error), and the hold's child IDs and evidence. When it returns `AllPassed` with an evidence ID, accept the children with the shared helper.
    - Write `implementation.dependency_hold.released.v1` with the hold record ID, the resumed Attempt ID and the implementation evidence ID.
  - `cmd/summa42-box`: `errHeld = errors.New("held")` and `heldExitCode = 4` in `ghpipeline.go`. `exitStatus` maps it and prints `held: <reason>` (`implementOutcome` returns `fmt.Errorf("%w: %s", errHeld, reason)` for any `result.Held`). `pass` treats it as a skip. Update the `implementOutcome` comment.
- Done when: the named tests pass; verification passes; the counter tests show no sandbox for a held case; the README says that a held implementation exits 4, waits for `summa42 dependency approve|reject`, and resumes from the stored bundle.

**F28 `S`: create-only push and publish mode.**
- After: F55. Until the config error is returned, publish cannot tell an API Project from one whose manifest did not load.
- Findings: C6.md:48, C6.md:49. The merged diff bytes of a fan-out candidate (C6.md:50) are already computed since F24b (#240, `mergedDiffBytes` in `agentic_fanout.go`), so that test and file are no longer part of this card.
- Files: `internal/repoworkspace/push.go:76-91`, `internal/ghtriage/publication.go:237-266`.
- Test first:
  - `TestPushRefusesBranchCreatedConcurrently`
  - `TestApiModeNeverFallsBackToPush`
- Change: use `--force-with-lease=refs/heads/<head>:`. Fall back to push only when the mode allows it and the cause is the size limit.

**F26 `S` (shared defaults) / `O` (chunked review).**
- After: F28.
- Findings: C6.md:41.
- Problem, checked on `ef729c6`: without manifest limits, implement accepts 512 paths and 16 MiB (`agentic_implement.go:321-328`), while review refuses more than 64 paths or 512 KiB (`internal/repoworkspace/review.go`). The number 64 and the byte limit are also written out in `bundle_collect.go:255`, `agentic_fanout.go:254` and `export.go:71`.
- Files, `S` part: `internal/repoworkspace/review.go`, `internal/repoworkspace/bundle_collect.go`, `internal/repoworkspace/export.go`, `internal/ghtriage/codereview.go`, `internal/ghtriage/agentic_implement.go` (`checkCollectedSize`), `internal/ghtriage/agentic_fanout.go`, `internal/project/manifest.go` (validation).
- `S` part: one constant for the path and byte limits, shared by implement and review. Test: `TestImplementAndReviewLimitsMatch`. Until the `O` part exists, manifest validation refuses limits above the review limits. Test: `TestManifestRefusesLimitsAboveReview`.
- Keep apart: the API export limit (64 files, 256 KiB, `MaxContextBytes`) decides whether a candidate is `Oversized` and needs push. It is a different, smaller limit. Name it, but do not merge it into the shared one.
- `O` part: the chunked review projection from spec §2.2.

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

**F60 `S+`: agentic workspaces are collected.**
- After: none. Uses F12 (merged in #222).
- Findings: 2026-12-21 review, finding 6. No C6.md line.
- Problem: directories of failed agentic Attempts stay under the workspace root forever.
  - `Implementer.prepare` calls `repoworkspace.GC` only after `tryPrepareAgentic` has returned unhandled (`internal/ghtriage/implementation.go:260-269`), so a repository served by the agentic path never reaches it.
  - The keep function looks the directory name up as an Attempt ID, and a failed lookup means keep. The agentic names never match: `box-<attempt>` (`agentic_implement.go:762`, `agentic_deps.go:755`), `box-merged-<attempt>` (`agentic_fanout.go:229`), `cp-box-<attempt>-<seq>` (`agentic_checkpoint.go:258`) and `<attempt>-<16 hex>` (`createAttemptParent`, `agentic_implement.go:366`).
  - The last two are removed when the Attempt returns, so they are left only by a crash of the Box. The `box-*` ones have no other cleanup.
- Files: `internal/ghtriage/implementation.go`.
- Test first:
  - `TestAgenticWorkspacesOfFailedAttemptsAreCollected`: one directory of each name form, for a `FAILED`, a `CANCELLED` and an `EXPIRED` Attempt, is gone after the next `Prepare` that the agentic path handles.
  - `TestGCKeepsLiveAndCompletedAgenticWorkspaces`: directories of an Attempt that is running or completed stay. Review and publish still read the completed one.
  - `TestGCKeepsUnknownDirectories`: a name that is none of these forms, or whose Attempt is not found, stays.
  - `TestUnremovableLeftoverDoesNotBlockImplementation`: a leftover that cannot be deleted is reported, and the next Attempt still runs.
- Change: run the collection before the agentic path, map each name form back to its Attempt ID, and keep the current state rule (only failed, cancelled and expired Attempts are collected).
- Do not: let a failed removal fail the Attempt on the agentic path. After a crash, `<attempt>-<hex>` can hold files owned by the container UID (65532) that the Box user cannot delete; today's `return ..., err` would then block every later implementation. If removing those needs the F12 cleanup container (`CleanupWorkspaceContents`), stop and hand over (S6): it is outside this card's files.
- Non-goals: collecting completed Attempts after publication (the JSON path keeps them too), and the directories of completed fan-out children whose parent failed (F61 decides whether they are reused).
- Done when: the four tests pass and the JSON path collects as before.

**F61 `O` then `S+`: a fan-out retry resumes its children and leaves none behind.**
- After: F25 (#235) and F54 (#232), both merged. Must be merged before `sub_tasks` are turned on in the planner prompt (spec §7 item 2) and before F58c. Dormant until then: no planner prompt asks for `sub_tasks`.
- Findings: 2026-12-21 review, finding 7. No C6.md line.
- Problem:
  - `runFanOutAttempt` creates its child Tasks without an idempotency key (`internal/ghtriage/agentic_fanout.go:64-71`), so every parent Attempt creates new ones. `latestCheckpoint` matches on the Task ID (`agentic_checkpoint.go:184`), so the child checkpoints F25 turned on (spec §4.1.2) are stored and never resumed. `TestChildCheckpointsEnabled` proves only that they are stored.
  - A child whose sandbox fails goes back to `ELIGIBLE` (`execution.FailAttempt`), and a child that was never started stays `ELIGIBLE`. When the parent fails, nothing retires them.
- Decision needed (Opus), before any code:
  - Child identity. Recommended: an idempotency key from the parent Task ID, the sub-task index and a hash of the sub-task. A changed plan is new work with a new parent Task, so its children are new too.
  - What a retry does with a child that already completed (`AWAITING_VERIFICATION`): it cannot be leased again. Recommended: reuse its candidate after `VerifyCandidate` on its stored repository, because running paid work again is what checkpoints are there to avoid. The note must say what happens when that repository is gone, since the child evidence holds the candidate record, not a bundle.
  - What a retry does with a `BLOCKED` child. With stable IDs a child is blocked on its second failure with the same signature, and the signature is the constant `child-sandbox-failed`, so the parent could not retry it a third time.
  - When children are retired. Recommended: when the parent Task can no longer be retried, cancel its `ELIGIBLE` children with `execution.CancelEligibleTask`.
- Files: `internal/ghtriage/agentic_fanout.go`. The note may add files; name them there.
- Test first:
  - `TestParentRetryReusesChildTasks`: two Attempts of one parent Task use the same child Task IDs.
  - `TestChildResumesFromItsCheckpointOnParentRetry`: the child of the second parent Attempt starts from the commit its first Attempt checkpointed, and must add a commit (F23).
  - `TestChangedPlanGetsNewChildTasks`
  - `TestTerminalFanOutLeavesNoEligibleChild`
- Done when: the decision note is in the PR and the tests pass through `Implementer.Prepare`, not only through `runFanOutAttempt`.

**F58 (parent, historical): large work is recognised and reconnoitred before planning. Split into F58a, F58b and F58c on 2026-12-17.**
- History: added in #230 as one decision card (`O`, `OWNER`) after an Owner discussion on 2026-12-17. On the same day the Owner asked for three build cards and fixed their frame: the estimator is deterministic and runs in shadow mode before it may hold anything; recon has no network, reports a diff against the manifest with every widening flagged, and reads outside `allowed_prefixes` only with a per-case Owner permission; the `sub_tasks` split waits for live fan-out and spec §7 item 2. F58 is no longer a card to work on (status `split`). The text below is kept because F58a to F58c cite it.
- Findings: Owner discussion, 2026-12-17. No C*.md line: this is a new capability, not a review finding.
- Problem (established from the repository on 2026-12-17; shared by F58a to F58c): Summa42 learns that a task is too large only when a stage fails, after model calls were spent.
  - Grounding is bounded: at most 32 files and 256 KiB of context (`internal/repoworkspace/source.go:25-35`, `internal/ghtriage/grounding.go:37`). The planner selects at most 32 context files and 1 to 64 allowed paths (`internal/ghtriage/plan.go:397`). Read mode gives the planner at most 4 read turns under `allowed_prefixes` (`internal/ghtriage/plan_read_loop.go:20-21`), and fails when the pinned files alone exceed the byte budget (`:58`).
  - Larger work fails late: at grounding, at collection (`Oversized`, `internal/repoworkspace/bundle_collect.go:255`), at the dependency gate, or at the scope check. Nothing tells the Owner up front that the manifest scope is missing or too narrow, which dependencies are unknown, or that the work should be split.
  - `sub_tasks` exist (`plan.go:66`, at most 8, `plan.go:134`) and are checked against the manifest scope (F51), but no planner prompt asks for them, so fan-out is dormant (`planner.go:118-120`, spec §7 item 2).
- Assumptions (true today; F58a to F58c keep them and do not change them):
  - No code index: grep finds no symbol, ctags or embedding index in `internal/` or `cmd/`. Every signal comes from the pinned commit.
  - Full checkout: `repoworkspace` clones the whole repository and checks out the full tree at the pinned commit (`internal/repoworkspace/source.go:204`). No shallow or sparse checkout.
  - Single-host fan-out: spec `2026-12-01-large-and-greenfield-work-design.md` §4.1; cross-host is a non-goal there (§5). `max_parallel_sandboxes` defaults to 2 (`internal/ghtriage/agentic_fanout.go:71-73`).
  - Git in `repoworkspace` cannot reach a remote: every call runs with `protocol.allow=never` (`internal/repoworkspace/source.go:134`), and `git()` output is capped at `MaxContextBytes` (`:111-119`).
- Status table: it was behind `main` when this was written; the rows were brought up to date on 2026-12-21. The merge
  facts cited in F58a to F58c come from `git log` on 2026-12-17.
- Lesson from F21 (merged in #229 on 2026-12-17): its Opus review finding B1 was that ordinary npm and Go client traffic raised a High rogue signal at the registry proxy. No F58 card uses the network, so none can repeat it; F58b keeps a test that proves it.
- Where the ten "decisions needed" of #230 are answered: 1 (signals, thresholds) in F58a; 2 (when recon runs) in F58a and F58b; 3 (who approves scope and split) in F58b and F58c; 4 (where the report lives) in F58a and F58b; 5 (caps) and 6 (grounding budget) in F58b; 7 (where recon runs, what it reads) in F58b; 8 (traffic, rogue signals) in F58a and F58b; 9 (fail closed) in all three; 10 (mechanism) in F58a and F58b. What is still open is named in each card under "Open, for the Owner".

**F58a `S+` (Part 1, shadow) / `O` then `S+`, `OWNER` (Part 2, enforce): a deterministic large-work estimator, shadow first, then an early hold.**
- After: F26 (`S` part only), F27.
  - F26 `S` part: two of the signals compare against the implement and review limits, which disagree today (C6.md:41: with `git_push` and no `max_changed_paths`, implement accepts 512 paths and 16 MiB, review 64 paths and 512 KiB). The estimator reads the one shared constant F26 adds, never a copy of either number. The `O` part (chunked review) is not needed.
  - F27: for a greenfield repository the size and grounding signals measure what `Capture` pins for an empty or scaffold-only tree. F27's decision note defines that; before it, every greenfield case would be `unknown`.
  - Uses, already merged: F02 (`OwnerScope`, #207) and F51 (`ManifestResolver` in the planner, #225). The parent's `After: F21` is dropped for F58a: it was there only because recon might call the registry, and F58a uses no network.
- Wave: 4.
- Findings: F58 (parent). C6.md:41 and C6.md:43 for the limit and greenfield signals.
- Scope: one deterministic function that classifies a case before the first planning model call and records its verdict and reasons as evidence. Two parts, each on its own branch and draft PR (`fix/F58a-estimator-shadow`, `fix/F58a-estimator-enforce`), the way F26 has an `S` and an `O` part:
  - Part 1 (shadow): the estimator, its evidence record and the report. This part contains no hold code, so it cannot block anything.
  - Part 2 (enforce): only after the exit criteria below hold. Opus writes a calibration note from the shadow data, the Owner approves it, and the hold is added behind a per-repository mode the Owner signs.
- Non-goals:
  - No model call and no network, in either part.
  - No code index, no symbol search, no shallow or sparse checkout (F58 assumptions).
  - No recon (F58b) and no `sub_tasks` (F58c).
  - No change to `OwnerScope` (F02), the grounding budget, `FileSelection.Validate`, the dependency gate (F03) or the registry proxy (F21).
  - No automatic manifest change. Part 1 never holds, fails or changes a case or a plan.
- Inputs (all loaded by `Planner.planCase` or reachable from it; nothing is fetched):
  - the issue `Snapshot` (`internal/ghtriage/document.go:78`: title, body, labels) that `planCase` loads from evidence before any model call;
  - the pinned commit and checkout from `GroundingConfig` (`grounding.go:24-34`): `Source.LocalPath`, `Source.Commit`, `Source.Paths`, `AllowedPaths`, `AllowedPrefixes`, `ContextBytes`, `ReadMode`;
  - the verified manifest for the repository through the existing `ManifestResolver` (`planner.go:90`, wired by `manifestScopeResolver` in `cmd/summa42-box/main.go:2038`): `AllowedPaths`, `AllowedPrefixes`, `PipelinePaths`, `Greenfield`, `MaxChangedPaths`, `MaxDiffBytes` and the registry mode (`teb.RegistryConfig.Mode`: `none`, `lockfile` or `prefixes`);
  - the existing limits: `repoworkspace.MaxFiles` (32), `repoworkspace.MaxContextBytes` (256 KiB), `repoworkspace.MaxLockfileBytes` (32 MiB), the selection cap of 64 allowed paths (`plan.go:397`), and the shared implement and review limit from F26.
- Signals. Each is a pure function of the inputs. Tree data comes from one bounded `git ls-tree -r -l` at the pinned commit; no file content is read except the lockfile sizes and module names in signal 6.
  1. `scope_files`, `scope_bytes`: tracked regular files and their bytes under the manifest part of the scope (`allowed_prefixes` ∪ `allowed_paths`, minus pipeline paths).
  2. `named_paths`, `named_areas`: tokens of the issue title and body that are exactly a tracked path or directory at the pinned commit (exact, case-sensitive; no fuzzy match, no symbol lookup), and the number of distinct parent directories among them.
  3. `named_outside_scope`: named paths outside the manifest part of the scope. Not computed for a greenfield repository, where the manifest part is replaced (spec §7 item 1).
  4. `grounding_overflow`: the pinned `Source.Paths` plus the named in-scope files exceed the grounding budget (`ContextBytes`, else `MaxContextBytes`) or `MaxFiles`, from `ls-tree` sizes. It predicts the failure `plan_read_loop.go:58` and `Capture` hit today after model calls.
  5. `paths_over_limit`: the named files, plus every file under a named directory, exceed the shared path limit (F26) or the 64-path selection cap.
  6. `lockfile_over_limit` and `deps_named`: a lockfile that `teb.LoadLockfileAllowlist` reads is larger than `MaxLockfileBytes`; the issue names a dependency manifest or lockfile the dependency gate parses (F03). `registry_mode` is recorded with them: `none` means any new dependency needs an Owner-signed allowlist change.
  7. `greenfield`: the manifest marks the repository greenfield; signals 1 and 4 then measure the F27 contract.
- Output: a verdict `small`, `large` or `unknown`; the fired signals, each with its value and the threshold it crossed (the reasons); and the estimator version. `unknown` means a signal could not be computed, and the record names which one and the error.
  - Part 1 rule: `large` when signal 3, 4, 5 or `lockfile_over_limit` fires against an existing hard limit, else `small`. Signals 1, 2 and `deps_named` are recorded without a threshold: they are the calibration data.
- Place in the flow: inside `Planner.planCase` (`internal/ghtriage/planner.go:279`), after the case-room check and `loadSnapshot`, and before both the read-mode branch (`planWithReads`) and `captureGrounding`, whose `selectFiles` is already a model call in prefix mode. Plan repair work for the same inputs reuses the record by content hash, as `captureGrounding` does for `KindSourceContext`. The `cmd/` callers (R3) are `run-gh-plan` (`runGHPlan`, `cmd/summa42-box/main.go:2131`) and the pipeline's plan stage, which calls `runGHPlan` (`cmd/summa42-box/ghpipeline.go:276`).
- Shadow data:
  - One evidence object per estimate, new kind `github.issue.plan.estimate` (named like `KindPlan` and `KindPlanFailure`), subject the work ID. Canonical JSON: schema `large_work.estimate.v1`, estimator version, mode, case ID, work ID, revision, repository, pinned commit, a hash of the scope inputs, the signals, the verdict, the reasons and the error. Path lists are cut at 64 entries and carry the total count.
  - The record is never projected into a model prompt (R12). Only the case report and the shadow report read it.
  - `summa42 case report` shows the case's estimate (`internal/casereport`). A new `summa42-box large-work-report --mission <id>` (name proposed) prints each estimate next to structured case facts that already exist: final state and phase, the last assessment reason, whether `github.issue.plan.failure`, `github.issue.stage.failure` or `implementation.dependency_gate.v1` evidence exists, the collection `Oversized` flag, plan review verdicts, and model calls and tokens from the case report. It does no matching on error text (R4).
  - The report labels nothing. Whether a case was large in fact is written in the calibration note and approved by the Owner, the way M6-T3 shadow mode records what would have happened and compares it after the Owner decides.
- Missing or uncertain data:
  - Part 1: an estimator error never blocks planning, because shadow must cause no effect. It is recorded as verdict `unknown` with the error. When the record itself cannot be stored, planning still continues, and the failure goes into a new `PlannerResult.EstimateFailures` field and stderr (the exit code does not change, so the pipeline behaves as before). The shadow report counts a case without a record as a gap, and a gap counts against the exit criteria, so silence never looks like agreement.
  - Part 2: `unknown` holds, like `large` (§2 rule 4).
- Exit criteria, shadow to enforce. Part 2 starts only when all of these hold. Opus checks them in the calibration note and the Owner approves:
  1. Coverage: every case planned in the evaluation window has an estimate record. A gap restarts the window.
  2. Sample: at least `N_min` estimated cases, at least `K_min` of them labelled large in fact. Both are parameters the calibration note proposes. The floor is the Owner's existing shadow rule for automation: 5 consecutive agreeing shadow cases (development plan §2.4).
  3. Thresholds for signals 1, 2 and `deps_named`: on the labelled window, keep only the threshold sets that hold every case labelled large (no miss); among them, choose the one that holds the fewest cases labelled small; on a tie, choose the one that holds less.
  4. False holds: the chosen set holds at most a share `F_max` of the cases labelled small. `F_max` is the Owner's number. If no set meets criteria 3 and 4, enforcement stays off and the window continues.
  5. The hard-limit verdicts of Part 1 agree with every labelled case. Each disagreement is explained in the note before enforcement.
- Steps, Part 1:
  1. Write the Part 1 tests below and see them fail.
  2. `internal/repoworkspace/source.go`: a bounded tree listing with sizes at a full commit (`ls-tree -r -l -z` streamed through `gitStream`, counting entries and bytes, with an entry cap that fails closed). Not `TrackedFiles`: its output shares the 256 KiB `git()` cap and would make every large repository `unknown`.
  3. `internal/ghtriage/estimate.go` (new file in the existing package, no new package): the input, the result and the estimate function. It imports no network, model, `teb` or `climodel` package; the lockfile sizes come from the tree listing and the module names from `runtime.LoadBaseRegistryAllowlist`, passed in by the caller.
  4. `internal/ghtriage/planner.go`: call it in `planCase` at the place above, store the record, and add `EstimateFailures` to `PlannerResult`.
  5. `cmd/summa42-box/main.go` (`runGHPlan`): print the verdict in the JSON result. `cmd/summa42-box/large_work_report.go` (new) and its registration. `internal/casereport/report.go`: show the estimate.
  6. README and `docs/superpowers/specs/current_state.md`: one sentence saying the estimator runs in shadow mode and holds nothing (§2 rule 6, R7).
- Steps, Part 2 (after the exit criteria):
  1. The calibration note (Opus) in the Part 2 PR: the window, the labels, the chosen thresholds with the shadow report attached, and the Owner's `F_max`.
  2. `internal/project/manifest.go` and `cmd/summa42-box/project_manifest.go`: a per-repository `large_work_mode`, `shadow` by default or `enforce`. It only narrows (R6) and is Owner-signed with the rest of the manifest. `summa42 project apply` lists it once F31 is merged; because it narrows, Part 2 does not wait for F31.
  3. `internal/ghtriage/planner.go`: in `enforce`, `large` or `unknown` holds the case before any model call, the same way `Planner.holdCase` does (an `UNKNOWN` assessment, outcome `BLOCKED`), with reason `large-work:<fired signals>` and the estimate's evidence ID. `small` plans as before. F58a adds no release path: a held case moves on the same way as any other planner hold today, until F58b routes `large` to recon.
  4. `internal/ghtriage/estimate.go`: the thresholds as constants that carry the calibration note's ID. Manifest validation refuses `enforce` while that ID is empty.
- Decisions, settled:
  - Deterministic, with no model call and no network, in both parts: the Owner's instruction of 2026-12-17, R4 (no constant or canned verdict) and the F21 B1 lesson. A test proves it, not a convention, and `repoworkspace` git already cannot fetch (`source.go:134`).
  - Shadow before enforcement: the Owner's instruction, with M6-T3 shadow mode ("changes nothing", records what would have happened) as the precedent. Part 1 has no hold code, so shadow first is structural, not a flag.
  - Fail closed in enforce, no effect in shadow: §2 rule 4 for Part 2; for Part 1, gaps are counted against the exit criteria instead of being ignored.
  - Where the evidence lives: Box evidence, never in a model prompt (R12, development plan §2.5).
  - Thresholds are calibrated, not guessed: Part 1 uses only existing hard limits; every other threshold is a parameter chosen by exit criterion 3.
  - Who turns enforcement on: the Owner, by signing `large_work_mode: enforce` after approving the calibration note. A delegation (M5) cannot. Hence `OWNER` on Part 2.
- Open, for the Owner: `F_max` (exit criterion 4), and accepting or changing the `N_min` and `K_min` the calibration note proposes.
- Risks and safeguards:
  - A very large repository makes the listing slow or big: it is streamed and capped, and hitting the cap gives `unknown` (no effect in shadow, a hold in enforce).
  - Exact path matching misses an issue that names only symbols: a known blind spot (no code index). The labels show how often it happens, and exit criterion 5 surfaces it.
  - The estimate drifts from what grounding really does: signal 4 uses the same budget constants and `Source.Paths`, and F26 removes the second set of limits.
  - Issue text is untrusted: it is only split into tokens and compared with tree paths. Nothing in it is executed or obeyed.
  - Evidence growth: one bounded record per work ID, reused on repair.
- Test first, Part 1:
  - `TestEstimatorClassifiesFromRecordedSignals`: a fixture repository at a pinned commit and a fixed issue give exactly the expected signals and verdict, twice in a row.
  - `TestEstimatorRunsBeforeAnyModelCall`: in read mode and in prefix mode, the estimate evidence exists before the fake model's first call, `selectFiles` included.
  - `TestEstimatorImportsNoNetworkOrModelPackage`: `go/parser` over `estimate.go` finds no `net`, `net/http`, `internal/teb`, `climodel` or `modelrun` import.
  - `TestShadowEstimateCausesNoEffect`: a `large` verdict in shadow; the case reaches plan review work with the same plan evidence hash as a run without the estimator.
  - `TestShadowEstimateErrorRecordedAsUnknown`: an unreadable tree gives an `unknown` record with the error, and planning continues.
  - `TestEstimateStoreFailureReportedNotSilent`: when the record cannot be stored, `EstimateFailures` names the case and planning continues.
  - `TestEstimatorGreenfieldScaffoldOnly`: a scaffold-only greenfield repository gets a verdict, not `unknown`.
  - `TestLargeWorkReportThroughCmd`: through `cmd/summa42-box`, the report lists each estimate with the case facts, and a case without a record as a gap.
- Test first, Part 2:
  - `TestEnforcedLargeEstimateHoldsBeforeModelCall`: zero model calls, the case is `BLOCKED` with reason `large-work:...` and cites the estimate.
  - `TestEnforcedUnknownEstimateHolds`
  - `TestEnforcedSmallEstimatePlansUnchanged`
  - `TestEnforceModeRefusedWithoutCalibration`: manifest validation refuses `enforce` while the thresholds carry no calibration ID.
- Done when:
  - Part 1: the Part 1 tests pass; every case `run-gh-plan` plans has one estimate record or a reported `EstimateFailures` entry; grep finds no hold, refusal or model call in the estimator path; verification passes; README and `current_state.md` say "shadow, holds nothing". The status row reads `Part 1 done (#<pr>), shadow`.
  - Part 2: the calibration note is approved by the Owner in the PR; the Part 2 tests pass; with `shadow` the behaviour is the same as after Part 1. Only then is the row `done`.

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
- After: F05, F06 (both merged), F35. `modelrun.RegisterRoleHomes` is process-global and every command clears it on return (`cmd/summa42-box/main.go:1184-1185`, `ghpipeline.go:565-566`), so overlapping steps would clear or overwrite each other's probes.
- Decision F00(f): the pass only starts or continues a lease and moves to the next Project. Execution runs under its own lease and the manifest wall time.
- Findings: C8.md:23.
- Files: `cmd/summa42-box/serve.go` (`runRound`, `runProjectOncePass`, `defaultProjectPassTimeout`), `cmd/summa42-box/project_manifest.go`.
- Test first: `TestLongWorkerStepNotCancelledByPassTimeout`. A worker step longer than `--project-timeout` keeps running, and the next Project's pass still starts on time.
- Change: launch the worker step detached from the pass context. The step is bound by its lease and wall time. Track running steps per Project so that a Project with a running step is not started twice.
- Watch for:
  - The agentic implementation runs in the pipeline stage of the pass, not in the worker step, and the same pass timeout bounds it (`runRound`, `defaultProjectPassTimeout`, 10 minutes). The card must cover both, or the paid step is still cancelled.
  - `runRound` reaps orphan containers at the start of every multi-Project round. `ReapOrphanSandboxes` spares only Attempts in the watcher registry, and the helper containers (audit, ownership handoff, export, cleanup, probe) are not registered. Today passes run one after another, so none is live then. A detached step's helper would be killed after a paid run. Add the test `TestReaperSparesHelpersOfRunningStep`.

**F50 `O` then `S+`: gh-pipeline per-case stages run only the pass Project's cases.**
- After: F05 (merged in #204), F30. The backfill below reads the envelope's Project, which F30 corrects, and both cards change `observe.go`.
- Priority: after F30, before the rest of Wave 5. F05 and F06 closed the scheduler half of C8.md:17; until this card is merged, a multi-Project `serve` can still mix cases of Projects that share a Mission.
- Findings: PR #204 (F05) review, threads 14 and 25. No C8.md line: found while reviewing F05.
- Decision note: `handover/F50.md` (2026-12-30). It wins over the text below: `workflow_cases.project_id` already exists (migration `00040`), so the migration only backfills it.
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

**F34 `S`, `OWNER`: login scope audit uses an allowlist.**
- Note: `scripts/setup-model-user.sh` is a protected path (R5). Prepare the change; the Owner merges.
- Findings: C3.md:23, C3.md:27.
- Files: `scripts/setup-model-user.sh:180,195-223`, `scripts/test_setup_model_user.py`.
- Test first:
  - `test_repo_status_scope_dropped`
  - `test_unparseable_json_login_dropped`
- Change: keep only `read:*` scopes and an explicit read-only list. Drop everything else. A JSON login file that fails to parse is dropped.

**F35 `S`, `OWNER`: role-home probes are registered per command.**
- Before: F32.
- Note: removing `RegisterRoleHomes` changes `internal/modelrun/preflight.go`, a protected path (R5) this card did not list. Prepare the change; the Owner merges.
- Findings: C3.md:24.
- Files: `cmd/summa42-box/main.go` (`registerRoleHomesForCommand` and its callers), `cmd/summa42-box/ghpipeline.go:565-566`, `internal/modelrun/preflight.go`.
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

**F38 `S`, `OWNER`: approvals end with their Task.**
- Note: `internal/approvals/` is a protected path (R5). Prepare the change; the Owner merges.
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

**F42 `OWNER`: the CI gate is required and fails closed.** Rewritten on 2026-12-21: F53 and F57 changed the workflow this card was written for.
- After: F53 (#217), F57 (#218), both merged.
- Findings: C1.md:27, C1.md:53; 2026-12-21 review, findings 3 and 5.
- Problem, checked on `ef729c6`:
  - Nothing is required on `main`. The branch API returns `required_status_checks.enforcement_level: off` with no contexts, and there are no rulesets (read on 2026-12-21; the full protection settings return 403 to the agent, so the Owner must confirm). The `ci.yml` header and F57 rely on a required green CI, and M0-T5 asks for it.
  - `protected-paths` passes when the dispatched branch has no open PR (`ci.yml:299-301`). A PR opened later on the same commit keeps that green check, although the gate never ran.
  - `protected-paths` also passes when the base commit has no gate script (`ci.yml:334-341`).
  - `verify_docs.py` runs only in `make verify`, never in CI. `test` is now a gate job without a checkout, so the step cannot be added there as this card used to say.
- Note: `.github/workflows/ci.yml` is a protected path. Prepare the change; the Owner merges.
- Files: `.github/workflows/ci.yml`, `scripts/test_ci_workflow.py` (new test).
- Test first, `scripts/test_ci_workflow.py`, reading `ci.yml` as text (no YAML package in the standard library):
  - `test_docs_job_runs_on_docs_only_changes`: the docs job exists, runs `verify_docs.py`, does not depend on `docs_only`, and is in the `needs` list of `test`.
  - `test_dispatch_without_open_pr_fails_the_gate`
  - `test_missing_gate_script_fails_the_gate`
- Change:
  - Add a `docs` job: checkout, then `git ls-files -z '*.md' | xargs -0 python3 scripts/verify_docs.py`. It has no `docs_only` condition, because a docs-only change is the one it is for. Add it to the `needs` list of `test`.
  - `protected-paths`: a `workflow_dispatch` on a branch other than `main` with no open PR fails, and says to open the PR and dispatch again. A push to `main` or a dispatch on `main` still passes with a message.
  - `protected-paths`: fail when the base commit has no gate script. The gate is in `main` since #186, so only an older base can hit this.
- Owner settings, after the merge (M0-T5): require `test`, `oci-acceptance` and `protected-paths` on `main`, and code-owner review. `oci-acceptance` and `protected-paths` are separate checks: `test` does not wait for them, so each must be required by name. On a docs-only run `oci-acceptance` is skipped, which GitHub counts as passed.
- Done when: the tests pass; a dispatch before the PR is opened is red and a dispatch after it is green; a docs-only PR with a broken link is red; and the branch API lists the three required checks.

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
- After: F09 (merged in #209), F56 (same script).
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

### Wave 10: large work after the shadow data (F58b, F58c)

These cards depend on cards in Waves 4 and 9 and on data that F58a collects, so they come after Wave 9. F58c is deferred: it is planned here, but no branch or PR is opened until its conditions hold.

**F58b `O` then `S+`, `OWNER`: a recon Attempt without network reports a diff against the manifest.**
- After:
  - F58a, with its shadow data evaluated: Part 2 merged, which by its exit criteria requires the evaluated shadow data. Part 2
    rather than Part 1 (added, a stricter form of the Owner's condition), because recon is reached only from F58a's `large`
    verdict in `enforce` mode, and the recon caps are chosen from the cases labelled large in F58a's calibration note. If
    the calibration keeps enforcement off, F58b waits too.
  - F09, F45: the parity runner is how the effect of recon on outcomes and spend is measured. C7's recommendation forbids live benchmark runs until both are merged, and F45 adds the `proxy_usage` totals to the case report.
  - F31 (added): every widening is approved by the Owner through `summa42 project apply`, which shows every authority field only after F31 (C8.md:22). Without it the Owner could sign a widening they were not shown.
  - F21 (added; merged in #229): the registry part of the diff uses the registry modes F21 wired (`teb.RegistryConfig`: `none`, `lockfile`, `prefixes`) and the lockfile module set read Box-side at the pinned commit (`runtime.LoadBaseRegistryAllowlist`).
  - Uses, already merged: F02 (`OwnerScope`; the diff is against its manifest part), F04 and F07 (data class).
- Wave: 10.
- Findings: F58 (parent).
- Scope: a read-only recon step for a case that F58a classified `large`. It runs as its own Task and Attempt, maps the repository at the pinned commit, and hands the Box one report: a map and a diff against the manifest with every widening flagged. It changes nothing: no manifest, no allowlist, no grant.
- Non-goals:
  - No network of any kind: no model provider route, no registry proxy, no mediated fetch, no `git fetch`.
  - No model call (it would be network). A model-assisted recon is not part of this card (see "Open").
  - No execution of anything from the repository: no build, no test, no `go list`, no package manager. CI files are listed, read only under the read rules below, and never changed or run.
  - No manifest change, no applied or pre-filled manifest, no approval, no signature. Recon proposes; the Owner signs.
  - No `sub_tasks` (F58c). No code index, no sparse checkout, no cross-host work (F58 assumptions).
- Attempt contract:
  - New work kind `github.issue.recon` and executor `github-issue-recon` (names proposed, following `github.issue.plan.review`). One Task per case revision. One Attempt at a time, under a lease, started with `execution.Service.StartAttempt` and completed with `verification.Service.CompleteAttemptWithGuard`, as `planreview_attempt.go` does. The report is stored only while the lease is held, checked in the storing transaction.
  - Trigger: only F58a's `large` verdict in a repository with `large_work_mode: enforce`. The planner then proposes recon work instead of F58a's plain hold. A model, the issue text or a label cannot start or skip recon.
  - Runs Box-side on the host, read-only, on the same pinned commit the planner pins, through `repoworkspace` (git with `protocol.allow=never`). No container and no model user are needed, because nothing from the repository is executed.
- Inputs: case ID and revision; the accepted triage decision; the issue `Snapshot`; F58a's estimate evidence; the pinned commit and checkout; the verified manifest of the repository (`allowed_paths`, `allowed_prefixes`, `pipeline_paths`, `validation.commands`, `sandbox.registry_allowlist`, `sandbox.fetch_allowlist`, `sandbox.toolchains`, `sandbox.greenfield`, the limits); and, only if the Owner signed one, a per-case read grant.
- What recon may read:
  - (a) Tree metadata of the whole tree at the pinned commit (path, mode, size). No file content.
  - (b) File content under the manifest part of the scope (`allowed_prefixes` ∪ `allowed_paths`).
  - (c) The lockfile module set, as module names only, through `runtime.LoadBaseRegistryAllowlist`: the same Box-side read the registry proxy does since F21.
  - (d) Any other content outside `allowed_prefixes`: refused by default. Each refused read is counted and named in the report. It is allowed only under a per-case Owner grant (below).
- What recon maps (by file names and allowed content, never by running anything): modules (directories that hold `go.mod`, `package.json`, `Cargo.toml`, `pyproject.toml` or `requirements*.txt`), test locations by file pattern, build and tool files (`Makefile`, CI files), the dependency set, and the areas of the paths F58a found named in the issue.
- Output: one evidence object, new kind `github.issue.recon`, schema `recon.report.v1`, canonical JSON:
  - Header: case, work, Task and Attempt IDs, repository, pinned commit, manifest hash, F58a estimate ID, grant ID or none, the caps and how much of each was used, `complete` (true or false), and the refused reads.
  - Map: as above, path lists bounded like F58a's.
  - Diff against the manifest: a list of entries `{field, op, value, widening, because}`, sorted by field and value. `op` is `add`, `remove` or `change`; `because` names the signal or file behind the entry. The case report shows it as text, for example:
    ```
    recon diff: manifest sha256:<hash>, commit <sha>
    allowed_prefixes
      = internal/ghtriage/
      + internal/repoworkspace/                        WIDENING  named in issue: internal/repoworkspace/source.go
    sandbox.registry_allowlist
      + golang.org/x/sync                              WIDENING  not in go.sum at the pinned commit
    validation.commands
      + ["go","test","./internal/repoworkspace/..."]   WIDENING  new argv
    ```
  - Widening rule (a closed list; anything not on it fails closed as a widening):
    - Every `add` to `allowed_paths`, `allowed_prefixes`, the registry allowlist, `fetch_allowlist`, `validation.commands` or `toolchains`.
    - Every `change` towards more: the registry mode from `none` to `lockfile` to `prefixes`, `greenfield` or `allow_executable_edits` to true, or any limit raised (`max_changed_paths`, `max_diff_bytes`, `max_parallel_sandboxes`, `context_max_bytes`).
    - Every `remove` from `pipeline_paths`.
    - Every other `remove` or lowering is a narrowing and is listed with `widening: false`. A field the rule does not know is a widening.
- What follows from the report:
  - Complete, no widening: the case goes on to planning. The planner receives a bounded summary of the report as evidence (R12), never raw files, and keeps its own grounding budget (`MaxContextBytes`).
  - At least one widening: the case is held (`UNKNOWN`, reason `recon-widening`). The Owner reads the diff in `summa42 case report` and, if they agree, edits and signs the manifest with `summa42 project apply`. Recon never writes that manifest.
  - A cap hit: the report is stored with `complete: false` and the case is held (`recon-incomplete`). Planning never runs on a partial view.
  - An error, a lease loss or a failed check: hold (`recon-failed:<class>`) and no guess (§2 rule 4).
- Per-case Owner grant for reads outside `allowed_prefixes`:
  - Off by default. Only the Owner can sign it, with the Owner key (`identity.NewLocalEd25519`, through `loadOwnerSigner` as `summa42 project apply` does), using a new `summa42` command (name proposed: `summa42 case recon-grant`).
  - It is bound to one case, one revision, one pinned commit, an exact list of prefixes (each a tracked directory, never `.git`), one recon Attempt (used up when that Attempt starts) and an expiry. It does not carry over to another case, revision, commit, prefix or Attempt.
  - It is stored as evidence. Its ID is in the report header, and `summa42 case report` shows it. A delegation (M5) cannot sign it; a model cannot request it.
  - It widens only what recon may read. It does not change the manifest, and the data class rules still apply: the summary reaches only the models the Project may already use for that repository (F04, F07).
- Caps: files read, bytes read, wall time (the lease) and report size. These are parameters set in the decision note from F58a's data: the smallest caps that would have completed recon on every case labelled large in the calibration window, measured from F58a's tree data.
- Steps:
  1. Decision note (Opus) in the PR, before the build: the caps from F58a's data; how the planning gate (`internal/ghtriage/planning.go`, `PlanningGate.List` today takes only triage and plan-repair work) accepts a case whose recon completed clean, bound to the same revision and commit; and the grant record (recommended: an Owner-signed evidence record, as F24's decision does for dependency approvals, not `internal/approvals`, which binds external operations and is a protected path, R5).
  2. Write the tests below and see them fail.
  3. `internal/ghtriage/recon.go` (new): the map, the diff and the widening rule, deterministic. It reuses F58a's tree listing. It imports no network, model, `teb` or `climodel` package.
  4. `internal/ghtriage/recon_attempt.go` (new; mirrors `planreview_attempt.go`): Task, Attempt, lease, fenced store, assessment.
  5. `internal/ghtriage/planner.go` (route `large` to recon) and `internal/ghtriage/planning.go` (the gate change from the note).
  6. `cmd/summa42-box/ghrecon.go` (new `run-gh-recon`, name proposed) and a recon stage in `cmd/summa42-box/ghpipeline.go` before `plan` (R3).
  7. `cmd/summa42/` (the grant command) and `internal/casereport/report.go` (the diff, the grant and the refused reads).
  8. README and `current_state.md`: one sentence on what recon does and does not do.
  - R8: if the diff grows past it, split into two PRs: first the recon Attempt with refused outside reads, then the grant. Until the grant merges, every outside read is refused.
- Decisions, settled:
  - No network: the Owner's instruction of 2026-12-17. A model call is a network call to the provider, so F58b has no model call either. Git in `repoworkspace` cannot fetch (`protocol.allow=never`), and a test proves the rest.
  - Report as a diff against the manifest, with every widening flagged: the Owner's instruction; R6.
  - Recon never widens anything by itself: R6, and the parent's scope point 3 (#230).
  - Reading outside `allowed_prefixes` is off by default, with a per-case, audited Owner exception: the Owner's instruction; R6 (anything that lets a Task do more needs the Owner).
  - Nothing from the repository is executed: R12, and the validation design (repository code runs only as `summa42-validate`, never as the Box user; README, validation section).
  - A partial view holds and is never planned on: §2 rule 4 (and the parent's recommendation 5).
  - The report reaches the planner only as bounded evidence: R12.
- Open, for the Owner:
  - OD-1: confirm that tree metadata (a) and the lockfile module set (c) do not count as "reading outside `allowed_prefixes`". They expose names and sizes, not content, and (c) is the read the registry proxy already does. If the Owner says they do count, recon lists metadata only under the manifest scope and the dependency part of the diff needs a grant.
  - OD-2: whether a model-assisted recon (provider route only) is wanted later. It is not part of F58b; it would be a new card under R6, after F58b's data.
- Risks and safeguards:
  - Recon output steers the planner: it is projected only as a bounded summary of Box-computed facts, never as instructions. The issue text inside it stays untrusted input.
  - A grant leaks beyond its case: the binding fields are checked when the Attempt starts, the grant is used up, and the tests cover each binding.
  - A widening is hidden as a narrowing: the widening rule is a closed list that fails closed on an unknown field, and the diff is shown in full.
  - Recon traffic raises a containment signal (F21 B1): there is no traffic, and a test proves zero proxy requests and zero signals.
- Test first:
  - `TestReconNeverWidensManifestOrAllowlist`: after recon, the active manifest hash, the registry allowlist and the grants are byte-identical; the widening appears only in the report.
  - `TestReconDiffFlagsEveryWidening`: one case per item of the widening rule is `widening: true`; each removal or lowering is `false`; an unknown field is `true`.
  - `TestReconWideningHoldsForOwner`: the case is held with `recon-widening` and no planning model call is made.
  - `TestReconCapExceededHoldsForOwner`: `complete: false`, the case is held, and the planner is never called.
  - `TestReconReadsNothingOutsideScopeWithoutGrant`: a marker in a file outside `allowed_prefixes` appears nowhere in the report, and the read is listed as refused.
  - `TestReconGrantBoundToCaseRevisionCommitAndPrefix`: a grant for case A does not work for case B, another revision, another commit, another prefix, a second Attempt, after expiry, or with a bad signature.
  - `TestReconTrafficRaisesNoRogueSignal`: with `HTTPS_PROXY` set to a closed port, recon completes; zero proxy requests, zero containment signals; `go/parser` finds no network, model or `teb` import in `recon.go`.
  - `TestReconExecutesNoRepositoryCode`: a `Makefile` and a test that would create a marker file when run leave no marker.
  - `TestReconReportNotStoredAfterLeaseLoss`
  - `TestReconSummaryReachesPlannerAsBoundedEvidence`
  - `TestRunGHReconThroughCmd`: through `cmd/summa42-box`, a `large` case goes to recon, then to planning or to a hold.
- Done when: the decision note is in the PR and the Owner has answered OD-1; the tests pass; verification passes; grep finds no network, model or process-start call in `recon.go` and `recon_attempt.go`; a widening can reach the manifest only through `summa42 project apply`; README and `current_state.md` match.

**F58c `O`, `OWNER`, deferred: a proposed `sub_tasks` split for large work.**
- After: F25, F54, spec §7 item 2, live fan-out; also F58b (added: the split is built from its report) and F51 (merged in #225; a plan's sub-tasks must already pass the manifest scope check).
  - Live fan-out means all of: F25, F54, F28 and F61 (added 2026-12-21) merged; the `O` part of F26 (chunked review) merged, because a fan-out candidate above the review limits dies at code review (C6.md:41); and the README "What runs today" row for fan-out says it runs, backed by an end-to-end test through `cmd/summa42-box` (R7).
  - Spec §7 item 2 means the decision to turn on `sub_tasks` in the planner prompt is made and recorded in the spec. This card does not make that decision.
- Wave: 10. Status `deferred`: do not open a branch or a PR. A model that picks it stops under S1 to S3.
- Findings: F58 (parent).
- Scope, once the conditions hold: the Box proposes how a large case is split into sub-tasks, the Owner approves or rejects the split, and the planner's `sub_tasks` must match an approved split.
- What it proposes: for a case with a complete recon report and no open widening (or a manifest the Owner signed after one), at most 8 sub-tasks (`plan.go:134`). Each has the `PlanSubTask` fields (`plan.go:55`): an objective, a `done_when`, and `allowed_paths` or `allowed_prefixes`.
  - Each sub-task's area is one module or top-level directory from the recon map that the issue's named paths touch.
  - Areas are pairwise disjoint (spec §4.1.4: overlapping child edits fail closed).
  - Each area is a subset of `OwnerScope` (F02, spec §7 item 1) under the manifest as signed.
  - Validation commands per area come from the manifest only.
  - When two areas cannot be shown independent from the map, they are merged into one sub-task: fewer, larger sub-tasks rather than a guess.
- Based on: the recon report (map and diff), F58a's estimate, the signed manifest, and `max_parallel_sandboxes`, which bounds how many run at once, not how many there are.
- Who approves: the Owner, per case, with an Owner signature bound to the case, revision, pinned commit and the split's hash. A delegation (M5) cannot approve a split. Nothing approves it automatically.
- Limits of automation: the Box computes the proposal and never approves it; it changes no manifest; fan-out never starts without an approved split; a plan whose `sub_tasks` differ from the approved split in any scope is refused at planning, before plan review (the F51 pattern); children never see each other (R12).
- Non-goals: turning on `sub_tasks` in the planner prompt (spec §7 item 2); cross-host fan-out (spec §5); any change to `OwnerScope` (F02) or to fan-out execution (F25, F54); automatic approval.
- Steps, only after the conditions hold:
  1. Decision note (Opus, with the §7 item 2 decision in hand): whether the proposal stays deterministic, as above, or starts from the planner's own `sub_tasks` and is checked against the map; and the approval record (recommended: the same Owner-signed record F58b uses for its grant).
  2. The tests below, then the build in `internal/ghtriage` (proposal and check), `cmd/summa42` (approval command) and `cmd/summa42-box` (the pipeline step), within R8.
- Decisions, settled: the Owner approves the split (the parent's recommendation 3, R6); sub-task scope is a subset of `OwnerScope` (F02, spec §7 item 2); this card waits for live fan-out and spec §7 item 2 (the Owner's instruction of 2026-12-17).
- Open, for the Owner, when the card is taken up: whether the proposal is deterministic or planner-made (step 1).
- Risks and safeguards: a split that is wrong but approved only spends budget inside the approved scope, because every child is still bound by `OwnerScope` and the fan-out pre-check. Overlapping areas fail closed. The split never widens the manifest.
- Test first (named now, written when the card starts):
  - `TestUnapprovedSubTaskSplitRefused`
  - `TestSplitProposalAreasAreDisjointSubsetsOfOwnerScope`
  - `TestPlanSubTasksMustMatchApprovedSplit`
  - `TestSplitApprovalBoundToCaseRevisionAndCommit`
  - `TestDelegationCannotApproveSplit`
- Done when: all After conditions hold and are cited in the PR; the decision note is approved by the Owner; the tests pass through `cmd/`; no fan-out starts without an approved split.

### Wave 11: from the 2026-12-30 review

**F62 `S`: manifest mode supplies the base commit.**
- Findings: `handover/F27.md` decision 8; 2026-12-30 review, finding 1.
- Problem: `buildManifestArgs` (`cmd/summa42-box/project_manifest.go:177`) emits no `--source-sha`, so the plan stage of `run-gh-pipeline --project` and `serve` refuses with "explicit repository, full commit and context selection required".
- Files: `cmd/summa42-box/project_manifest.go` (and `serve.go` only if the pass does not go through it), README, `docs/superpowers/specs/current_state.md`.
- Test first:
  - `TestManifestPlanStageParses`: an applied manifest over a real repository; the plan stage's own arguments pass `parseGHPlanFlags`, and the commit is the tip of `base_branch`.
  - `TestManifestBaseCommitResolvedPerPass`: after a new commit on `base_branch` the next pass uses it.
  - `TestManifestMissingBaseBranchFailsOnlyThatProject`
- Change: resolve `refs/heads/<base_branch>^{commit}` in the repository's `local_path`, once per pass, and emit `--source-sha`. No fetch and no fallback to `HEAD`. A missing branch or an unreadable clone fails that Project's pass, not the others.
- Watch for: `run-gh-pipeline --project --interval` expands the manifest once at start (`parsePipelineFlags`), so resolving there would pin a commit for the life of the process. Keeping the clone's `base_branch` up to date stays the Owner's job; say so in README.
- Done when: the tests pass, `TestPipelineFlagsAndManifestAreEquivalent` also compares the stage arguments, and README says what manifest mode does.

**F63 `S+`: an agentic repair receives the reviewer's reasons.**
- After: none. Before `sub_tasks` are turned on.
- Findings: 2026-12-30 review, finding 2.
- Problem: `runAgenticAttempt` mounts only the accepted plan (`internal/ghtriage/agentic_implement.go:215-235`). `ImplementationInput.PriorReviews` reaches only the JSON stage, so an agentic Attempt after REVISE starts blind.
- Files: `internal/ghtriage/agentic_implement.go`, `internal/ghtriage/agentic_fanout.go`.
- Test first:
  - `TestAgenticRepairReceivesPriorReviews`: through `Implementer.Prepare`, a REVISE with two chunk reasons; the mounted file holds both in full.
  - `TestAgenticFirstAttemptPlanFileUnchanged`: without prior reviews the mounted bytes are the canonical plan, as today.
- Change: when `PriorReviews` is not empty, write one JSON document `{"plan": <canonical plan>, "note": PriorReviewsNote, "prior_reviews": [...]}` to the existing read-only plan mount. No new mount, no new environment variable and no writable path. Fan-out children get the same document.
- R12: the reasons are evidence the Box stored and chose to project, marked untrusted by the existing `PriorReviewsNote`. Stop (S8) if anything else from the review would have to go in.

**F64 `S`: the shadow estimate says when the manifest scope was not used.**
- Findings: 2026-12-30 review, finding 4.
- Problem: `loadManifestScopes` (`cmd/summa42-box/main.go:2084`) skips `agentic: off` Projects, so their estimates look like "no manifest": every path in scope and registry mode `none`.
- Files: `cmd/summa42-box/main.go`, `internal/ghtriage/{planner,estimate}.go`.
- Test first: `TestEstimateUsesManifestScopeWhenAgenticOff`.
- Change: give the estimator the manifest scope of an `agentic: off` Project without changing what the planner, plan review or implement receive (S8: those keep today's rule). Raise `EstimatorVersion`, so old and new records are not mixed.

### L findings

The L findings in C1.md to C8.md are not cards. After Waves 1 to 9 (they do not wait for Wave 10), give one session per cluster with the instruction:
"Fix the L findings of C<n>.md that touch only one file each. One commit per finding, with a test where the finding names one. Skip any that need a design decision and list them."
Tier `S`.

## 4. Status

Checked against `git log` and the merged pull requests on 2026-12-30, `main` @ `923215c`. There is no card F17.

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
| F11 | S | done (#215) |
| F12 | O→S+, OWNER | done (#222) |
| F13 | S | done (#213) |
| F14 | S | done (#219) |
| F15 | S | done (#220) |
| F16 | S | done (#221) |
| F18 | S | done (#223) |
| F19 | S | done (#224) |
| F20 | S | done (#226) |
| F21 | S+ | done (#229) |
| F22 | S | done (#227) |
| F23 | S | done (#228) |
| F24 | parent | split into F24a, F24b (2026-12-20), both done; decision in `handover/F24.md` |
| F24a | S+ | done (#239) |
| F24b | S+ | done (#240) |
| F25 | S | done (#235) |
| F26 | S / O | done (`S` #244, note #245, F26-O1 #247, F26-O2 #248) |
| F27 | O→S+ | done (note #245, #246); in manifest mode only after F62 |
| F28 | S | done (#243) |
| F29 | S | todo |
| F30 | S | todo |
| F31 | S | todo |
| F32 | S+ | todo (after F35) |
| F33 | S | todo |
| F34 | S, OWNER | todo |
| F35 | S, OWNER | todo |
| F36 | S | todo |
| F37 | S | todo |
| F38 | S, OWNER | todo |
| F39 | S | todo |
| F40 | S | todo |
| F41 | OWNER | todo |
| F42 | OWNER | todo |
| F43 | S+ | todo |
| F44 | O→S+ | todo |
| F45 | S | todo (after F56) |
| F46 | S | todo |
| F47 | S | todo |
| F48 | S | done (#198) |
| F49 | S | done (#201) |
| F50 | O→S+ | todo (after F30); note in `handover/F50.md` |
| F51 | S+ | done (#225) |
| F52 | S | done (#236) |
| F53 | OWNER | done (#217) |
| F54 | S | done (#232) |
| F55 | S | done (#242) |
| F56 | S | todo |
| F57 | OWNER | done (#218) |
| F58 | parent | split into F58a, F58b, F58c (2026-12-17); text kept as history (#230) |
| F58a | S+ (Part 1) / O→S+, OWNER (Part 2) | Part 1 done (#250), shadow; Part 2 todo, needs shadow data (F62 first) |
| F58b | O→S+, OWNER | todo |
| F58c | O, OWNER | deferred |
| F59 | S | in review (#251) |
| F60 | S+ | todo |
| F61 | O→S+ | todo |
| F62 | S | todo |
| F63 | S+ | todo |
| F64 | S | todo |

Status `split` marks a parent card whose work moved to its child cards. Status `deferred` marks a card that is planned
but must not be started until the conditions in its `After:` line hold (F58c).

Recommended start for cheap models: F62, F30, F64, F39, F56 (no design needed).
Opus time is best spent on the decision notes of F44 and F61, the F58a calibration note and the F58b
decision note, and on reviewing the `S+` diffs.
