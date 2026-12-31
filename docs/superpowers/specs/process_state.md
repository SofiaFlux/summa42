## Process State

- phase: review-remediation (`docs/superpowers/review/fix-plan.md`)
- milestone: M1A, review C5/C6 cards left: F60, F61, F63
- last_completed_task: F58a Part 1, shadow estimator (#250)
- base_commit: 923215c (main = origin/main)
- next_task: F59 (#251, in review), then F62, F63, F30, F50 (fix plan §3, update 2026-12-30)
- last_test_run: 2026-12-21 — `go test ./... -count=1` pass; CI green on ef729c6 (race and real-daemon OCI included)
- last_verified: 2026-12-21 — `scripts/verify_docs.py` over all tracked Markdown
- last_reviewed: 2026-12-30 — `ef729c6..923215c` for bugs and drift (`docs/superpowers/review/2026-12-30-review-since-ef729c6.md`)
- blockers: manifest mode cannot plan until F62; decision notes missing for F44, F61, F58a Part 2, F58b; Owner merge needed for F34, F35, F38, F41, F42; M1A-T6 parity benchmark awaits F56, F45 and the Owner's run
- m2a_t1: ADO delivery design spec (`docs/superpowers/specs/2026-12-03-ado-delivery-design.md`) approved by Owner 2026-12-22 (decisions 1–9 as recommended), re-verified against main `3863ef8`; clean docs-only PR replaces draft #195, M2A-T2 not started
- last_updated: 2026-12-30
