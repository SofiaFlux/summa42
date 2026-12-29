# ADO Delivery Design Specification (`M2A-T1`)

**Card:** `M2A-T1` (`DESIGN`) — [development plan](../plans/2026-11-11-development-plan.md#m2a-azure-devops-delivery)
**Date:** 2026-12-03
**Status:** Approved by the Owner on 2026-12-22, decisions 1–9 in §13 accepted
as recommended (option 1: clean docs-only PR replacing draft #195).
Re-verified against `main` at `3863ef8` on 2026-12-28; implementation
(`M2A-T2`..`M2A-T4`) has not started.
**Depends:** `M2-T6` (merged), `M1A-T3` (merged), `M1A-T5` (merged), `M1A-T7` (merged)
**Vision & Plan Alignment:** [Vision](../../VISION.md) (Articles 4, 5, 9, 15, 22, 27), plan section 4.1 (M2A follows M2)

---

## 1. Purpose and Scope

Part of the product's code lives in Azure DevOps. Summa42 already reads ADO
pull requests and publishes two ADO effects (PR comment, approval vote), but it
cannot take a work item to a reviewed, CI-observed draft pull request. This
specification defines that path. It reuses the stages the GitHub pipeline
already uses (`internal/ghtriage`); only the source (work item instead of
issue), the effects (branch + draft PR instead of GitHub refs), and the build
signal (Azure Pipelines instead of GitHub checks) differ.

In scope:

- ADO work item → one board card and one workflow case, with a revision rule.
- Checkout of an ADO Git repository pinned to one full commit SHA.
- Publication as two protected operations in `internal/adoeffects`:
  `ado.repo.publish` (branch) and `ado.pr.create` (draft PR), both with
  `LookupOutcome` reconciliation.
- Read-only Azure Pipelines observation bound to the exact candidate SHA.
- The existing `ado.pr.comment` / `ado.pr.approve` reviewer path, unchanged.
- Credential isolation and private-repository model policy.

Out of scope: merge or auto-complete, pipeline queueing/retry (`pipelines_write`),
automatic repair after a failed build (observation only; the driver decides),
WIQL/saved-query discovery, and any ADO write beyond the two publication effects.

---

## 2. Current State (verified on `main` at `3863ef8`, 2026-12-28)

| Capability | State |
|---|---|
| ADO read provider | `internal/adomcp/provider.go` advertises `ado.work_item.read`, `ado.pr.{list,get,org_active,threads,file}`, `ado.build.status`; read-only enforcement is per capability/action/parameter. The parameter allowlists are narrow today (`ado.work_item.read` forwards only `action/project/id/ids/type`; `ado.pr.list` only `action/project/repositoryId/continuationToken`; `ado.build.status` only `action/project/buildId`), so intake, lookup and CI need documented read parameters added — no new write action. |
| ADO effects | `internal/adoeffects/effects.go` has `CommentProvider` (`ado.pr.comment`, LOW) and `VoteProvider` (`ado.pr.approve`, MEDIUM), both with read-back `LookupOutcome`. |
| ADO intake | None. `ado.work_item.read` has no production caller; `FakeADOConnector` is non-test code (`internal/board/connectors.go`) consumed only by tests. |
| ADO branch/PR write | Manifest ceilings declare `ado.repo.publish` / `ado.pr.create` MEDIUM (`internal/project/manifest.go`), but no intents, providers, slots or approval binding exist. |
| Pinned checkout | `internal/repoworkspace` captures a commit from an absolute local path; no ADO remote fetch. |
| Build observation | `internal/adoreview/assess.go` reads one build by id during PR assessment. It is review-bound, not candidate-SHA-bound, and cannot be a standalone observer. |
| Stage coupling | `internal/ghtriage` filters on `SourceGitHub`, parses object ids with `ghissue.ParseObjectID`, and hardcodes `ghissue.SnapshotKind` in the executor and reviewer. |

The MCP tool names and parameters below were read from
`@azure-devops/mcp` `docs/TOOLSET.md` and `src/tools/{repositories,pipelines,work-items}.ts`.

---

## 3. Approaches Considered

1. **Reuse the GitHub stages through a narrow source profile (selected).**
   Inject a `SourceProfile` (source name, snapshot evidence kind, object-id
   parser, prompt noun) into `ghtriage.Driver`, `Executor`, `Reviewer` and the
   publication orchestration; add ADO implementations. One stage
   implementation, two sources.
2. **A parallel `adodelivery` pipeline duplicating the stages.** Rejected: two
   triage/plan/review implementations drift, and every later stage fix would
   need repeating.
3. **Map ADO work items onto source `"github"` to avoid the seam.** Rejected:
   it lies in the case row, evidence and board, and would let GitHub commands
   act on ADO cases.
4. **Publish branches with MCP `repo_create_branch`.** Rejected: the tool only
   points a ref at a commit that already exists on the server. It cannot publish
   the exact locally built candidate commit; `repo_file_write` mints new commits
   and breaks SHA identity.
5. **Publish branches with a trusted Box-side `git push` (selected).** The
   candidate commit is already constructed and verified locally; pushing it
   preserves its SHA, exactly like the existing `ghpublish` Git-push path.
6. **Discover work items with WIQL.** Deferred: `wit_query` is not in
   `ado.work_item.read` today. Iteration-scoped discovery uses the existing
   capability; WIQL needs its own card because it broadens the read surface.
7. **Checkout by reconstructing files with `repo_file`.** Rejected: it cannot
   reproduce trees, modes or commit identity.

---

## 4. Identity, Intake and Revision (`M2A-T2`)

### 4.1 Manifest contract

`RepositorySpec` already carries `host=ado`, `organization`, `ado_project`,
`repository`, `reviewer_id`, `local_path`, `base_branch`, `data_class` and
`intake`. Add two optional blocks (strict decoding stays compatible):

```json
{
  "host": "ado",
  "organization": "RB-Group",
  "ado_project": "Payments",
  "repository": "shop",
  "data_class": "private",
  "local_path": "/srv/summa42/mirrors/shop",
  "intake": {
    "maintainers": ["owner@example.com"],
    "ado": {
      "iteration_id": "00000000-0000-0000-0000-000000000000",
      "team": "Payments",
      "work_item_types": ["User Story", "Bug"],
      "ready_states": ["Active"],
      "trigger_tag": "summa42",
      "hold_tags": ["summa42-hold"],
      "bot_identity": "summa42@example.com"
    }
  },
  "builds": {
    "required": [{"definition_id": 42, "name": "shop-ci"}]
  }
}
```

Rules validated in `internal/project/manifest.go`:

- `intake.ado` is required when `host=ado` and `intake.maintainers` is
  non-empty; all fields except `team`/`bot_identity` are required.
- At most one repository per `(organization, ado_project)` may enable ADO
  intake. A work item belongs to a project, not a repository; two intake
  repositories would race for the same item. Manifest validation fails closed.
- `builds.required[].definition_id` is positive and unique per repository.
- `sandbox.publish_mode` stays `api|git_push|auto`; ADO supports only
  `git_push`/`auto` and rejects `api` for `host=ado` (there is no per-file API
  publication with SHA identity).

### 4.2 Discovery

`internal/adoissue` (new) implements the board `Connector` plus an observer,
mirroring `internal/ghissue`. `internal/adomcp` extends the existing
`ado.work_item.read` parameter allowlist with the documented read parameters it
forwards (`iterationId`, `team`, `ids`, `fields`, `format`,
`continuationToken`); the capability and its allowed actions stay unchanged, and
no write action is added.

1. `ado.work_item.read` action `list_for_iteration` with `project`,
   `iteration_id`, `team` returns work item references for the configured
   iteration.
2. For every reference, `get_batch` (bounded batches of 50) fetches the fields
   `System.Id`, `System.Rev`, `System.WorkItemType`, `System.Title`,
   `System.Description`, `System.State`, `System.Tags`, `System.CreatedBy`,
   `System.ChangedBy`, `System.AssignedTo`.
3. `list_comments` and `list_revisions` are read only when the item passes the
   cheap filters, not for every item in the iteration.

Eligibility (all must hold):

- `System.WorkItemType ∈ work_item_types`.
- `System.State ∈ ready_states`.
- `System.Tags` contains `trigger_tag` and no `hold_tags` entry (tags are
  case-insensitive comma-separated values in ADO).
- `System.AssignedTo` is empty or equals `bot_identity`; an item assigned to a
  human is skipped, matching GitHub's `already-assigned` rule.
- The item is author-trusted (see 4.3).

Each eligible item becomes one `board.Item` and one `workflowcase.Observation`:

- `Source = "ado"` (normalizing the fake connector's `"azure_devops"`; M2A-T2
  deletes `FakeADOConnector` and updates its two tests).
- `SourceID = "<organization>/<ado_project>#<workItemID>"`.
- `ObjectID = "ado:<organization>/<ado_project>#<workItemID>"` (the existing
  `adoreview` source is also `"ado"`; one spelling for the source).
- `RevisionID` from 4.3.
- Card creation/reuse goes through `board.Service.SyncItem`; the case through
  `workflowcase.Service.EnsureAndMaterialize`, exactly like `ghissue.ObserveOnce`.
- The canonical snapshot is stored as evidence kind `ado.workitem.snapshot`
  (new constant), hash-bound and immutable. It carries the raw ADO fields
  (including the HTML `System.Description`), the work item URL, the project and
  the iteration; the model receives it as untrusted data.

Exclusion reasons are explicit and counted: `unparseable-work-item`,
`not-ready`, `not-maintainer`, `already-assigned`, `held-by-tag`,
`case-not-active`, `ensure-failed`.

### 4.3 Revision rule

ADO comments do not create work item revisions; field edits do (`System.Rev`).
The revision is a compound of the latest maintainer-authored field revision and
the latest maintainer comment:

```text
RevisionID = "rev-<n>@<commentTime>"      (commentTime = RFC3339Nano, or "never")
```

- `n` is the observed `System.Rev` only when the current revision's
  `System.ChangedBy` (or, for a new item, `System.CreatedBy` when equal to
  `ChangedBy`) is a configured maintainer email. A non-maintainer edit moves
  `System.Rev` but not `n`.
- `commentTime` is the latest `createdDate` of a work item comment whose author
  `uniqueName` is a configured maintainer. A non-maintainer comment changes
  neither component.
- `list_comments` is paginated with `continuationToken` until exhausted (bound:
  20 pages of 50). If the bound is hit, the item is `unparseable-work-item`
  rather than guessed.
- `list_revisions` is intentionally not used to reconstruct historical authors:
  the MCP server strips `uniqueName` from revision identity objects. The rule
  above only needs the current revision, which `get_batch` returns with
  `"Name <email>"` identities. This is conservative: an item last edited by a
  non-maintainer waits for the next maintainer edit or comment.

`TestNonMaintainerCommentDoesNotMoveRevision` and
`TestNonMaintainerEditDoesNotMoveRevision` are the binding tests.

---

## 5. Pinned Checkout (`M2A-T2` / `M2A-T3`)

`local_path` is the Box-owned mirror/work directory for `host=ado`. It is never
trusted if the Box did not create it.

New `internal/repoworkspace.FetchPinned(ctx, RemoteFetchOptions)`:

```go
type RemoteFetchOptions struct {
    RemoteURL     string // https://dev.azure.com/<org>/<project>/_git/<repo>
    BaseBranch    string
    BaseSHA       string // full 40-hex
    Destination   string // absolute, absent or Box-owned
    Token         string
    Timeout       time.Duration
}
```

- Credentials come from the repository `credential_file` (owner-only) through
  the existing `CredentialSource`, and reach git only through an ephemeral
  `GIT_ASKPASS` script and `S42_GIT_PUSH_TOKEN`, exactly as
  `repoworkspace.PushCandidateBranch` does. Never in the URL, `.git/config`,
  argv, evidence, logs or a model environment.
- Environment is pinned: `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`,
  `core.hooksPath=/dev/null`, `GIT_TERMINAL_PROMPT=0`,
  `GIT_ALLOW_PROTOCOL=https`, bounded timeout.
- Fetch the configured base branch at depth 1, then require
  `git rev-parse FETCH_HEAD == BaseSHA`. A moved branch is `base-moved`
  (fail closed, no checkout, no case advance). The exact pin is verified again
  before every dispatch and before publication.
- `BaseSHA` is captured at intake by `ado.repo.branch` `get` on `base_branch`
  and stored in the case/evidence. It is not re-read silently.
- The resulting directory is a normal local clone, so `Capture`, `Checkout`,
  `SourceState`, `CollectBundle` and `VerifyCandidate` work unchanged. The
  agent sandbox still sees only the exported bundle/workspace and `--network=none`.

New read capability `ado.repo.branch` (`repo_branch`, action `get`; parameters
`project`, `repositoryId`, `branchName`). It is read-only, uses the same
provider/allowlist pattern as the other ADO reads, and is the read-back for
publication lookups. `internal/adomcp` allowed parameters are extended to the
documented read parameters actually used by intake, lookup and CI; no write
action is added.

---

## 6. Publication (`M2A-T3`)

Two protected operations, two effect slots, same orchestration and receipt
semantics as `internal/ghpublish` + `internal/ghtriage/publication.go`.

### 6.1 Intents and risks

```go
type BranchIntent struct {
    Project, Repository string
    BaseBranch, BaseSHA string
    Branch, CandidateSHA string
    WorkID, Marker string
}

type PRIntent struct {
    Project, Repository string
    SourceBranch, TargetBranch string
    BaseSHA, HeadSHA string
    Title, Body, Marker string
    WorkItemID int64
}
```

Both providers return `MinimumRisk() == "MEDIUM"`, matching the manifest
ceilings `ado.repo.publish` / `ado.pr.create`. Approval binds the canonical
intent digest, including base/candidate SHAs and the deterministic marker. The
provider can raise risk, never lower it. (GitHub publication currently passes
`Risk: "LOW"` while its manifest ceiling is MEDIUM; that is a separate known
inconsistency and is not changed by M2A.)

Managed branch name: `summa42/wi-<workItemID>-<sha256(workID)[:16]>`.
Marker: `summa42-work:<workID>:<candidateSHA[:16]>`, on its own line in the PR
body. Body is bounded to 4000 characters; an overlong body fails closed rather
than being truncated (a truncated marker would break reconciliation).

### 6.2 Branch effect (`ado.repo.publish`)

Dispatch:

1. Verify the candidate object in the Box work repository
   (`repoworkspace.VerifyCandidate`) and that its SHA is `CandidateSHA`.
2. Read `base_branch` with `ado.repo.branch get`; require it equals `BaseSHA`,
   otherwise deterministic `base-moved`, no effect.
3. Read the managed branch with `ado.repo.branch get`:
   - absent → push;
   - equals `CandidateSHA` → confirmed (idempotent replay, no push);
   - different → deterministic `branch-conflict`, no overwrite.
4. Push through `repoworkspace.PushCandidateBranch` with a create-only lease
   (`--force-with-lease=refs/heads/<branch>:0000000000000000000000000000000000000000`,
   the all-zero must-not-exist form F28 landed; an empty expected value does
   not refuse in git 2.43), so a concurrent create cannot
   be fast-forwarded. `internal/adoeffects` starts no process itself; it calls
   the already-allowlisted `internal/repoworkspace` helper, so
   `tests/acceptance/architecture_test.go` needs no change.
5. Read back the ref. `CONFIRMED_EFFECT` only when it equals `CandidateSHA`.

Lookup: `ado.repo.branch get`; equal → `CONFIRMED_EFFECT`, different →
conflict, absent → not found. `SettleWindow` is 10 minutes; absence never
returns `CONFIRMED_NO_EFFECT`.

### 6.3 Draft PR effect (`ado.pr.create`)

Dispatch:

1. Re-read the source branch; require `HeadSHA`; re-read the target branch;
   require `BaseSHA`.
2. Look up first (see below). An exact existing PR is confirmed without a
   create; a conflicting PR fails closed.
3. `repo_pull_request_write` action `create` with
   `sourceRefName=refs/heads/<managed>`, `targetRefName=refs/heads/<base>`,
   `isDraft: true`, the deterministic title/body/marker, and `workItems` set to
   the work item id. The tool does not accept reviewer ids on create; reviewer
   assignment is an Owner-configured branch policy (see 8).
4. Parse `pullRequestId`; a response without an id is `OUTCOME_UNKNOWN`.

Lookup: extend `ado.pr.list` with the documented `sourceRefName`, `status`,
`skip`, `top` parameters and add a raw list path (`ado.pr.lookup`) that does
**not** auto-enrich every PR (the existing `adoreview` list keeps its
enrichment). Then:

1. List `status=All`, `sourceRefName=refs/heads/<managed>`, all pages (bound 5
   pages of 100; a longer list is `OUTCOME_UNKNOWN`).
2. Fetch each candidate with `ado.pr.get` (the list projection omits
   `description`; only `get` returns it).
3. Match exact marker line, source/target refs, `isDraft == true`, and the
   expected base/head commits.
4. Zero → not found; exactly one → `CONFIRMED_EFFECT` with
   `ProviderReference = "pr:<id>"`; more than one or a near-match → conflict /
   `OUTCOME_UNKNOWN`. Never blindly repeat a create.

The publication receipt binds the case, work, attempt/fence, candidate,
branch ref/SHA, PR id, operation ids/states and the reviewer policy that will
associate the reviewer. Completion remains "awaiting CI" until 7 confirms the
exact SHA.

---

## 7. Build Observation (`M2A-T4`)

Read-only `internal/adoci` observer, bound to `(project, repository, branch,
headSHA)`, using `ado.build.status`:

- Extend the capability with the documented `list` action and parameters
  (`project`, `definitions`, `branchName`, `top`, `queryOrder`, `buildIds`,
  `continuationToken`). `get_status` remains.
- For each `builds.required` definition, list builds for
  `branchName=refs/heads/<managed>` ordered newest first, and select builds
  whose `sourceVersion == HeadSHA`. The branch name alone is never proof: a
  branch can move or be reused.
- Classification:
  - no matching build → `pending` (`build-missing`); never failed;
  - `status` in `notStarted|inProgress|postponed` → `pending`;
  - `result == succeeded` → `success`;
  - `result == failed` → `failed` (the only repair-eligible outcome);
  - `result == canceled` or `partiallySucceeded` → `inconclusive`
    (no repair);
  - unknown status/result, MCP error, malformed payload → `unknown`
    (no repair).
- All required definitions must be `success` for the case to advance; any
  `failed` yields `failed`; everything else stays pending.
- Evidence stores the exact build ids, definition ids, `sourceVersion`,
  status/result and observation time. The observer never queues, retries or
  cancels a pipeline (`pipelines_write` is not granted), and an
  infrastructure/canceled/unknown outcome never starts a repair.

---

## 8. Reviewer Vote Path (unchanged)

`ado.pr.comment` (LOW) and `ado.pr.approve` (MEDIUM) keep their intents,
read-back checks (`reviewerHasVote`, `sourceCommitMoved`) and limits. A published
delivery PR is a normal ADO PR:

- The reviewer service principal is the repository `reviewer_id`.
- The Owner configures an ADO **branch policy** on the base branch that makes
  that identity a required reviewer. This associates the reviewer without a
  third effect and without a new `update_reviewers` write.
- `adoreview` continues to discover reviewer-assigned PRs and publish comments
  and votes; the delivery pipeline does not vote on its own PR.
- The pipeline's independent code review before publication is the existing
  reviewer-model stage, not `adoreview`.

---

## 9. Stage Reuse (`M2A-T2` / `M2A-T3`)

`internal/ghtriage` becomes source-parameterized without changing GitHub
behaviour:

```go
type SourceProfile struct {
    Name         string // "github" | "ado"
    SnapshotKind string // evidence kind the executor/reviewer require
    Noun         string // "issue" | "work item", for prompts/logs
    ParseObjectID func(string) (repository string, number int64, error)
}
```

- `NewDriver`, `NewExecutor`, `NewReviewer` keep their current signatures and
  default to the GitHub profile; new `New*ForSource(..., profile)` constructors
  are added.
- Every `c.Source != SourceGitHub` filter becomes `c.Source != profile.Name`
  in `driver.go`, `planning.go`, `planreview.go`, `implementation_input.go` and
  `reviewer.go`. `reviewer.caseIssue`/`caseSnapshot` and `executor.loadSnapshot`
  use `profile.ParseObjectID` / `profile.SnapshotKind`.
- `internal/adoissue` writes the task payload keys the executor reads exactly as
  `ghissue.TriageTaskPayload` does (`repo`, `issue`, `revision`, `title`, `url`,
  `author`, `labels`, `triage`, `issueSnapshot`), with repository
  `<organization>/<ado_project>` and issue = work item id. The canonical
  snapshot uses the existing `ghtriage.Snapshot` JSON shape (`repo`, `issue`,
  `title`, `body`, `author`, `assignees`, `labels`, `url`, `updatedAt`,
  `triage`); the field names are legacy but the values are the ADO identity.
- `ghissue.ParseObjectID` already accepts `<repo>#<n>` after an optional
  source prefix, so no parser change is needed for the ADO format.
- Publication orchestration in `internal/ghtriage/publication.go` gains a
  `PublicationBackend` seam (prepare branch/PR, provider names, risk, receipt
  fields). GitHub keeps the current backend; ADO adds one in M2A-T3.
- `cmd/summa42-box` adds `run-ado-intake` (M2A-T2), `run-ado-pipeline`
  (M2A-T3, same stage flags as `run-gh-pipeline` plus ADO organization/project)
  and `run-ado-ci` (M2A-T4). Each has a live caller, per R3.

---

## 10. Credentials, Isolation and Private Data

- ADO credentials are environment-only for the MCP child (`AZURE_DEVOPS_EXT_PAT`,
  `AZURE_CONFIG_DIR`) and a Box-only credential file for git fetch/push. The
  canonical intents, operation rows, evidence, logs and errors never contain
  the token. Provider errors are sanitized before wrapping.
- Models run through `internal/modelrun` with `env -i` and an allowlist. ADO
  variables (`AZURE_DEVOPS_EXT_PAT`, `AZURE_CONFIG_DIR`,
  `SUMMA42_ADO_MCP_COMMAND`, `SUMMA42_ADO_ORGANIZATION`) must be absent. Add
  explicit tests; today isolation is architectural but not regression-tested
  for ADO.
- The agent sandbox never receives ADO credentials, remotes or network:
  `--network=none`, bundle-only workspace. Checkout/push happen host-side in the
  trusted Box.
- `data_class=private`: `checkPrivateModel` must force `zdr` or `local` model
  profiles for the repository, exactly as for GitHub private repositories. A
  private ADO repository without such a profile fails manifest validation.
- `git ls-remote`/fetch/push use the same hardening as `PushCandidateBranch`
  (ephemeral askpass, no global/system config, no hooks, no prompt, HTTPS only).

---

## 11. Failure Matrix

| Condition | Result | Effect |
|---|---|---|
| Work item missing/incomplete fields, comment pages over bound | `unparseable-work-item` | none |
| Non-maintainer edit or comment | no revision move | none |
| Base branch moved from `BaseSHA` | `base-moved` | no push, no PR |
| Managed branch exists at another SHA | `branch-conflict` | no overwrite |
| Push acknowledged, read-back absent | `OUTCOME_UNKNOWN` | reconcile by lookup; never repeat blindly |
| PR create acknowledged without id | `OUTCOME_UNKNOWN` | lookup by marker/refs |
| Multiple matching PRs | conflict / `OUTCOME_UNKNOWN` | no create |
| Required build missing / in progress | `pending` | wait; no repair |
| Build canceled / partially succeeded / MCP error | `inconclusive` / `unknown` | no repair |
| Build failed at exact `HeadSHA` | `failed` | repair may be started by the driver |
| Private repo without ZDR/local profile | manifest invalid | no run |

---

## 12. Test Plan

M2A-T2:

- `TestADOIntakeCreatesOneCardAndCase`: fake ADO server; one work item → one
  card, one case, `Source="ado"`, stable object id; replay is idempotent.
- `TestNonMaintainerCommentDoesNotMoveRevision` and
  `TestNonMaintainerEditDoesNotMoveRevision`.
- `TestMaintainerCommentMovesRevision` and
  `TestMaintainerEditMovesRevision` (compound revision).
- `TestADOIntakeRejectsBeforeReadyStateOrWithoutTriggerTag`,
  `TestADOIntakeSkipsAssignedToHuman`, `TestTwoIntakeReposInOneADOProjectRejected`.
- `TestFakeADOConnectorRemoved`: no non-test `FakeADOConnector` symbol.
- `TestPinnedFetchRejectsMovedBaseAndLeavesNoCredentials`.

M2A-T3:

- `TestADOBranchCreateOnlyAndIdempotent`, `TestADOBranchRefusesExistingDifferentSHA`,
  `TestADOBranchLostAckReconciledByLookup`.
- `TestADODraftPRCreateUsesExactSHAsAndMarker`,
  `TestADOPRLookupPaginatesAndRejectsAmbiguousMarker`,
  `TestADOPRLostAckDoesNotDuplicate`, `TestADOPRBodyOverLimitFailsClosed`.
- `TestADOPublicationRequiresMediumApproval` (missing grant/approval holds).
- `TestADOPublicationBackendParity`: the same scenarios as the GitHub
  publication tests (`internal/ghpublish`), run against the ADO backend.
- `TestModelEnvHasNoADOCredentials`, `TestSandboxHasNoADOCredentials`.

M2A-T4:

- `TestADOBuildBoundToExactSHA` (branch has another SHA → pending).
- `TestADOMissingRequiredBuildIsPending`, `TestADOInProgressBuildIsPending`.
- `TestADOFailedBuildIsRepairEligible`,
  `TestADOCanceledOrPartiallySucceededDoesNotRepair`,
  `TestADOBuildMCPErrorDoesNotRepair`.
- `TestADOCIWritesNoPipelineEffect` (no `pipelines_write` call).

Gate: `go test ./... -count=1`, `-race` on touched packages, `go vet`,
`gofmt`, `scripts/check_protected_paths.py`, and `scripts/verify_docs.py`.

---

## 13. Decisions Requiring Owner Sign-Off (recommended values)

| # | Decision | Recommendation |
|---|---|---|
| 1 | Discovery surface | Iteration-scoped `list_for_iteration` for M2A; WIQL is a later card. |
| 2 | Opt-in gate | A `summa42` tag; ready states and hold tags are manifest data. |
| 3 | Intake routing | One intake-enabled repository per ADO project; manifest rejects more. |
| 4 | Source spelling | `Source="ado"` everywhere; delete `FakeADOConnector`'s `"azure_devops"`. |
| 5 | Branch publication transport | Trusted Box `git push` of the exact candidate, create-only lease; not MCP `repo_create_branch`. |
| 6 | Reviewer association | Owner-configured ADO branch policy; no third write effect. |
| 7 | Publication risk | MEDIUM for both ADO effects; GitHub's LOW is a separate follow-up. |
| 8 | Build failure policy | Repair only a completed `failed` build at the exact candidate SHA; canceled/partial/unknown never repairs. |
| 9 | Private ADO repos | `data_class=private` requires a ZDR/local model profile; manifest fails otherwise. |

Owner approval was recorded on 2026-12-22 with decisions 1–9 accepted as
recommended above; that approval is the gate for M2A-T2, and it is now open.
No implementation is part of this spec PR.

---

## 14. References

- `docs/superpowers/plans/2026-11-11-development-plan.md` — M2A cards and R1–R12.
- `docs/superpowers/specs/2026-10-08-github-publication-design.md` — publication guarantees.
- `docs/superpowers/specs/2026-09-24-ado-write-provider-design.md` — existing ADO effect model.
- `docs/superpowers/specs/2026-09-24-ado-pr-read-capabilities-design.md` — ADO read surface.
- `docs/superpowers/specs/2026-12-01-large-and-greenfield-work-design.md` — trusted git push.
- `internal/ghissue/observe.go`, `internal/ghtriage/driver.go`,
  `internal/ghpublish/providers.go`, `internal/repoworkspace/push.go`,
  `internal/adoeffects/effects.go`, `internal/adomcp/provider.go`.
- Azure DevOps MCP toolset: https://github.com/microsoft/azure-devops-mcp/blob/main/docs/TOOLSET.md
