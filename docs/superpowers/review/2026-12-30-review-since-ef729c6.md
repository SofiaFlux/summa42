# Review of `ef729c6..923215c`: bugs and drift against the plan

Date: 2026-12-30. Reviewer: Opus. Read on `main` @ `923215c`. Asked for by the Owner.
Scope: every non-test change of #242 to #250 (F55, F28, F26, F27, F58a Part 1, the M2A-T1 spec), against the decision notes
F26 and F27, spec `2026-12-01-large-and-greenfield-work-design.md`, the development plan (sections 1 to 4, R1 to R12) and
`fix-plan.md`. The diff of draft #251 (F59) was read too.

## Verdict

The code of the merged cards is sound: it does what its notes decided, and the gates fail closed. No merged card needs to be
reverted. The drift is in the direction of the work. Nine days went mostly into large and greenfield work, while the ordinary
path of a Project (issue to plan) cannot start in manifest mode, and that gap was written down on 2026-12-25 but never became a
card.

## Findings

| # | Severity | Finding | Card |
| --- | --- | --- | --- |
| 1 | High | In manifest mode the plan stage cannot run for any Project | F62 (new) |
| 2 | High | An agentic repair never sees why the reviewer sent the work back | F63 (new) |
| 3 | High (stops F50) | F50 plans a column that has existed since migration `00040` | F50, note added |
| 4 | Medium | The shadow estimator records the wrong scope for a Project with `agentic: off` | F64 (new) |
| 5 | Low | `collection_oversized` in `large-work-report` is always `null` | F58a Part 2 note |

**1. Manifest mode cannot plan.** `buildManifestArgs` (`cmd/summa42-box/project_manifest.go:177`) emits no `--source-sha`.
Reproduced on `923215c` with a throwaway test: manifest arguments through `parsePipelineFlags`, then the plan stage's own
arguments through `parseGHPlanFlags`:

```
source configuration: explicit repository, full commit and context selection required
```

So `run-gh-pipeline --project` and `serve` with a Project fail at the plan stage on every pass. Consequences:

- README and `current_state.md` said that single-Project mode works. No Project can plan in that mode (R7). Corrected in this PR.
- F58a runs inside the planner, so manifest mode produces no shadow record. Its calibration window cannot fill there.
- `TestPipelineFlagsAndManifestAreEquivalent` did not notice: its explicit arguments leave `--source-sha` out as well, and it
  never compares the arguments of the stages.
- `handover/F27.md` decision 8 found this and proposed F62. The card was never added to the plan.

**2. Agentic repairs are blind.** `loadInput` fills `ImplementationInput.PriorReviews`, and F26-O2 adds the full reason of every
REVISE chunk there. Only the JSON stage sends that input to a model. `runAgenticAttempt`
(`internal/ghtriage/agentic_implement.go:215-235`) mounts `input.Plan.Canonical()` and nothing else, and no `agentic_*.go` file
reads `PriorReviews`. After REVISE the agent gets the same plan and the same base again, with no reason. That spends a full
sandbox run and tends to repeat the rejected result. Decision 8 of the F26 note therefore reaches only the stage that is limited
to complete-file JSON edits, not the agentic stage chunked review was built for.

**3. F50 starts from a wrong fact.** The card says "`workflow_cases` has no `project_id`" and asks for a migration that adds it.
Migration `00040_projects.sql:46` added it, `NOT NULL DEFAULT 'project_default'`, with an index on `(project_id, state)`.
Nothing writes or reads it, so every case, whoever observed it, belongs to `project_default`. The leak F50 describes is real; the
migration as written would fail. See `handover/F50.md`.

**4. Estimator scope with `agentic: off`.** `loadManifestScopes` (`cmd/summa42-box/main.go:2084`) skips Projects whose agentic
mode is off, which is also the default. The estimator then gets no manifest, treats every path as in scope, never fires
`named_outside_scope` and records registry mode `none`. Such a record says the same as "no manifest exists". Mixed into the
calibration window it would bias the thresholds.

**5. A field that cannot have a value.** `large-work-report` prints `collection_oversized: null` for every case, with a note
saying so. Either persist the flag at collection or remove the field; the calibration note should decide.

## Drift against the plan

| Rule or plan item | What happened | Recommendation |
| --- | --- | --- |
| Priorities (plan §1 fact 3 and 4, §4.1, M1-T5) | 2,837 non-test Go lines were added, 2,601 of them (92 %) in F26 part `O`, F27 and F58a, all for large or greenfield work. That work has not met a real issue: no live-model agentic run and no manifest-mode plan is recorded | Finish F62 and F63, then run one real issue through one Project before more large-work code |
| Order table (§3 of the fix plan) | It asked for F26 part `S` and then F58a, whose card says that part `O` is not needed. Part `O` was built first, ahead of F30 and F50, the isolation hole between Projects | Next: F59, F62, F63, F30, F50 |
| R8, about 400 lines | F58a Part 1: 1,293, F27: 648, F26-O2: 467 non-test lines | Split when the note is written, as F26 did, and name the split in the note |
| §2 rule 9, status after Done | Seven merged cards still read `todo` | Fixed here. Setting the row is part of Done |
| Notes with open proposals | F62 lived only inside `handover/F27.md` | A card proposed in a note is added to the fix plan in the same PR |
| R3, R6, R12, protected paths | No violation found. New code has callers in `cmd/`, limits rise only through a signed manifest, reviewer calls exchange only stored evidence, and no protected path changed | None |
| M2A-T1 spec (#249) | `DESIGN` only, approved by the Owner, no code | Do not start M2A-T2 before F62: ADO reuses the same manifest path |

## Checked and found correct

- F26-O2: 2 MiB gives at most 15 chunks; BLOCK stops, REVISE collects every reason, ACCEPT needs all chunks and the integration
  call; replay and publication recompute the manifest and the verdict.
- F28: create-only push with an all-zero lease; `api` and unset modes never fall back to push.
- F55: review and publish refuse on a broken manifest and do not need the model credential.
- F27: the whole tree is pinned and captured again on replay, the signed mark is the authority, and a tree above the bounds falls
  back or refuses.
- F58a: errors and timeouts become `unknown`, and planning keeps the parent context.
- F59 (#251): the signal is written on a detached, bounded context, and the dedup mark is taken back on failure. No objection.

## Verification

Run on `923215c`, as an unprivileged user, on a small WSL host without cgroup v2 delegation:

- `gofmt -l cmd internal`: empty. `go build ./...` and `go vet ./...`: pass.
- `go test -count=1`: pass for `internal/{ghtriage,repoworkspace,project,teb}` and their subpackages, `cmd/summa42` and
  `cmd/summa42-box`. In the first run, with all of them in parallel, `internal/ghtriage` hit Go's default 10-minute package
  limit and `TestTimeoutBoundsTheWholeSubtree` missed its timing; both pass when run alone (`internal/ghtriage` takes 634 s
  there, so it needs `-timeout` on a slow host).
- `scripts/verify_docs.py` on the changed files: valid.

Not done: a live model run, the real-daemon OCI tests, `-race` and `govulncheck`.

## For the Owner

1. The order above: F62 and F63 before more large-work or ADO code. Recommended: yes.
2. One pilot issue in one Project after F62 and F63, as the first of the ten M1-T5 tasks. It needs the Owner's machine and
   subscriptions, so it waits for the Owner.
