# ADR-0004: Replace Hand-Rolled Go Quality Tools with Standard Analyzers and Hermetic Python Boundary

- **Status**: Proposed
- **Date**: 2026-12-08
- **Related**: [Architecture Review (2026-12)](../architecture-review-2026-12.md), [Engineering Standard Audit](../engineering-standard.md), Ledger Row 112

## Context

The Row 112 empirical audit uncovered three structural flaws in the repository's quality tooling:

1. **Hand-rolled complexity tool**: `tools/quality/complexity` (530 LOC of Go) re-implements `gocognit` v1.3.0 from scratch. It checks cognitive complexity only (no cyclomatic complexity, no `exhaustive` switch check, no `nestif`, no `revive` early-return check), and `tools/quality/check.sh:205-225` only enforces `complexity_initial_baseline.txt` on a root commit — leaving 13 prod Go functions > 10 cognitive unchecked on ordinary commits and 1 baseline entry (`tools/quality/coverage.go Violations`, now 0) already stale.
2. **Missing dead-code and security controls**: `tools/go/BUILD.bazel` wires 148 `honnef.co/go/tools` passes but omits `unused/u1000` (missing confirmed dead function `internal/intake/form.go:73 hasValidScope`). Meanwhile `scripts/quality/{controls.py,mutation.sh,duplication.sh,vulncheck.sh}` (412 prod LOC + 238 test LOC) are unwired from Bazel/CI, run on host `python3`, and hardcode non-existent packages (`internal/budget`, `internal/policy`) so `mutation.sh` exits `11 UNJUDGED`.
3. **Uncontrolled CI Python**: After porting runtime `recording-publisher` to Go (ADR-0001), 2,095 prod LOC of CI-only Python remain in `tools/demo-recording/{cli,editorial,export_board,feature_map,gaps,hosted,pack_recordings,verify}.py`, running on unpinned host `python3` with zero `ruff`, type-checking, or complexity gating.

## Decision

1. **Adopt standard Go static analysis** in place of bespoke scripts:
   - Add `@co_honnef_go_tools//unused` (`u1000`) to `//tools/go:go_quality_nogo` (closing `T037`).
   - Pin `golangci-lint` (or equivalent standard analyzers) via `multitool.lock.json` to enforce `gocognit` (≤ 10, ratcheted on every commit), `gocyclo` (≤ 10, ratcheted), `exhaustive`, `nestif`, `revive` (`indent-error-flow`), and `gosec`, retiring the 530-LOC bespoke `//tools/quality/complexity` tool once parity is verified.
   - Delete orphaned `scripts/quality/` and wire pinned `govulncheck`, `dupl`, and Gremlins (targeting real packages: `internal/protocol`, `internal/intake`, `internal/review`, `internal/publisher`) directly through Bazel targets in `tools/quality/`.
2. **Add an automated Bazel unused-target reachability gate** in `tools/quality/check.sh` after deleting the 6 unreferenced `:sources` filegroups in `tools/deploy*` and `tools/quality*`.
3. **Resolve the remaining CI-only Python (`tools/demo-recording/*.py`)** via one of two bounded paths (preferring Option A):
   - **Option A (Preferred)**: Port the remaining 8 CI demo scripts (~2,095 LOC) into Go alongside `tools/demo-recording/media` (already 1,361 LOC of Go), eliminating Python completely from the repository.
   - **Option B (Interim if Python stays for CI scripts)**: Adopt hermetic `rules_python` + pinned `ruff` (`C901`, `PLR`, `PT`, `F`, `S`, `SIM`, `RET`), `complexipy` ratchet, and `mypy`/`pyright` inside `tools/quality/check.sh` and `prek`.

## Alternatives Considered

- **Extend `//tools/quality/complexity` with bespoke cyclomatic, nesting, and early-return AST passes**: Re-invents `golangci-lint` poorly and violates the portfolio rule "no bespoke tools where a standard one exists" (Row 112).
- **Wire `scripts/quality/controls.py` as-is into CI**: Fails immediately on missing `internal/budget`/`internal/policy` and keeps host Python in the quality path.

## Consequences

- **Positive**: Removes ~1,180 LOC of bespoke/orphaned quality code (`tools/quality/complexity` + `scripts/quality`), closes Row 112 gaps with standard pinned tools, and restores Constitution VII hermeticity.
- **Cost**: Small ratcheted enforcement PRs (Row 112 Part 2) pinning `golangci-lint`, `govulncheck`, `dupl`, and `gremlins` in `multitool.lock.json` / Bazel.
