# Portfolio Engineering Standard Audit — `software-factory-engine`

- **Audit date**: 2026-12-08
- **Audited revision**: `origin/main` (`e1eec2f`, *build(web): remove unused prettier dependency and target (#24)*)
- **Ledger row**: 112 (Part 1 — Measure; docs-only baseline before Part 2 enforcement PRs)
- **Measurement methodology**: Every count below was measured directly from tracked files on `origin/main` using the repository's pinned Bazel tools (`//tools/quality/complexity`, `bazelisk query`, `//:check`), Go's `go/ast` parser (pinned Go `1.26.10` SDK), Python `ast`, `complexipy`, `radon`, `ruff`, and `git ls-files`. Vendored Spec Kit scripts under `.specify/` (2 files, 137 lines) are excluded per `tools/quality/check.sh`.

## 1. Tracked Language Inventory (`origin/main`)

| Language | Prod files | Prod lines | Test files | Test lines | Other / fixture files | Total files | Total lines |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **Go** | 132 | 32,845 | 123 | 54,648 | 25 (`tools/quality/testdata/mutants/*.go`, 271 lines) | 280 | 87,764 |
| **TypeScript / JS** | 5 (`.ts`/`.tsx`) | 286 | 2 (`.ts`) + 3 (`.spec.mjs`) | 96 + 748 | 7 (`.mjs` config/helpers, 284 lines) | 17 | 1,414 |
| **Python** | 15 | 3,775 | 9 | 1,972 | 0 | 24 | 5,747 |
| **Starlark / Bazel** | 62 | 3,698 | 0 | 0 | 0 | 62 | 3,698 |
| **Shell** | 16 | 848 | 10 | 317 | 0 | 26 | 1,165 |
| **Protobuf** | 10 | 1,594 | 0 | 0 | 0 | 10 | 1,594 |
| **Kotlin / Java** | 0 | 0 | 0 | 0 | 0 | 0 | 0 (`N/A`) |
| **Terraform / OpenTofu** | 0 | 0 | 0 | 0 | 0 | 0 | 0 (`N/A`; private operator repo per Constitution VI) |

*(Non-code tracked files: 42 Markdown, 12 JSON, 10 YAML, 28 lock/license/config/keyring files. Zero checked-in generated Go files; Go and Connect-ES code is generated inside Bazel builds via `tools/proto/defs.bzl`.)*

---

## 2. 14-Row Engineering Standard Matrix

Status legend:
- **Enforced**: checked automatically by a failing gate in `prek` and/or required CI.
- **Practised**: present in code by convention or partial check, but not enforced by a blocking gate across the scope.
- **Not practised**: absent, unwired, or broken.
- **`N/A`**: not applicable to the language or absent from the repository. *(Kotlin/Java and Terraform/OpenTofu are `N/A` across all rows because 0 files exist on `origin/main`.)*

| # | Standard | Go | TypeScript / JS | Python | Starlark | Shell | Protobuf | Measured Evidence (Summary) | Primary Gap |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | **prek parity & CI** | Enforced | Practised | Not practised | Enforced | Enforced | Enforced | `.pre-commit-config.yaml` (16 `repo: local` hooks, `prek` v0.5.7 pinned in `multitool.lock.json`); `//tools/hooks:parity_test` binds catalogue ↔ hooks ↔ CI (`ci.yml`). | CI does not invoke `prek` directly; CI runs extra gates (coverage, egress, OCI smoke, demo recording) not in `prek`; `.pre-commit-config.yaml:75` mislabels complexity ceiling `<= 15` (actual gate is `<= 10`); Python/TS have no `prek` lint hooks. |
| 2 | **Arrange-Act-Assert (AAA)** | Practised | Practised | Practised | `N/A` | Not practised | `N/A` | Go: 900/1,330 tests have AAA comments, 567/1,330 pure non-interleaved AAA. TS/JS: 2/2 TS unit files explicit AAA (6/29 total TS+MJS tests). Python: 2/74 AAA comments, 36/74 pure AAA. | Zero automated lint/AST check enforcing AAA structure in any language; 763/1,330 Go tests and 38/74 Python tests interleave multiple acts/asserts. |
| 3 | **One assertion per test case** | Practised | Not practised | Not practised | `N/A` | Not practised | `N/A` | Go: 380 one-assert, 889 multi-assert, 61 zero-direct-assert (helper/`rapid`), 38 composite (`cmp.Diff`/`proto.Equal`). TS/JS: 1 one-assert, 28 multi-assert (2–15 asserts/test). Python: 10 one-assert, 57 multi-assert, 7 zero-direct-assert. | No lint rule (`max-expects` / AST check) in any language; 67% of Go tests, 97% of TS/JS tests, and 77% of Python tests assert multiple independent values. |
| 4 | **Property-based testing** | Practised | Not practised | Not practised | `N/A` | `N/A` | `N/A` | Go: `pgregory.net/rapid` v1.2.0 in 45 tests across 24 files (20/41 real prod packages). TS (`fast-check`): 0. Python (`hypothesis`): 0. | 21/41 real Go packages (including `internal/runner`, `internal/trustedrepo`, `internal/board`, `internal/procrun`, `tools/quality/complexity`, `tools/deploy/ociimage`, `tools/demo-recording/media`), all TS modules, and all Python validators (`evidence_schema.py`, `comment_renderer.py`, `verify.py`) lack property tests. |
| 5 | **Parameterized test cases** | Practised | Practised | Practised | `N/A` | Not practised | `N/A` | Go: 178 table-driven `for ... t.Run` tests; 59 non-table prefix groups (≥3 tests) with data-variant duplication. TS/JS: 1 loop (`errors.test.ts`), 2 in specs, 0 `.each`. Python: 11 `subTest` calls, 0 `pytest.mark.parametrize`. | No lint rule (`prefer-each`, `PT006`/duplicate-test check); 59 Go test clusters (notably `core/localjobs_test.go`, `internal/preflight/preflight_test.go`, `core/podmanjobs_test.go`) duplicate setup across separate functions. |
| 6 | **Grouped test suites & shared fixtures** | Practised | Not practised | Practised | `N/A` | Not practised | `N/A` | Go: 473 `t.Run` subtests across 1,330 tests, 0 `TestMain`, helper constructors. TS/JS: **0** `describe` / `test.describe` blocks across all 5 test files. Python: 11 `unittest.TestCase` classes (74/74 methods grouped), 9 `setUp`/`tearDown` methods. | TS/JS tests have 0 `describe` grouping; Go/Python test grouping is convention-only with no gate. |
| 7 | **Enums over strings/booleans/magic numbers & exhaustive switch** | Practised | Practised | Not practised | `N/A` | `N/A` | Enforced (enums) / Practised (fields) | Go: 40 stringly-typed status/kind/mode/reason struct fields, 20 `bool` params (19 funcs), 57 magic-number comparisons, 105 switches (73 without `default`), no `exhaustive` linter. TS: `noFallthroughCasesInSwitch: true`, 0 switches, 0 `never` checks. Python: 0 `enum` imports, 4 `bool` params, 30 `PLR2004` magic values. Proto: 18/18 enums use `_UNSPECIFIED = 0` (`buf lint` + `api-linter`), but 7 string `status`/`mode` fields exist. | Missing Go `exhaustive` analyzer; 40 stringly-typed Go fields + 7 string status/mode Protobuf fields (`board_service.proto`, `operating.proto`, `story_evidence.proto`); Python uses raw strings throughout. |
| 8 | **Lookup tables / interfaces over branching** | Practised | Practised | Not practised | `N/A` | `N/A` | `N/A` | Go: 0 `if/else if` chains ≥3, 36 `switch` chains ≥4 (longest: 18 cases in `internal/fixture/scope.go:648`, 11 in `tools/go/archcheck/analyzer.go:190`, 10 in `bff/testfixture/scenes.go:51`). TS: `web/client/errors.ts` uses `Partial<Record<Code, string>>` lookup map. Python: 1 `if/elif` ≥3 (`verify.py:252`) plus long sequential `if` ladders in `app_writer.py:publish` and `evidence_schema.py:validate`. | No complexity/branch-count gate for Python or Go switch chains; `scope.go:648`, `archcheck/analyzer.go:190`, `scenes.go:51`, and Python validators remain multi-branch blocks. |
| 9 | **Early return, no `else` after `return`, low nesting** | Practised | Practised | Not practised | `N/A` | Practised | `N/A` | Go: **0** prod funcs with nesting > 3; 8 `else`-after-`return`/`break` sites across 7 funcs (no direct lint rule). TS: 0 `else`-after-`return`, max nesting 2. Python: 0 `else`-after-`return`, **9** prod funcs nesting > 3 (2 at depth 5: `cli.py:run_recording`, `app_run.py:_unpack`). | No `revive` (`indent-error-flow`) or `nestif` gate for Go; no `RET`/`SIM`/`PLR1702` gate for Python; no ESLint `no-else-return`/`max-depth` for TS. |
| 10 | **Cyclomatic & cognitive complexity ceilings** | Enforced (cognitive only, changed files) | Not practised | Not practised | `N/A` | Not practised | `N/A` | Go: `//tools/quality/complexity` enforces cognitive ≤ 10 on changed prod files; **13** prod funcs > 10 cognitive (max 17: `internal/github/objects.go:57 writeDir`), **35** > 10 cyclomatic (max 17: `internal/fixture/scope.go:690 validateScopeCharacters`). Python: **23/114** > 10 cognitive (max **49**: `app_writer.py:publish`, `evidence_schema.py:validate`), **17** > 10 cyclomatic (max **43**). TS: 0 > 10 (max cognitive 5, cyclomatic 6). | No cyclomatic ceiling in Go; Go cognitive baseline (`tools/quality/complexity_initial_baseline.txt`) is only checked on root commits and already has 1 stale entry (`tools/quality/coverage.go Violations` is now 0); Python has zero complexity gate and functions at 49 cognitive / 43 cyclomatic. |
| 11 | **Mutation testing** | Not practised | Not practised | Not practised | `N/A` | `N/A` | `N/A` | `scripts/quality/mutation.sh` + `scripts/quality/controls.py` wrap Gremlins v0.6.0 (floor 80–100) for `('internal/intake', 'internal/budget', 'internal/policy')`, but Gremlins is not pinned, never run in CI/prek/Bazel, and `internal/budget` and `internal/policy` do not exist (exits 11 `UNJUDGED`). TS (`Stryker`): absent. Python (`mutmut`): absent. | Zero live mutation testing in any language; existing Go wrapper is unwired and broken against current package paths (tracked as open `T039` in `feature_map.py:135`). |
| 12 | **Dead code deleted** | Practised (`go mod tidy` only) | Not practised | Not practised | Not practised | Not practised | Enforced (manual review + `buf`) | Go: `tools/go/BUILD.bazel` omits `staticcheck` `unused/u1000` (open `T037`); 1 confirmed dead unexported func `hasValidScope` (`internal/intake/form.go:73`). TS: `tsconfig.json` lacks `noUnusedLocals`/`noUnusedParameters`, no `knip`. Python: 7 unused imports (`ruff F401`) + 6 unwired `scripts/quality/*` files. Starlark: 6 unreferenced `:sources` filegroups. | Missing `u1000`/`deadcode` in Go nogo/CI; missing `noUnusedLocals`/`noUnusedParameters`/`knip` in TS; missing `ruff F401/F841`/vulture in Python; `scripts/quality/` is orphaned from Bazel/CI. |
| 13 | **Every Bazel target proven used** | `N/A` | `N/A` | `N/A` | Not practised | `N/A` | `N/A` | `bazelisk query` reports 674 rule targets, 657 reachable from root rules, **17 unreachable** (6 hand-written `:sources` filegroups in `tools/deploy*` and `tools/quality*`, 5 macro `*_types` filegroups, 6 macro `oci_image` digest/index targets for recording images). `ci.yml` runs an egress-isolation query, not reachability. | No automated unused-target gate or reviewed allowlist exists in `check.sh`, `prek`, or `ci.yml`. |
| 14 | **Static analysis inventory** | Enforced (strong core, gaps) | Practised (`tsc --strict` only) | Not practised | Enforced (`buildifier`) | Enforced (`shfmt`, `shellcheck`) | Enforced (`buf`, `api-linter`) | Active: 188 Go `nogo` analyzers (39 `TOOLS_NOGO` + 148 `honnef.co/go/tools` + `archcheck`), `gofmt`, `//tools/quality/complexity`, `tsc --strict`, `buf`, `api-linter`, `shfmt`, `shellcheck`, `buildifier`, `actionlint`, `zizmor`, `workflow_policy`, `gitleaks`, `typos`, `coverage_check` (90% floors on 42 Go+TS packages), `go mod tidy -diff`, `pnpm` 14-day/no-script policy. | Zero Python linter/formatter/typechecker/coverage (`ruff`, `mypy`/`pyright`, `rules_python`); zero TS/JS linter (`eslint`, `pnpm audit`); unwired Go security/dep/clone scanners (`govulncheck`, `gosec`, `dupl`, `u1000`, license/SBOM). |

---

## 3. Detailed Measurements by Standard

### 1. `prek` Configuration, Stages, and CI Parity

- **Pin & config**: `prek` v0.5.7 is pinned by SHA-256 in `multitool.lock.json` and installed via `bazelisk run //tools/hooks:install`. `.pre-commit-config.yaml` declares **16 hooks**, all `repo: local` and `language: system`, calling `tools/hooks/run.sh` (which delegates to Bazel targets, never host tools).
- **Automated parity proof**: `//tools/hooks:parity_test` (`tools/hooks/parity_test.sh`) verifies that every hook calls `tools/hooks/run.sh`, every `pre-commit` and `pre-push` gate in `tools/quality/check.sh` has a hook, and `.github/workflows/ci.yml` invokes `bazelisk run //:check`, `bazelisk test //...`, and `bazelisk coverage`.

#### Every hook in `.pre-commit-config.yaml`

| Stage | Hook ID | Runner command | Underlying check / tool | File filter / scope |
| --- | --- | --- | --- | --- |
| `pre-commit` | `shell-format` | `tools/hooks/run.sh gate shell-format` | `shfmt -d -i 2 -ci` (v3.14.1) | `\.sh$` |
| `pre-commit` | `shell-lint` | `tools/hooks/run.sh gate shell-lint` | `shellcheck -S warning` (v0.11.0) | `\.sh$` |
| `pre-commit` | `buildifier` | `tools/hooks/run.sh buildifier` | `bazel test //:buildifier_test` (`buildifier_prebuilt` 10.1.0) | `(BUILD\.bazel\|MODULE\.bazel\|\.bzl)$` |
| `pre-commit` | `proto-format` | `tools/hooks/run.sh gate proto-format` | `buf format --exit-code --diff` (v1.74.0) | `\.proto$` |
| `pre-commit` | `merge-markers` | `tools/hooks/run.sh gate merge-markers` | `grep` conflict markers | all staged |
| `pre-commit` | `secrets` | `tools/hooks/run.sh gate secrets` | `gitleaks git --staged --redact` (v8.30.1) | staged diff |
| `pre-commit` | `spelling` | `tools/hooks/run.sh gate spelling` | `typos --config _typos.toml` (v1.51.1) | all staged (excl. `.gpg`) |
| `pre-commit` | `no-dockerfile` | `tools/hooks/run.sh gate no-dockerfile` | index scan banning `*dockerfile*`/`*containerfile*` (excl. `.md`) | whole index |
| `pre-commit` | `suppressions` | `tools/hooks/run.sh gate suppressions` | regex + TOML allowlist scan vs `tools/quality/suppression_allowlist.txt` | `\.(go\|proto\|sh\|bzl\|bazel\|ya?ml)$` *(note: `check.sh:158` also scans `.toml`/`.shellcheckrc`)* |
| `pre-commit` | `go-format` | `tools/hooks/run.sh gate go-format` | `gofmt -l` (Go 1.26.10 SDK) | `\.go$` |
| `pre-commit` | `complexity` | `tools/hooks/run.sh gate complexity` | `//tools/quality/complexity -over 10` | `\.go$` (prod only) |
| `commit-msg` | `commit-message` | `tools/hooks/run.sh commit-msg` | `tools/hooks/commit_msg.sh` (`type(scope): subject`, ≤72, blank line 2, 100-col wrap, no secrets) | commit message file |
| `pre-push` | `lockfile-drift` | `tools/hooks/run.sh drift` | `bazelisk mod deps --lockfile_mode=error` + `go mod tidy -e -diff` | whole tree |
| `pre-push` | `workflow-policy` | `tools/hooks/run.sh gates actionlint zizmor workflow-efficiency` | `actionlint` v1.7.12, `zizmor` v1.31.1, `//tools/quality/workflow_policy` | `.github/workflows/` |
| `pre-push` | `proto-compat` | `tools/hooks/run.sh proto-compat` | `buf lint`, `api-linter` v2.4.0, `buf breaking --against <upstream>` | `proto/` |
| `pre-push` | `affected-tests` | `tools/hooks/run.sh affected-tests` | `bazel test` on `rdeps` of changed packages since upstream | non-manual affected |

#### Parity gaps (CI vs `prek`)

- **Runs in CI (`.github/workflows/ci.yml`), NOT in `prek`**:
  1. Whole-history `gitleaks git` scan (vs staged diff in `pre-commit`).
  2. Default-target egress-isolation query (`bazelisk query 'allpaths(...)'` banning `@worker`, Debian/distroless pulls outside `manual`).
  3. Full `bazelisk test //... //infra/image:image_test` (including manual OCI layout inspection).
  4. Recording publisher and recording poller Docker image smoke tests (`recording_publisher_smoke.sh`, `recording_poller_smoke.sh`).
  5. Synthetic board/CLI/film-scenes/hosted-story demo recording and verification (`tools/demo-recording/*.py`).
  6. Full `bazelisk coverage --combined_report=lcov //...` and `//:coverage.check` against `tools/quality/package_coverage_floors.json` (42 packages, 90.0% floor).
  7. Credential-absence verification step (`No credential reached this job`).
- **Runs in `prek`, NOT in CI**:
  1. `commit-message` hook (`tools/hooks/commit_msg.sh`) — CI does not validate PR commit messages.
  2. `affected-tests` subset query (CI runs full `bazelisk test //...`).
- **Concrete drift found**:
  1. `.pre-commit-config.yaml:75` labels the hook `complexity (cognitive <= 15)` even though `tools/quality/check.sh:53,225` enforces `<= 10`.
  2. `.pre-commit-config.yaml:68` filters `suppressions` to `\.(go|proto|sh|bzl|bazel|ya?ml)$`, omitting `.toml` and `.shellcheckrc`, whereas `tools/quality/check.sh:158` checks `.toml` and `.shellcheckrc` too (meaning a staged `.toml` suppression escapes `pre-commit` and only fails in CI).
  3. CI runs `bazelisk run //:check` directly rather than running `prek run --all-files` as a required job.

---

### 2. Arrange-Act-Assert (AAA) Structure

| Language | Total test cases | Explicit AAA comments | Pure non-interleaved AAA phase structure | Multi-phase / interleaved / single-statement | Enforcement gate |
| --- | ---: | ---: | ---: | ---: | --- |
| **Go** | 1,330 `Test*` funcs (incl. 473 `t.Run` subtests) | 900 (67.7%) | 567 (42.6%) | 763 (57.4%; includes multi-step E2E & table loops) | None |
| **TypeScript / JS** | 29 (`2` TS unit files with 5 runtime cases + `27` Playwright tests across 3 `.spec.mjs` files) | 6 (20.7%; 100% of TS unit files `errors.test.ts` and `transport.test.ts`) | 6 (20.7%) | 23 (79.3%; multi-step Playwright journeys) | None |
| **Python** | 74 `test_*` methods (11 `unittest.TestCase` classes) | 2 (2.7%) | 36 (48.6%) | 38 (51.4%) | None |
| **Shell** | 10 `*_test.sh` scripts | 0 | 0 (shell harnesses invoking Go/Python/CLI binaries) | 10 | None |

**Gap**: AAA is widely practiced in Go and TS unit tests by convention, but unenforced everywhere. Interleaved act-assert-act sequences are common in Go integration tests (`internal/e2e/*`, `core/localjobs_test.go`, `core/podmanjobs_test.go`), Python tests (`tools/demo-recording/test_*.py`), and Playwright specs.

---

### 3. One Assertion per Test Case

| Language | Total test cases | Exactly 1 assertion | > 1 assertions | 0 direct assertions (delegated to helper / `rapid`) | Composite comparisons (`cmp.Diff` / `proto.Equal` / `DeepEqual`) | Enforcement gate |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| **Go** | 1,330 `Test*` | 380 (28.6%) | 889 (66.8%) | 61 (4.6%) | 38 tests | None |
| **TypeScript / JS** | 29 `test(...)` | 1 (3.4%) | 28 (96.6%; range 2–15, e.g., `transport.test.ts`: 8, `board.spec.mjs`: up to 15) | 0 | 0 | None (no ESLint `max-expects`) |
| **Python** | 74 `test_*` | 10 (13.5%) | 57 (77.0%) | 7 (9.5%; helper assertions / exit-code checks) | 0 (`assertEqual` on dicts/lists used ad hoc) | None |
| **Shell** | 10 scripts | 0 | 10 | 0 | 0 | None |

**Gap**: Neither ESLint (`vitest/max-expects` / `playwright/max-expects`), Ruff/AST checks, nor a Go analyzer enforces single-assertion discipline or composite-matcher consolidation. Note that Go's idiomatic `if err != nil { t.Fatalf(...) }` error guard before the behavioral assertion accounts for a substantial portion of 2-assertion Go tests (covered under the Idiom Rule below).

---

### 4. Property-Based Testing

- **Go (`pgregory.net/rapid` v1.2.0)**: Practised strongly in core domain packages — **45 `rapid.Check` tests across 24 test files covering 20 of 41 real production packages**:
  - Covered packages (20): `cmd/controller`, `cmd/factoryctl`, `cmd/launcher`, `cmd/publisher`, `internal/batch`, `internal/controller`, `internal/credentials`, `internal/feedback`, `internal/fixture`, `internal/gcp`, `internal/github`, `internal/intake`, `internal/preflight`, `internal/protocol`, `internal/publisher`, `internal/review`, `internal/store`, `tools/deploy`, `tools/quality`, `tools/quality/workflow_policy`.
  - Notable pure functions, parsers, encoders, state machines, and policy checks with **zero** property tests:
    - `internal/runner` (`allowlist.go`, `gates.go`, `preflight.go` — target policy & gate-definition path derivation)
    - `internal/trustedrepo` (`trustedrepo.go` — packed-ref/path/symlink validation)
    - `internal/procrun` (`procrun.go`, `cgroup.go` — `/proc` stat parser, cgroup path/containment validation, env scrubber)
    - `internal/board` (`collector.go`, `config.go`, `server.go` — board state projection and freshness classification)
    - `internal/telemetry` (`allowlist.go`, `audit.go`, `config.go` — attribute allowlist & config parser)
    - `core` (`auth.go`, `lock.go`, `localjobs.go`, `podmanjobs.go` — attempt state machine & capability path checks)
    - `tools/quality/complexity` (`complexity.go` — AST cognitive complexity calculator)
    - `tools/deploy/ociimage` & `tools/deploy/staticelf` — OCI layer/ELF dependency parsers
    - `tools/demo-recording/media` (`compose.go`, `draw.go`, `media.go` — asciicast parser & frame encoder)
    - `tools/go/archcheck` (`analyzer.go` — AST policy analyzer)
- **TypeScript (`fast-check`)**: **Not practised** (0 tests; not in `package.json`). Pure functions lacking property tests: `web/client/errors.ts:failureMessage` (sanitization invariant across arbitrary error payloads/codes) and `web/app/useBoard.ts` refresh-interval normalization.
- **Python (`hypothesis`)**: **Not practised** (0 tests; no `rules_python`/dependency management). Pure parsers/validators/renderers lacking property tests: `tools/demo-recording/evidence_schema.py:validate`, `comment_renderer.py:render`, `verify.py:validate_cast`, `hosted.py:validate_wire_receipt`, `scripts/quality/controls.py:parse`/`database`/`mutation_score`.

---

### 5. Parameterized Test Cases

- **Go**: **178** table-driven tests (`for ... t.Run`) across 1,330 `Test*` functions. AST prefix clustering found **59 non-table test groups** (≥3 single-case functions in the same file sharing a 2-token `TestXxxYyy` prefix that primarily vary input/error fixtures), including:
  - `core/localjobs_test.go`: `TestLocalJobs*` (26 separate functions), `TestRestartQuarantines*` (5), `TestRecoveryQuarantines*` (4), `TestReserveAttempt*` (4)
  - `internal/preflight/preflight_test.go`: `TestSF_*` (26 separate functions testing Markdown/YAML parser edge cases)
  - `core/podmanjobs_test.go`: `TestPodmanCleanup*` (14), `TestPodmanRestart*` (9), `TestPodmanCreate*` (4), `TestPodmanFailure*` (4), `TestPodmanReconcile*` (4)
  - `internal/trustedrepo/trustedrepo_test.go`: `TestTrustedRepo_*` (12)
  - `internal/intake/intake_test.go`: `TestAdmitWith*` (8), `TestIntakeAdmit_*` (5)
  - `internal/runner/preflight_test.go`: `TestTargetAdmission_*` (8), `TestVerifyTarget*` (5)
  - `tools/quality/complexity/complexity_test.go`: `TestRealMain_*` (7), `TestCollectFiles_*` (4)
- **TypeScript / JS**: `web/client/errors.test.ts` parameterizes 4 error codes via `for (const [code, text] of ...)`; Playwright specs use 2 loops; **0** `.each` calls; no ESLint rule (`prefer-each`).
- **Python**: **11** `self.subTest(...)` calls across 74 test methods; **0** `pytest.mark.parametrize` (suite uses `unittest` exclusively).

---

### 6. Test Grouping and Shared Fixtures

- **Go**: **473** `t.Run` subtests across 1,330 `Test*` functions; **0** `TestMain` functions (shared fixtures are constructed per test via package helpers like `newTestStore`, `newHarness`, etc.).
- **TypeScript / JS**: **0** `describe` or `test.describe` blocks across all 5 test files (`web/client/errors.test.ts`, `web/client/transport.test.ts`, `web/e2e/board.spec.mjs`, `web/e2e/film_scenes.spec.mjs`, `web/e2e/hosted_story.spec.mjs`). Playwright specs launch/share fixtures via `web/e2e/stack.mjs` per test.
- **Python**: **11** `unittest.TestCase` classes grouping all **74** `test_*` methods (**0** bare top-level test functions), with **9** `setUp`/`tearDown` fixture lifecycle methods.

---

### 7. Enums vs Strings, Booleans, and Magic Numbers + Exhaustive Switches

- **Protobuf**: **18 enums** across 10 `.proto` files; **18/18** define `<NAME>_UNSPECIFIED = 0` (enforced by `buf lint` `STANDARD` + `api-linter`). However, **7 stringly-typed status/mode fields** exist in proto messages:
  - `proto/selamy/factory/v1/board_service.proto`: `mode`, `status` (×2), `worker_status`
  - `proto/selamy/factory/v1/operating.proto`: `status` (×2)
  - `proto/selamy/factory/v1/story_evidence.proto`: `status`
- **Go**:
  - **40** stringly-typed struct fields named `status`, `state`, `kind`, `type`, `mode`, `phase`, `outcome`, `verdict`, `role`, `stage`, `reason`, or `action` (e.g., `core/localjobs.go:36 localAttemptRecord.State`, `core/podmanjobs.go:88 podmanRecord.State`, `internal/board/server.go:89 card.Status`, `internal/board/server.go:96 page.Mode`, `cmd/launcher/launcher.go:94,104 Outcome`, `internal/controller/observe.go:40 Manifest.Outcome`, `tools/demo-recording/media/compose.go:27 editorialChapter.Kind`).
  - **20 `bool` parameters** across **19** prod functions (e.g., `internal/github/rest.go:469 SetReady`, `internal/review/triage.go:145 Outcome`, `internal/telemetry/runtime.go:172 EndOK`, `core/service.go:69 openPersistentService`, `core/podmanjobs.go:273 rollbackSetup`, `cmd/launcher/preflight.go:150 verifyCommitPins`).
  - **57** numeric comparisons against literals outside `{-1, 0, 1, 2}`.
  - **105** `switch` statements in prod code (**73** without `default`); **zero** `exhaustive` enum-switch linter runs in `nogo` or `check.sh`.
- **TypeScript**: `tsconfig.json` enforces `"strict": true` and `"noFallthroughCasesInSwitch": true`. Prod TS has 0 `switch` statements, 0 `never` exhaustiveness checks, and 0 `boolean` parameters.
- **Python**: **0** `enum` imports across all 15 prod files (all statuses/modes/states are raw strings), **4** `bool` parameters across 4 functions, and **30** `PLR2004` magic-value comparisons reported by `ruff`.

---

### 8. Lookup Tables / Dictionaries / Interfaces vs Branching

- **Go**: **0** `if`/`else if` chains of length ≥ 3 in prod code, but **36** `switch` statements with ≥ 4 cases. Longest chains:
  1. `internal/fixture/scope.go:648` — `switch lower` (**18** cases; reserved Windows device-name check — ideal `map[string]struct{}` lookup table)
  2. `tools/go/archcheck/analyzer.go:190` — `switch name` (**11** cases; procrun constructor allowlist — ideal `map[string]string` package map)
  3. `bff/testfixture/scenes.go:51` — `switch scene` (**10** cases; synthetic fixture scene selector — ideal `map[string]func() ...` dispatch table)
  4. `internal/controller/controller.go:128` — tagless validation `switch` (**7** cases)
  5. `internal/credentials/credentials.go:259` — tagless validation `switch` (**7** cases)
  6. `internal/credentials/credentials.go:215`, `internal/github/rest.go:691`, `internal/intake/intake.go:112`, `internal/publisher/publisher.go:150` — tagless `switch` (**6** cases each)
  7. `cmd/factoryctl/main.go:245`, `tools/demo-recording/media/media.go:60` — CLI subcommand `switch args[...]` (**5** cases each)
- **TypeScript**: `web/client/errors.ts:3-11` already implements the standard (`const messages: Partial<Record<Code, string>>` lookup table). Zero branching chains in prod TS.
- **Python**: 1 `if`/`elif` chain ≥ 3 (`tools/demo-recording/verify.py:252`), plus dense sequential `if` validation/dispatch blocks in `tools/demo-recording/app_writer.py:278 publish` (43 cyclomatic) and `tools/demo-recording/evidence_schema.py:68 validate` (42 cyclomatic).

---

### 9. Early Return, Guard Clauses, No `else` After `return`, and Nesting Depth

- **Go**: Strong baseline discipline driven indirectly by cognitive complexity ≤ 10, but **no dedicated `revive` (`indent-error-flow`) or `nestif` gate**:
  - **Nesting depth**: **0** of 1,661 real prod functions exceed depth 3 (max observed depth is 3, e.g., `tools/deploy/ociimage/ociimage.go:159 (*Image).resolve`, `tools/deploy/ociimage/check.go:204 layerProblems`, `tools/go/archcheck/analyzer.go:396 checkProcrunShellArgs`, `internal/credentials/credentials.go:577 (*Preparer).Cleanup`).
  - **`else` after `return`/`break`/`continue`**: **8** occurrences across **7** functions:
    - `core/localjobs.go:336` (`Create`), `core/localjobs.go:405` (`ensureReservationPathsFree`)
    - `core/podmanjobs.go:309` (`Create`)
    - `internal/feedback/ingest.go:51` (`Ingest`)
    - `internal/intake/keyed.go:218` (`finishAdmission`), `internal/intake/keyed.go:227` (`finishActivation`)
    - `internal/publisher/publisher.go:375,384` (`casPilot`, ×2)
- **TypeScript**: **0** `else` after `return`; max nesting depth 2 (`web/app/useBoard.ts`). No ESLint gate (`no-else-return`, `max-depth`).
- **Python**: **0** `else` after `return`, but **9** prod functions exceed nesting depth 3, including **2** at depth 5:
  - Depth 5: `tools/demo-recording/cli.py:437 run_recording`, `tools/demo-recording/app_run.py:441 _unpack`
  - Depth 4: `tools/demo-recording/pack_recordings.py:31 pack`, `tools/demo-recording/hosted.py:283 verify_hosted_archive`, `tools/demo-recording/export_board.py:35 export`, `tools/demo-recording/cli.py:227 _drain_pty`, `tools/demo-recording/cli.py:196 start_daemon`, `tools/demo-recording/app_run.py:481 load_run`, `tools/demo-recording/app_run.py:102 GitHubAPI.request`

---

### 10. Cyclomatic and Cognitive Complexity Ceilings

- **Ceilings currently in force**:
  - **Go**: Cognitive complexity **≤ 10** on **changed** non-test Go files via `//tools/quality/complexity` (in-repo Go AST implementation matching `gocognit` v1.3.0), wired into `check.sh` and `prek`. Inherited functions above 10 are listed in `tools/quality/complexity_initial_baseline.txt` (14 entries), **but `check_initial_complexity` only executes on a root commit** (`check.sh:205,221`). As a result, untouched files above 10 are never re-checked, and 1 baseline entry (`16 tools/quality/coverage.go Violations`) is already stale (measured at **0** today after refactoring into helpers). **No cyclomatic complexity ceiling is enforced.**
  - **TypeScript / JS**: **None** (no ESLint `complexity` or `sonarjs/cognitive-complexity`). All 5 prod TS files are small (`web/app/App.tsx`, `useBoard.ts`, `main.tsx`, `web/client/errors.ts`, `transport.ts`: max cyclomatic 6, max cognitive ≤ 5).
  - **Python**: **None** (no `ruff C901`, `complexipy`, or `radon` gate). **23 of 114** prod Python functions exceed cognitive 10 (`complexipy`), and **17** exceed cyclomatic 10 (`radon cc`).
  - **Shell / Starlark**: **None**.

#### Counts over ceiling (> 10) across production code

| Language | Tool(s) used for measurement | Prod funcs | Cognitive > 10 | Cyclomatic > 10 | Cyclomatic > 15 |
| --- | --- | ---: | ---: | ---: | ---: |
| **Go** | `//tools/quality/complexity` (cognitive), Go AST `gocyclo`-equivalent (cyclomatic) | 1,661 | **13** (max 17) | **35** (max 17) | **2** |
| **Python** | `complexipy` (cognitive), `radon cc` (cyclomatic) | 114 / 139* | **23** (max 49) | **17** (max 43) | **7** |
| **TypeScript** | Manual AST inspection of all 5 prod files | 10 | **0** (max 5) | **0** (max 6) | **0** |

*\*`complexipy` reports 114 non-trivial functions (excluding zero-complexity 1-liners); Python `ast` counts 139 `def` declarations.*

#### Top 10 worst functions across the entire repository (ranked by max of cognitive / cyclomatic)

| Rank | Lang | File & Line | Function | Cognitive | Cyclomatic | Gated? |
| ---: | --- | --- | --- | ---: | ---: | --- |
| 1 | Python | `tools/demo-recording/app_writer.py:278` | `publish` | **49** | **43** | No |
| 2 | Python | `tools/demo-recording/evidence_schema.py:68` | `validate` | **49** | **42** | No |
| 3 | Python | `tools/demo-recording/app_run.py:202` | `_native_binding` | **18** | **34** | No |
| 4 | Python | `tools/demo-recording/hosted.py:283` | `verify_hosted_archive` | **26** | **16** | No |
| 5 | Python | `tools/demo-recording/app_run.py:441` | `_unpack` | **23** | **17** | No |
| 6 | Python | `scripts/quality/go_test_driver.py:10` | `main` | **19** | **23** | No |
| 7 | Python | `tools/demo-recording/app_run.py:481` | `load_run` | **19** | **20** | No |
| 8 | Python | `scripts/quality/controls.py:286` | `mutation` | **18** | **18** | No |
| 9 | Python | `scripts/quality/controls.py:140` | `database` | **13** | **18** | No |
| 10 | Python | `tools/demo-recording/pack_recordings.py:31` | `pack` | **18** | **12** | No |

#### Top 10 worst Go production functions (cognitive and cyclomatic)

| Rank | Go — Worst Cognitive (`//tools/quality/complexity`) | Cog | Cyc | Go — Worst Cyclomatic (Go AST) | Cyc |
| ---: | --- | ---: | ---: | --- | ---: |
| 1 | `internal/github/objects.go:57` `writeDir` | **17** | 12 | `internal/fixture/scope.go:690` `validateScopeCharacters` | **17** |
| 2 | `tools/deploy/ociimage/check.go:204` `layerProblems` | **15** | 10 | `internal/controller/controller.go:127` `(Config).Validate` | **16** |
| 3 | `internal/publisher/converge.go:54` `(*tick).ingest` | **14** | 9 | `core/auth.go:24` `createAuthToken` | **14** |
| 4 | `tools/deploy/ociimage/ociimage.go:159` `(*Image).resolve` | **14** | 11 | `core/podmanjobs.go:117` `newPodmanJobs` | **14** |
| 5 | `tools/deploy/ociimage/check.go:150` `(*Image).missingLibraries` | **14** | 9 | `internal/credentials/credentials.go:257` `(Input).validate` | **14** |
| 6 | `internal/publisher/converge.go:396` `(*tick).ready` | **13** | 13 | `internal/publisher/converge.go:236` `(*tick).applyReceipt` | **14** |
| 7 | `internal/intake/write.go:118` `activate` | **13** | 9 | `core/localjobs.go:206` `stopRecordedGroup` | **13** |
| 8 | `internal/credentials/credentials.go:577` `(*Preparer).Cleanup` | **13** | 10 | `internal/intake/form.go:188` `headingLineBounds` | **13** |
| 9 | `internal/publisher/converge.go:236` `(*tick).applyReceipt` | **12** | 14 | `internal/publisher/converge.go:396` `(*tick).ready` | **13** |
| 10 | `internal/publisher/publish.go:110` `(*tick).load` | **11** | 13 | `internal/publisher/converge.go:82` `(*tick).reconcileReadiness` | **13** |

*(Additional 3 Go prod functions at cognitive 11: `internal/publisher/publisher.go:366 (*Publisher).casPilot`, `tools/deploy/ociimage/ociimage.go:128 readFiles`, `internal/credentials/credentials.go:527 (*Preparer).signBundle`.)*

---

### 11. Mutation Testing

- **Go**: `scripts/quality/mutation.sh` invokes `scripts/quality/controls.py mutation`, which wraps **Gremlins v0.6.0** with an 80–100% floor and a custom `scripts/quality/go_test_driver.py` guard against Gremlins' `-cpu 1` false-kill bug. However:
  1. Gremlins is **not pinned** in `MODULE.bazel` or `multitool.lock.json`.
  2. `scripts/quality/` has **no `BUILD.bazel`** and is **not referenced** by `.pre-commit-config.yaml`, `tools/quality/check.sh`, or `.github/workflows/ci.yml` (no PR gate and no scheduled workflow).
  3. `scripts/quality/controls.py:238` hardcodes `TARGETS = ('internal/intake', 'internal/budget', 'internal/policy')`, and **neither `internal/budget` nor `internal/policy` exists** in the repository — invoking the script fails immediately with exit `11` (`UNJUDGED: missing mandatory mutation target: internal/budget`).
  4. Recorded as open gap `T039` in `tools/demo-recording/feature_map.py:135`.
- **TypeScript / JS**: **Not practised** (no Stryker config or dependency).
- **Python**: **Not practised** (no `mutmut` / `cosmic-ray` config or dependency).

---

### 12. Dead Code

- **Go**:
  - `go mod tidy -e -diff` runs in `pre-push` (`lockfile-drift`) and CI (`Dependency drift`) to reject unused Go module dependencies.
  - `tools/go/BUILD.bazel` enables 148 `honnef.co/go/tools` analyzers (`simple`, `staticcheck`, `stylecheck`) **but omits `unused/u1000`** (open gap `T037` in `feature_map.py:135`). Neither `u1000` nor `golang.org/x/tools/cmd/deadcode` runs.
  - AST scan confirmed **1 dead unexported production function**: `hasValidScope` in `internal/intake/form.go:73` (0 callers anywhere in prod or tests).
- **TypeScript / JS**:
  - `tsconfig.json` does **not** set `noUnusedLocals` or `noUnusedParameters`, and no `knip` / `ts-prune` / ESLint `no-unused-vars` check runs.
- **Python**:
  - `ruff check --select F401,F841` found **7 unused imports** across 5 files:
    - `tools/demo-recording/gaps.py`: `shutil` (line 8), `typing.Sequence` (line 13)
    - `tools/demo-recording/test_gaps.py`: `json` (line 3)
    - `tools/demo-recording/test_hosted.py`: `os` (line 4)
    - `tools/demo-recording/test_verify.py`: `struct` (line 6), `sys` (line 7), `zlib` (line 10)
  - The entire `scripts/quality/` directory (6 tracked code/script files, 742 lines) is unwired from Bazel, `prek`, and CI.
- **Starlark / Bazel**: **6** unreferenced hand-written `filegroup(name = "sources", ...)` targets remain (see Row 13).

---

### 13. Bazel Target Reachability

- **Gate in force**: **None.** `.github/workflows/ci.yml:86-92` runs a `bazelisk query` egress-isolation check (`allpaths` ensuring non-manual targets do not pull `@worker` or base OCI images), but there is **no unused-target reachability gate** and no versioned allowlist.
- **Empirical measurement** (`bazelisk query 'kind(".* rule", //...)'` vs `deps` of all test, binary, `oci_image`, `oci_push`, `oci_load`, `alias`, `buildifier`, `//:all`, `//tools/hooks:all`, and `//infra/image:{images,digests,*_tarball}` roots):
  - **674** total rule targets; **657** reachable; **17 unreachable**:
    1. **6 dead hand-written `filegroup` targets** (left over after commit `203b1f5` removed others):
       - `//tools/deploy:sources`
       - `//tools/deploy/ociimage:sources`
       - `//tools/deploy/staticelf:sources`
       - `//tools/quality:sources`
       - `//tools/quality/complexity:sources`
       - `//tools/quality/coverage_check:sources`
    2. **5 macro-generated TypeScript type `filegroup` targets** (`ts_project` / `factory_generate`):
       - `//proto/google/api:annotations_ts_types`
       - `//proto/selamy/factory/v1:board_ts_types`
       - `//web/app:app_types`
       - `//web/client:client_types`
       - `//web/client:client_test_types`
    3. **6 macro-generated `oci_image` digest/index targets** (because `//infra/image:digests` lists only controller, publisher, and worker, omitting the two recording images):
       - `//infra/image:recording_poller_image.digest`, `:recording_poller_image_index_json`, `:recording_poller_image_index_json_cp`
       - `//infra/image:recording_publisher_image.digest`, `:recording_publisher_image_index_json`, `:recording_publisher_image_index_json_cp`

---

### 14. Static Analysis Inventory

#### Currently running analyzers

| Category | Tool & pinned version | Scope | Config / target | Where it runs |
| --- | --- | --- | --- | --- |
| **Go compiler + vet** | `rules_go` `TOOLS_NOGO` (39 active `x/tools` passes, Go 1.26.10) | All Go builds & tests | `tools/go/BUILD.bazel` (`go_quality_nogo`) | Every `bazel build`/`test`, `pre-push`, CI |
| **Go staticcheck** | `honnef.co/go/tools` v0.8.1 (148 passes: 35 `S*`, 95 `SA*`, 18 `ST*`) | All Go builds & tests | `tools/go/BUILD.bazel` (`go_quality_nogo`) | Every `bazel build`/`test`, `pre-push`, CI |
| **Go architecture boundary** | Custom `//tools/go/archcheck:analyzer` (subprocess, git, env, kill isolation) | All Go prod packages | `tools/go/archcheck/analyzer.go` | Every `bazel build`/`test`, `pre-push`, CI |
| **Go formatting** | `gofmt` (Go 1.26.10 SDK) | `*.go` | `tools/quality/check.sh` (`go-format`) | `pre-commit`, `//:check`, CI |
| **Go cognitive complexity** | `//tools/quality/complexity` (`gocognit` v1.3.0 semantics, ceiling ≤ 10) | Changed prod `*.go` | `tools/quality/check.sh` (`complexity`) | `pre-commit`, `//:check`, CI |
| **Go module hygiene** | `go mod tidy -e -diff` + `bazelisk mod deps --lockfile_mode=error` | `go.mod`, `go.sum`, `MODULE.bazel.lock` | `tools/hooks/run.sh`, `ci.yml` | `pre-push`, CI |
| **TypeScript type checker** | `tsc` v6.0.3 (`strict`, `noUncheckedIndexedAccess`, `noImplicitOverride`, `noFallthroughCasesInSwitch`, `verbatimModuleSyntax`, `skipLibCheck: false`) | `web/app`, `web/client` | `tsconfig.json`, `aspect_rules_ts` | Every `bazel build`/`test`, CI |
| **npm supply chain** | `pnpm` policy (`minimumReleaseAge: 20160` [14d], `onlyBuiltDependencies: []`) | `pnpm-lock.yaml` | `pnpm-workspace.yaml` | Dependency resolution |
| **Protobuf lint & compat** | `buf` v1.74.0 (`format`, `lint` `STANDARD`, `breaking` `FILE`) + `api-linter` v2.4.0 | `proto/**/*.proto` | `buf.yaml`, `api-linter.yaml` | `pre-commit`/`pre-push`, `//:check`, CI |
| **Shell format & lint** | `shfmt` v3.14.1 (`-i 2 -ci`) + `shellcheck` v0.11.0 (`-S warning`) | `*.sh` | `tools/quality/check.sh` | `pre-commit`, `//:check`, CI |
| **Starlark format & lint** | `buildifier` (`buildifier_prebuilt` 10.1.0, `lint_mode = "warn"`) | `BUILD.bazel`, `MODULE.bazel`, `*.bzl` | `BUILD.bazel` (`//:buildifier_test`) | `pre-commit`, `bazel test //...`, CI |
| **Workflow lint & security** | `actionlint` v1.7.12 + `zizmor` v1.31.1 (`--min-severity low`) + `//tools/quality/workflow_policy` | `.github/workflows/*.yml` | `.github/actionlint.yaml`, `workflow_policy_baseline.txt` | `pre-push`, `//:check`, CI |
| **Secrets scanning** | `gitleaks` v8.30.1 | Staged diff (`pre-commit`) / full history (CI) | `.gitleaks.toml` | `pre-commit`, `//:check`, CI |
| **Spelling** | `typos` v1.51.1 | All tracked non-binary files | `_typos.toml` | `pre-commit`, `//:check`, CI |
| **Policy & hygiene gates** | `merge-markers`, `no-dockerfile`, `suppressions` allowlist | Tracked files | `tools/quality/check.sh`, `suppression_allowlist.txt` | `pre-commit`, `//:check`, CI |
| **Coverage ratchet** | `//tools/quality/coverage_check` (90.0% floor, monotonic non-decreasing) | 40 Go packages + `web/app` + `web/client` | `tools/quality/package_coverage_floors.json` | CI (`Coverage ratchet`) |
| **OCI & ELF verification** | `//infra/image:image_test` (`go-containerregistry` + `//tools/deploy/ociimage`) | 5 OCI images | `infra/image/image_test.go` | CI (`Build and test`) |

#### Analyzers available for these languages that do NOT run (with recommendations)

| Language / Domain | Missing analyzer | Recommendation |
| --- | --- | --- |
| **Go** | `staticcheck` `unused/u1000` & `deadcode` | Add `@co_honnef_go_tools//unused` (or `golangci-lint` `unused`) to close `T037` and catch dead symbols like `hasValidScope`. |
| **Go** | `gocyclo`, `nestif`, `exhaustive`, `revive` (`early-return`, `flag-parameter`), `gosec` | Wire via pinned `golangci-lint` or `nogo` analyzers (ratchet current 35 cyclomatic > 10 and 8 else-after-return). |
| **Go** | `govulncheck` (binary/symbol CVE audit) & `dupl` (clone detection) | Pin binaries in `multitool.lock.json`/Bazel and wire existing `scripts/quality/{vulncheck,duplication}.sh` adapters into CI (closes `T040`, `T062`). |
| **Go** | Gremlins mutation testing | Fix `TARGETS` in `scripts/quality/controls.py` to real packages (`internal/protocol`, `internal/intake`, `internal/review`, `internal/publisher`), pin Gremlins, and run scheduled + PR-diff mutation checks (closes `T039`). |
| **Python** | `ruff` (lint + format + `C901`, `PLR`, `PT`, `S`, `SIM`, `RET`, `F401`), `complexipy`, `mypy` or `pyright`, `hypothesis`, `mutmut`, coverage | Either consolidate runtime Python (`tools/demo-recording/app_*.py`) into Go (see Row 113 review) or adopt hermetic `rules_python` + pinned `ruff`, `mypy --strict`, `complexipy` ratchet, and Python coverage floors. |
| **TypeScript / JS** | `eslint` (`complexity`, `sonarjs/cognitive-complexity`, `max-expects`, `prefer-each`, `no-else-return`, `@typescript-eslint`), `tsc` `noUnusedLocals`/`noUnusedParameters`, `knip`, `pnpm audit`, `fast-check`, `Stryker` | Enable `noUnusedLocals`/`noUnusedParameters` in `tsconfig.json`; add pinned ESLint + Playwright/Node test lint rules and `pnpm audit` in `check.sh` / CI. |
| **Supply chain / License** | License scanner & SBOM (`go-licenses` / `syft` / `osv-scanner`) | Add pinned license/SBOM generation and CVE scan across Go modules, npm packages, and Debian snapshot packages in `MODULE.bazel` (closes `T051`). |
| **Bazel / Starlark** | Unused-target reachability gate | Add a `bazelisk query` reachability check in `check.sh` / CI with a reviewed, shrinking allowlist after deleting the 6 dead `:sources` filegroups. |

---

## 4. Idiom Rule Exceptions

Where a language idiom conflicts with a literal mechanical counter, this repository applies the rule in its idiomatic form rather than contorting code:

1. **Go `if err != nil` error handling** (Rows 3, 9, 10):
   - Guarding `if err != nil { t.Fatalf(...) }` immediately before a test's behavioral assertion does **not** count as a second behavioral assertion under Row 3.
   - Sequential flat `if err != nil { return err }` guard clauses satisfy Row 9 (early return) and do not increase nesting depth; cognitive complexity (`//tools/quality/complexity`) already scores them at +1 each rather than penalizing nesting.
2. **Go table-driven subtests instead of test classes** (Rows 5, 6):
   - Go has no test classes; `TestXxx(t *testing.T)` with a slice/map of named `cases` iterating `t.Run(tc.name, func(t *testing.T) { ... })` is the idiomatic equivalent of JUnit nested classes / `describe` + `test.each`.
3. **One logical assertion expressed as one composite comparison** (Row 3):
   - Checking a structured result (e.g., a protobuf message, struct, or slice) with a single `cmp.Diff(want, got)` or `proto.Equal(want, got)` counts as **one** assertion rather than N field-by-field assertions.
4. **Go tagless validation `switch` vs lookup tables** (Row 8):
   - A flat `switch { case cfg.A == "": ...; case cfg.B <= 0: ... }` constructor validator is idiomatic Go and avoids `else if` nesting; it should remain exempt from lookup-table replacement while still obeying complexity ceilings (splitting independent field groups into helpers when cyclomatic > 10).
5. **Protobuf `_UNSPECIFIED = 0` sentinel** (Row 7):
   - Every Protobuf enum defines `*_UNSPECIFIED = 0` per AIP-126 / `buf lint` `STANDARD`; exhaustive Go switches over generated Protobuf enums must explicitly handle (or reject) the `_UNSPECIFIED` zero value.

---

## 5. Top 3 Gaps That Matter Most (Part 2 Priority)

1. **Python is completely ungated and runs on the host toolchain (Rows 1, 10, 12, 14)**: 5,747 lines of Python — including production code shipped inside `recording_publisher_image` — have zero Bazel hermetic toolchain (`rules_python`), zero linter (`ruff`), zero type checker, zero coverage floor, and the **10 worst complexity functions in the entire repository** (peaking at **cognitive 49 / cyclomatic 43** in `tools/demo-recording/app_writer.py:publish` and `evidence_schema.py:validate`).
2. **Mutation testing, dead-code detection (`U1000`), and vulnerability/duplication controls are unwired or broken (Rows 11, 12, 14)**: `scripts/quality/{mutation,vulncheck,duplication}.sh` are orphaned outside Bazel/CI, `controls.py` references non-existent packages (`internal/budget`, `internal/policy`) and fails `UNJUDGED`, `tools/go/BUILD.bazel` omits `unused/u1000` (leaving dead code like `internal/intake/form.go:73 hasValidScope`), and 6 unreferenced `:sources` Bazel targets linger with no reachability gate.
3. **Go & TS static/test-structure enforcement gaps (Rows 1, 3, 7, 10, 14)**: Go lacks a cyclomatic complexity gate (35 prod functions > 10), `exhaustive` enum-switch checking (73/105 switches without `default`), and `revive` early-return checks (8 `else`-after-`return` sites), while its inherited complexity baseline (`complexity_initial_baseline.txt`) is not enforced on ordinary commits; TypeScript has zero ESLint/test-structure rules (`max-expects`, `describe` grouping, `noUnusedLocals`).
