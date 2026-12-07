# Review handoff: changes since the development plan

Base: `2db7d4a` (plan, 2026-11-11). Head at writing: `c68858f` (2026-12-03). 71 non-merge commits, 244 files.
Purpose: let any cheaper model review the work one cluster at a time, without needing the earlier conversation.

## How to run one review session (one cluster per session)

1. Read `AGENTS.md`, plan sections 1 to 4 (rules R1 to R12 are binding), and the cluster's card text in
   `docs/superpowers/plans/2026-11-11-development-plan.md`, plus the cluster's spec if listed.
2. List the cluster's diff: `git diff 2db7d4a HEAD -- <paths>` (or `git show <commit>` for one commit). Read the
   non-test code first, then the tests for it.
3. Check each point below. Report only what you can point to by `file:line`; do not guess.
   - Card acceptance: does the code do what the card and spec say, no more, no less? Anything the card requires but is missing?
   - R-rules: a package or table with no caller in `cmd/` (R3), fabricated or hard-coded results, protected paths touched, a channel between agents other than evidence handed to the Box.
   - Safety: fail-open instead of fail-closed, unchecked paths or symlinks, secrets or tokens in logs, shell built from strings, TOCTOU between check and use, an error swallowed on a gate.
   - Tests: do they assert behaviour or only that code ran; are gate tests able to fail; skipped or weakened tests.
   - Docs: README or spec claims that the code does not back (claim drift).
4. Run `GOCACHE=/tmp/summa42-full-go-cache go build ./... && go vet ./...` and the package tests for the cluster.
   Known environment noise: as root, tests using `summa42-validate-test` fail with "can read ... refusing to start". Ignore those, note them.
5. Write findings to `docs/superpowers/review/<cluster-id>.md` using the format below, set the status in the table, commit. Do not fix code in the same session.

Finding format: `[severity H/M/L] file:line: what is wrong, why it matters, suggested fix (one line)`.
End the file with a verdict: ACCEPT / REVISE / BLOCK and the top three items.

## Clusters and status

Paths are relative to the repo root; use `git diff 2db7d4a HEAD -- <path>` to see each.

| ID | Cluster | Commits | Main paths | Status |
|---|---|---|---|---|
| C1 | #186 guardrails, M0, M1, backups, notifications, serve | 2c8b003 (#186), 543f69a, f32f802, 7e3b848, d20d0a1, 6828768 | scripts/verify_docs.py, scripts/check_protected_paths.py, .github/, tests/acceptance, internal/notify, internal/backup, internal/ghtriage, internal/casereport | REVISE (docs/superpowers/review/C1.md) |
| C2 | approval outlives Attempt | a187740, cb1c7b9, 5f6564e, 08e32d6, 02c3085, 75ab2be, e735e0f | internal/operations, internal/control, plan 2026-11-13-approval-outlives-attempt.md | REVISE (docs/superpowers/review/C2.md) |
| C3 | M9 containment | 9864c11, 6f6f9c9, fc948f9, d66c40b, 2f0703c, 92bee3f, bc22988, 515dfe4, 193fddf, 9d774a7, 127999e, 37e5f79 | internal/modelrun, scripts/setup-model-user.sh, internal/texthygiene, spec 2026-11-25-separate-reviewer-user-design.md | REVISE (docs/superpowers/review/C3.md) |
| C4 | M1A-T2 leases, M1A-T8 proxy | 94e2933, 696b3a8, af38682, 543201d, 7d2fe62, 7b94be7, e6b2ac3 | internal/execution, internal/scheduler, internal/teb (proxy, OAuth, fetch, registry), internal/runtime | REVISE (docs/superpowers/review/C4.md) |
| C5 | M1A-T3 agentic implement | e2f9ce0, 8dddf55, 77ecf81, 8d41f96, 25f5a7e, f17d784, f3b74ca | internal/teb, internal/repoworkspace, internal/ghtriage/climodel, cmd/summa42-box, spec 2026-11-26-agentic-workspace-executor-design.md | BLOCK (docs/superpowers/review/C5.md) |
| C6 | M1A-T4, T7, T5 | 836e45b, 93c45c4, eb95497, 08bfee3, 6cf8c4b, 2e44956, ad70a6a | checkpoints, dependency gate, git push, greenfield, fan-out; spec 2026-12-01-large-and-greenfield-work-design.md | BLOCK (docs/superpowers/review/C6.md) |
| C7 | M1A-T6 parity, #193 audit | 64bf220, c68858f, abf5eff | deploy/sandbox, scripts/parity_benchmark.py, docs/.../current_state.md, README.md (claim drift) | REVISE (docs/superpowers/review/C7.md) |
| C8 | M2 Projects | 5529d08, 28c05fd, 90afcfe, f5875d4, cb36017, 23c5b0d, 8a0fecb | internal/project, internal/purpose, internal/board, inbox, migration 00040, spec 2026-11-project-scope-design.md | REVISE (docs/superpowers/review/C8.md) |

Suggested order by risk: C5, C4, C3, C6, C8, C1, C2, C7.

## Cheap-model tips

- Give one cluster per session and let it read commit by commit; do not hand over the whole 36k-line diff.
- A second, different model should re-read only the H and M findings and mark each confirmed or rejected with a line reference.
- Keep fixes as separate task branches per R1; findings files are the only output of a review session.

## Result

All eight clusters are reviewed. Recommendations and the fix plan (cards F00 to F48, written for Sonnet-class
models) are in `docs/superpowers/review/fix-plan.md`.
