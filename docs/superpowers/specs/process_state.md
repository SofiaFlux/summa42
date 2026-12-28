## Process State

- phase: review-remediation (`docs/superpowers/review/fix-plan.md`)
- milestone: M1A, review C5/C6 cards left: F26–F28, F55, F60, F61
- last_completed_task: F24b held candidate stored as bundle and resumed without a sandbox (#240)
- base_commit: ef729c6 (main = origin/main)
- next_task: order table at the start of §3 of `docs/superpowers/review/fix-plan.md`; first F55 and F59
- last_test_run: 2026-12-21 — `go test ./... -count=1` pass; CI green on ef729c6 (race and real-daemon OCI included)
- last_verified: 2026-12-21 — `scripts/verify_docs.py` over all tracked Markdown
- last_reviewed: 2026-12-21 — whole repository against code, cards and decisions
- blockers: decision notes missing for F26 (`O` part), F27, F44, F50, F61; Owner merge needed for F34, F35, F38, F41, F42; M1A-T6 parity benchmark awaits F56, F45 and the Owner's run
- m2a_t1: ADO delivery design spec (`docs/superpowers/specs/2026-12-03-ado-delivery-design.md`) approved by Owner 2026-12-22 (decisions 1–9 as recommended), re-verified against main `3863ef8`; clean docs-only PR replaces draft #195, M2A-T2 not started
- last_updated: 2026-12-21
