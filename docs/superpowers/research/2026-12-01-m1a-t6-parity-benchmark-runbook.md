# M1A-T6 Parity Benchmark Runbook (`OWNER` with `agent`)

**Status:** Ready for live Owner execution (zero fabricated results; Rule R4).

## 1. Benchmark Suite (Fixed 3 Tasks)

Run each task twice with the same model and prepaid request/dollar budget:
1. **Task A (`bugfix`):** Small isolated bug fix in an existing package.
2. **Task B (`feature`):** Multi-package feature touching `>1` package with unit + integration tests.
3. **Task C (`greenfield`):** New small application built from a single prompt (exercises `M1A-T5` greenfield + Git push once `M1A-T5-a`/`M1A-T5-b` BUILD cards are approved and merged).

## 2. Bare-Harness Baseline Rules

The bare-harness baseline **must** run inside the exact same pinned OCI sandbox image as Summa42 (`--network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges --user=65532:65532` with proxy socket mount), never with unrestricted host permissions. Use `scripts/parity_benchmark.py` helper functions to construct the container invocation.

## 3. Generating the Official Results File

After running the three live Summa42 cases through `summa42-box`, export every comparison row directly from `summa42 --json case report <case-id>` via:

```bash
python3 scripts/parity_benchmark.py \
  --spec /path/to/live-benchmark-runs.json \
  --home ~/.summa42 \
  --out docs/superpowers/research/2026-12-01-m1a-t6-parity-benchmark-results.md
```

Every task where the bare harness completes and Summa42 does not must be listed with its root cause and closed by improving the executor (never by relaxing an isolation or approval control).
