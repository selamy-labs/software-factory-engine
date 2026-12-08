# ADR-0001: Keep Go for the Control Plane and Retire Python from `recording-publisher`

- **Status**: Proposed
- **Date**: 2026-12-08
- **Related**: [Architecture Review (2026-12)](../architecture-review-2026-12.md), Ledger Rows 110, 112, 113

## Context

`software-factory-engine` runs all control-plane services (`cmd/controller`, `cmd/publisher`, `cmd/recording-poller`), the worker launcher (`cmd/launcher`), the local daemon (`cmd/factoryd`), the BFF (`cmd/factoryboard`), and operator CLIs (`cmd/factoryctl`, `cli`) in Go 1.26, built as static ELF binaries on `distroless/static-debian12:nonroot` (for Cloud Run Jobs) and checked by 188 Bazel `nogo` analyzers, 90% package coverage floors, and cognitive complexity ≤ 10.

The single runtime exception is `cmd/recording-publisher` (`infra/image/BUILD.bazel:72-115`). Its 181-line Go entrypoint mints a GitHub App installation token and pipes it over stdin to a Python 3.11 subprocess executing 5 stdlib-only Python files (`tools/demo-recording/{publish_recording,app_run,app_writer,comment_renderer,evidence_schema}.py`, 1,257 prod LOC + 1,025 test LOC).

Measured consequences of this split:
1. **Container bloat & CVE surface (Row 110)**: `recording_publisher_image` cannot use `distroless/static-debian12:nonroot`; it pulls `debian_bookworm_slim` plus 7 Python/OpenSSL Debian packages (`libexpat1`, `libssl3`, `python3.11`, etc.).
2. **Quality blind spot (Row 112)**: The 5 Python files run on host `python3` via `sh_test` (violating Constitution VII), have zero linter/typechecker/coverage floor, and contain the worst complexity functions in the repository (`app_writer.py:publish` at cognitive 49 / cyclomatic 43; `evidence_schema.py:validate` at cognitive 49 / cyclomatic 42; `app_run.py:_native_binding` at cyclomatic 34).
3. **Duplicated GitHub logic & opaque failures**: `cmd/recording-poller` already shares Go REST/pagination helpers in `internal/github` (commit `60ee447`), while `recording-publisher` re-implements GitHub REST/Git calls in `urllib.request` and discards Python `stderr` (`io.Discard` in `cmd/recording-publisher/main.go:147`) to prevent token leakage.

## Decision

1. **Keep Go** for all control-plane, worker-launcher, Core, BFF, CLI, and recording services.
2. **Port the 5 runtime Python modules (1,257 LOC) into Go** under `cmd/recording-publisher` and `internal/github` (reusing `internal/github.Client`, `google.golang.org/protobuf/encoding/protojson` against `proto/selamy/factory/v1/story_evidence.proto`, and Go's `archive/zip`).
3. **Switch `//infra/image:recording_publisher_image` to `distroless/static-debian12:nonroot`**, removing `_RECORDING_PYTHON_PACKAGES`, `:recording_python_layer`, and `procrun.NewRecordingPythonProgram()`.
4. **Remove** the 5 superseded Python modules and their `sh_test` wrappers in the same atomic migration PRs.

## Alternatives Considered

- **Adopt `rules_python` + `ruff` + `mypy` + `complexipy` for `recording-publisher`**: Fixes hermeticity and lint gaps, but permanently preserves Debian + Python 3.11 in a privileged production OCI image, retains duplicated GitHub client logic across two languages, and adds an entire second runtime toolchain to maintain under Row 112.
- **Rewrite control plane in Rust or Kotlin/Java**: Adds 20k+ LOC rewrite cost, weaker GCP Cloud Batch SDK maturity (Rust) or heavy JVM image footprint (Kotlin/Java), for no measured latency or correctness gain over Go + `nogo` + `rapid`.

## Consequences

- **Positive**: `recording_publisher_image` shrinks to a ~15–20 MB static distroless image matching `recording_poller_image`; zero host Python in runtime tests; immediate inheritance of 188 `nogo` analyzers, `complexity <= 10`, and 90% coverage floors; structured error logging without `stderr` discard.
- **Cost**: ~900–1,100 LOC one-time Go implementation + unit/contract tests ported from `test_app_run.py`, `test_app_writer.py`, `test_publish_recording.py`, and `test_story_evidence_publisher.py`.
