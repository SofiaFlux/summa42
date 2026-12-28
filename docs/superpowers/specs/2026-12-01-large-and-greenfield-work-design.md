# M1A-T5 Design Spec: Large Changes, Greenfield Repositories, and Parallel Child Tasks

**Status:** Approved by Owner on 2026-12-07, with the amendments in §7 (`M1A-T5` `DESIGN`)
**Depends:** `M1A-T1` (approved), `M1A-T3` (merged), `M1A-T4` (merged), `M1A-T7` (merged), `M1A-T8` (merged)

## 1. Problem Statement and Goal

`M1A-T3` introduced OCI-sandboxed agentic execution that collects candidate work via offline Step-2 bundles (`internal/teb/bundle_export.go`, `internal/repoworkspace/bundle_collect.go`), builds a single Box-authored candidate commit, and hands it to host validation and review. Today, three deliberate ceilings remain:

1. **64-file / 256 KiB cap on review and publication:** `repoworkspace/export.go` (`Export.Validate`, lines 71 & 96) enforces `len(e.Files) <= 64` and `256 KiB`, `repoworkspace/review.go` (`ReviewCandidate`, lines 27 & 67) enforces `len(c.ChangedPaths) <= 64` and `MaxReviewBytes = 512 KiB`, and `internal/ghtriage/agentic_implement.go` holds any collected candidate where `collected.Oversized` is true until `M1A-T5`. Multi-package features and greenfield applications routinely exceed 64 files.
2. **Greenfield workflow formalization:** `project.SandboxSpec.Greenfield` (`internal/project/manifest.go`) and `repoworkspace.CollectBundleOptions.Greenfield` exist for collection, but publication, planning/grounding context (`repoworkspace.Capture`), and empty initial repository creation do not yet have a complete end-to-end greenfield contract where only R5 and manifest `pipeline_paths` are blocked.
3. **Single-host parallel child-Task fan-out:** A parent implementation plan must be able to decompose work into independent child Tasks (`execution.Service.CreateChildTask` in `internal/execution/service.go`) running concurrently in isolated OCI sandboxes on one host without widening authority or creating any inter-agent channel (Rule R12).

This spec splits implementation cleanly into **three independent BUILD cards** (`M1A-T5-a`, `M1A-T5-b`, `M1A-T5-c`), each with small diffs (Rule R8), a live caller in `cmd/summa42-box` / `cmd/summa42` (Rule R3), and its own tests.

---

## 2. Build Card 1 (`M1A-T5-a`): Trusted Git Push Publication Beyond 64 Files

### 2.1 Why per-file API publication stops at 64 files

`internal/ghpublish/providers.go` creates remote branches by calling GitHub's Git Data API per file (`repoworkspace.Export`). Above ~64 files or ~256 KiB, per-blob API requests hit rate limits, multi-round-trip partial failures, and quadratic payload growth.

### 2.2 Design

- **Publication mode selection in `internal/ghpublish` & `operations`:**
  - Keep existing `repoworkspace.Export` API path for small candidates (`<= 64` files and `<= 256 KiB`) or when explicitly configured.
  - Add a new `ghpublish.PushIntent` descriptor (`github.candidate.push.v1`) carrying `{Repository, BaseBranch, HeadBranch, BaseSHA, CandidateSHA, BundleSHA256, ChangedPathCount, TotalDiffBytes}` registered through `operations` under the same create-only branch naming rule (`^summa42/issue-[1-9][0-9]*-[0-9a-f]{16}$`).
- **Trusted Box-only Git push (`git push`):**
  - Executed strictly inside `internal/repoworkspace` / `internal/ghpublish` (never inside agent sandboxes; agent containers remain `--network=none` with no remotes).
  - Creates a signed/ephemeral `ASKPASS` helper owned exclusively by the Box publisher for the single `git push <url> <CandidateSHA>:refs/heads/<HeadBranch>` invocation using short-lived GitHub App installation credentials from `CredentialSource.Token(ctx)`.
  - Uses `--no-verify`, `core.hooksPath=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_TERMINAL_PROMPT=0`, and non-force ref creation (`--force-with-lease=""` / verifying target ref does not already exist) to preserve **create-only** idempotency and never overwrite existing branches.
  - Note (Protected Paths & `processStartAllowlist`): Because `internal/repoworkspace` is already in `processStartAllowlist`, running `git push` through a helper in `internal/repoworkspace` requires zero `architecture_test.go` allowlist widening.
- **Replacing the hardcoded 64-file cap with manifest + budget bounds:**
  - Remove the `collected.Oversized` hold in `internal/ghtriage/agentic_implement.go` once Git-push publication is enabled for the Project.
  - Replace hardcoded `64` / `256 KiB` with Project manifest limits (`max_changed_paths`, `max_diff_bytes` defaulting cleanly when unset) + bundle safety bounds (`MaxBundleSize`, `MaxObjects`, `MaxBlobBytes` in `repoworkspace.CollectBundleOptions`).
  - **Code review projection (`internal/repoworkspace/review.go` & `internal/ghtriage/codereview.go`):** For candidates exceeding `64` paths or `512 KiB`, keep immutable hash-verified manifest summaries (`CandidateSHA`, `TreeSHA`, `DiffHash`, path/size inventory) plus bounded file batches or prioritized review chunks so reviewer models never receive truncated arbitrary diffs and never lose complete-content guarantees on reviewed chunks.

### 2.3 Required Tests (`M1A-T5-a`)

- `TestGitPushPublicationBeyond64Files`: publishes a Box-built 80-file candidate cleanly via `ghpublish` against a bare local/HTTP Git smart-HTTP test server with zero GitHub Data API blob calls, asserting create-only semantics and exact `CandidateSHA` match on remote ref.
- `TestGitPushRefusesForceOverwriteAndCredentialsStayOutOfRepo`: verifies existing branch triggers safe error without overwrite and no token leaks into `.git/config` or remotes.

---

## 3. Build Card 2 (`M1A-T5-b`): Greenfield Repositories

### 3.1 Definition and Manifest Contract

A Repository in `project.json` may declare `"sandbox": {"greenfield": true}` along with `"pipeline_paths"` and `"allow_executable_edits"`.
Greenfield mode supports:
- Empty / scaffold-only repos (single initial `BaseSHA` commit with `README.md` or empty tree / initial scaffold) where the agent must freely create new directory trees, packages, tests, build files, and documentation without pre-enumerating every future filename in `allowed_paths` or `ContextFiles`.

### 3.2 Constraints and Non-Bypassable Boundaries

Relaxing `allowed_paths` inside a greenfield checkout **must never** weaken R5, R7, or R12:
1. **Protected pipeline paths still rejected unconditionally:** `repoworkspace.CollectBundleCandidate` already invokes `IsProtectedPipelinePath(p, opts.ExtraPipelinePaths)` BEFORE `pathPermitted(p, opts)` (`internal/repoworkspace/bundle_collect.go:324-338`), regardless of `opts.Greenfield == true`. This must remain invariant across both `CollectBundleCandidate` and `ghpublish` / `scripts/check_protected_paths.py`.
2. **All repository control & hygiene checks remain enforced:** `.gitmodules`, `.gitattributes`, symlinks (`120000`), gitlinks (`160000`), case-colliding filenames, binary/non-UTF-8 blobs, `CheckTreeHygiene` invisible/bidi runes, and `M1A-T7` new-dependency gate still run identically on greenfield candidates.
3. **Manifest & Planner grounding for empty/minimal trees:** Allow `repoworkspace.Capture` and grounded planning (`internal/ghtriage/planner.go`) to pin a single marker file (e.g., `README.md` or `.gitkeep`) or synthetic empty snapshot only for `Greenfield: true` repositories while rejecting missing `BaseSHA` or unpinned commits.

### 3.3 Required Tests (`M1A-T5-b`)

- `TestProtectedPipelineFilesRejectedInGreenfieldProject`: real end-to-end test via `CollectBundleCandidate` + `Implementer.Prepare` in a greenfield repo showing `.github/workflows/ci.yml`, `.gitlab-ci.yml`, `Jenkinsfile`, and manifest-declared `pipeline_paths` are rejected while arbitrary `cmd/app/main.go`, `internal/foo/bar_test.go`, and nested new packages succeed.
- `TestGreenfieldEndToEndPublishesWithoutAllowedPaths`: real greenfield multi-file candidate created, validated, reviewed, and published through the Box pipeline.

---

## 4. Build Card 3 (`M1A-T5-c`): Plan Fan-Out into Parallel Child Tasks

### 4.1 Execution Model (Single-Host)

An accepted Plan may declare ordered or independent sub-tasks (`SubTasks []SubTaskSpec`, each with disjoint or explicitly owned `AllowedPaths`/`AllowedPrefixes`, objective, and acceptance checks) that execute in parallel on the single host:

1. **Parent-Child Task Materialization:** Box materializes child `domain.Task` records via `execution.Service.CreateChildTask(ctx, parentTask.ID, req)` (`internal/execution/service.go:122`), which atomically guarantees every child inherits a subset of parent capabilities, enforcement level, and resource envelope (Rule R6: authority only narrows).
2. **Per-Child Isolated Sandbox & Proxy:** Each runnable child Task gets its own Attempt, workspace directory (`<root>/<childAttemptID>`), Unix-socket `AgenticProxy`, `--network=none` container, active kill watcher registered in shared `teb.WatcherRegistry` (`internal/teb/sandbox_watcher.go`), and periodic offline checkpoints (`M1A-T4`).
3. **Concurrent Bounds & Freeze Propagation:**
   - Bound concurrency per Project via manifest `max_parallel_sandboxes` (defaulting to `2`, bounded by host CPU/memory headroom and envelope balance).
   - Because child containers register their unique `attemptID` in `WatcherRegistry`, periodic orphan sweeping (`ReapOrphanSandboxes`) never kills live sibling containers, while break-glass `FROZEN` or parent cancellation kills **all** active child watchers within the `<= 5s` bound.
4. **No Agent-to-Agent Channel (Rule R12):**
   - Child sandboxes never share writable `/workspace`, `/tmp`, proxy sockets, or IPC namespaces.
   - Only when all child Tasks reach verified Box-built `Candidate` commits (`WorkRepoDir`) does the **Box** merge/apply disjoint child trees onto `BaseSHA` cleanly (rejecting overlapping file edits unless explicitly serialized by dependency order), run final combined host validation (`summa42-validate`), and emit the unified parent candidate for review and publication.

### 4.2 Required Tests (`M1A-T5-c`)

- `TestPlanFanOutRunsParallelSandboxes`: runs two child Tasks concurrently in separate OCI sandboxes (verified via overlapping execution timestamps and distinct `WatcherRegistry` attempt IDs), merges their verified Box bundles into one combined parent candidate, and passes combined validation without any shared directory or inter-agent channel.
- `TestParentFreezeKillsAllChildSandboxes`: triggers break-glass / parent context cancellation while two child sandboxes are active and verifies both containers are killed within the `<= 5s` bound with zero post-kill export.
- `TestOverlappingChildEditsFailClosed`: rejects conflicting modifications to the same path from concurrent unsequenced child Tasks rather than silently overwriting.

---

## 5. Non-Goals

- Cross-host / distributed worker scheduling (explicitly deferred until single-host fan-out is proven).
- Allowing any model container to hold remote Git push tokens (push credentials remain strictly inside Box publisher processes).
- Allowing greenfield projects to modify `.github/workflows/` or other R5 protected pipeline files without Owner review.

## 6. Exit Criteria for Spec Approval

Owner approval of this spec (`M1A-T5` `DESIGN`) authorizes opening and implementing the three follow-on `BUILD` cards (`M1A-T5-a`, `M1A-T5-b`, `M1A-T5-c`) in strict `Depends` order after `M1A-T3`, `M1A-T4`, `M1A-T7`, and `M1A-T8`.

## 7. Owner approval and amendments (2026-12-07)

The Owner approved this spec after the BUILD cards had merged (review C6, `docs/superpowers/review/C6.md`). The approval
carries these amendments. Where they conflict with the sections above, the amendments win.

1. **One scope (fix card F02).** Collection, replay and fan-out use one scope:
   (accepted plan `AllowedPaths`) ∩ (manifest `allowed_paths` ∪ `allowed_prefixes`), minus pipeline paths. An empty
   scope refuses. Greenfield replaces only the manifest part, and only for a repository the signed manifest marks greenfield.
2. **Sub-tasks.** Until F02 is merged, production refuses a plan that carries `sub_tasks` (fix card F49). After F02,
   sub-task paths must be a subset of the scope in item 1. Turning sub-tasks on in the planner prompt is a separate decision.
   Status 2026-12-21: F02 is merged (#207) and the F49 refusal is removed; the planner prompt still does not ask for sub-tasks.
3. **Limits (fix card F26).** Implement and review share one default for path and byte limits. The chunked review
   projection of §2.2 exists (F26-O2): a signed manifest may raise `max_diff_bytes` to at most 2 MiB, and a candidate
   above 512 KiB of review bytes is reviewed in whole-file chunks plus one integration call. Manifest validation
   refuses limits above 64 paths or 2 MiB.
4. **Greenfield (fix card F27).** Full greenfield grounding (§3.1 empty or scaffold-only repositories, §3.2.3 `Capture`
   and planner pinning) is required and is built as card F27.
5. **Registry and fetch budget (fix card F21).** Registry and mediated-fetch requests are not charged to the model
   envelope. They have their own per-Attempt request and byte caps.
