# internal/runner

**Purpose.** Deterministic admission check, fail-closed preflight verification,
and single-worker Cloud Batch pilot execution controls. It enforces that any
target repository checkout verified by a Batch worker is in the reviewed
factory-owned allowlist with a pinned 40-hex commit SHA, carries a valid prek
configuration (`.pre-commit-config.yaml` or `prek.toml`) matching the reviewed
digest, has executable hook runner tooling (`prek` or `pre-commit`) resolved only
from trusted host/image `PATH` with proven version recorded in the attempt manifest
(`RunnerVersion`), and executes factory-owned declared gate commands against the
agent's resulting commit inside the Cloud Batch container.

Preflight admission is wired directly into the attempt step sequence in `cmd/launcher/launcher.go`
and `cmd/launcher/preflight.go` BEFORE any target-repository code (`installHooks`, Bazel) is
executed, failing closed with non-retryable terminal refusal whenever admission fails.
Declared gates execute inside the container against the agent's resulting commit, and
attempt workspaces are automatically measured (`CleanupReceipt`) and cleaned up upon exit.

## Advisory In-Job Gates Contract & Platform Trust Boundary (R18 Contract Change)

- **Untrusted, Advisory In-Job Gates:** In-job gates that execute target-repository toolchains
  against an agent commit necessarily run agent-controlled files. Making in-job gates tamper-proof
  against arbitrary agent payloads is an unbounded target. Therefore, in-job gate results are
  strictly an **untrusted, advisory signal** (`Advisory: true` in `GateExecutionReport` and `AdvisoryGateReport`).
  The Batch job never claims that code is "verified" or "gated".
- **External Merge Eligibility:** The **authoritative** gate is the target repository's protected CI
  running against the published PR, accompanied by the publisher's merge rule (pinned target CI check
  SUCCESS on the reviewed head, a clean review receipt, and policy approval with no pending feedback),
  before any merge is eligible.
- **Definition of WORK Success:** For an `Attempt_KIND_WORK` attempt, success requires:
  1. An admitted, pinned target repository and commit;
  2. The agent successfully produced a non-empty commit (`Artifact.CommitSHA != ""`);
  3. Advisory gate execution results are recorded with exit status and stdout/stderr (failures do not fail WORK);
  4. The publication artifact is prepared with matching commit SHA and directory digest (`ArtifactDigest`).
- **Cheap Tamper-Evidence (Not a Security Boundary):**
  - *Toolchain-Config Protected Set Refusal:* The launcher inspects `git diff-tree` between the base
    and agent commit, refusing any diff that touches build-system control files or gate definitions:
    `tools/bazel`, `.bazelrc*`, `.bazeliskrc`, `.bazelversion`, `.bazelignore`, `WORKSPACE*`,
    `REPO.bazel`, `MODULE.bazel*`, `multitool.lock.json`, `.pre-commit-config.yaml`, `.pre-commit-config.yml`,
    `prek.toml`, `.gitleaks.toml`, `_typos.toml`, `buf.yaml`, `api-linter.yaml`, `go.mod`, `go.sum`,
    `.github/workflows/*`, `tools/hooks/*`, `tools/quality/*`, `scripts/*`, and `ci/*`.
  - *Wrapper Bypass Prevention:* All gate invocations run with `BAZELISK_SKIP_WRAPPER=1` in the
    scrubbed tool environment and job-local environment to prevent `tools/bazel` hijacking.
  - *Git Isolation:* By default, all git commands run with `-c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.commitGraph=false -c core.multiPackIndex=false -c pack.useBitmaps=false --no-replace-objects`
    to isolate against malicious repository configurations, hooks, or object replacements, and to prevent metadata steering
    traversal from agent object directory alternates. Hooks are permitted only when explicitly opted in via `AllowHooks: true`
    (for fixture commits). After an agent runs, no git operations execute inside the agent's clone; objects are accessed via
    the factory-owned trusted store and alternates.
- **Platform Runtime Isolation:** The Cloud Batch task container/VM (`cmd/launcher`
  running in a disposable Batch VM/container with no secrets mounted in child environments)
  is the sole runtime sandbox where target-repository `prek` hooks and declared gate
  commands execute.
- **Untrusted-PR Trust Boundary & Fresh Object Materialization:**
  - *Fresh Object-Materialized Gating Directory:* Declared gates execute inside a fresh directory
    materialized solely from git objects, never in the agent's live clone, index, or config.
  - *Base Definition Overlay:* Gate definitions (`.pre-commit-config.yaml`, hook scripts, tools)
    are derived from the trusted base commit and overlaid into the clean gating tree.
  - *Clean Worktree & Diff Enforcement:* Pre-gate check confirms `git status --porcelain --ignored`
    is clean, and `git --no-replace-objects diff-tree` refuses any agent commit that modified
    gate-defining files.
  - *Origin/Main Reference:* Fresh gating clone sets `refs/remotes/origin/main` to `policy.PinnedCommit`
    (or base commit when descendants are allowed) so branch-diff checks (like `affected-tests`) diff strictly against the trusted base commit.
  - *Config SHA256 Verification:* Target pre-commit configuration hash is checked against
    the factory-reviewed `ConfigSHA256` pin (required for all allowlisted policies).
- **Cancellation & Isolation Lifecycle:**
  - *Process Signal Trapping:* Launcher traps OS signals (`SIGTERM`, `SIGINT`) via context
    cancellation. Cleanup runs deterministically on success, failure, and cancellation
    before uploading the final attempt manifest with an emergency timeout reserve.
  - *Attempt-Local Storage & Tool Caches:* `HOME`, `XDG_CACHE_HOME`, `GOCACHE`, and `GOMODCACHE`
    are redirected into the job-local attempt directory under `a.root`, guaranteeing complete
    isolation and cleanup without host disk leakage. Bazel daemons are shut down (`bazel shutdown`)
    inside the gating directory and directories chmoded `0700` before removal so read-only 0555 caches remove cleanly.
  - *Verified Cleanup Receipt:* Manifest records `CleanupReceipt` capturing cleanup outcome,
    attempt-local bytes removed, and estimated execution cost based on the machine type rate.
- **Factory-Owned Declared Gate Execution:** Gate credit never comes from static AST
  or reachability analysis of arbitrary target-repository shell scripts. A factory-owned,
  reviewed declared gate-command list for each admitted target is executed inside the
  disposable Cloud Batch task container against the launcher's pinned clone after the agent
  commits. Gate credit is the recorded per-command exit status, commit/tree SHAs, and
  a collision-free framed artifact digest in `GateExecutionReport`.
- **Required GateReport and Artifact for Work Attempts:** Controller observe classification strictly
  requires a non-nil `GateExecutionReport` (with `Advisory: true`) and a non-nil `Artifact` whose `CommitSHA`
  matches `GateReport.CommitSha` for successful `Attempt_KIND_WORK` attempts; missing or mismatched reports
  are classified as semantic failures. Advisory gate failures are recorded as advisory signals and do not fail WORK.
- **Declarative Fail-Closed Target Admission:**
  - Target repository name and pinned 40-hex base commit SHA must match a factory-owned,
    reviewed allowlist (`DefaultTargetAllowlist` in `internal/runner/allowlist.go`).
  - Unknown repositories, non-hex40 commits, or checkout commits that do not match the
    pinned revision or are not descended from it are immediately refused with an admission error.
- **Thin Declarative Preflight:**
  - Validates repository directory existence and inspects configuration files directly
    without custom binary git parsers (no custom DIRC index or `.git/config` substring
    parsers; file inventory uses standard filesystem directory walking).
  - Verifies configured hooks in `.pre-commit-config.yaml` or `prek.toml` and validates
    its SHA256 digest against the policy expectation.
  - Subprocess execution during preflight is restricted to checking runner capability
    (`<TrustedRunnerPath> --version`) on the trusted host/image binary outside the
    target clone.

**What to read first.** `AdmitTargetRepo` in `allowlist.go`, `ExecuteDeclaredGates`
in `gates.go`, and `VerifyTargetRepoPreflightContext` in `preflight.go`.

**API.**
- `AdmitTargetRepo(repo, sha string, allowlist map[string]TargetRepoPolicy, evidence ...TargetRepoEvidence) (TargetRepoPolicy, error)`:
  Validates target repository and pinned/descendant commit against the factory-owned allowlist and required evidence.
- `ExecuteDeclaredGates(ctx context.Context, repoDir string, gates []GateDefinition, runnerBin, commitSha, parentSha, treeSha, baseSha, defDigest string, extraEnv ...string) (*GateExecutionReport, error)`:
  Executes factory-owned declared gate commands in the clean container sandbox, records commit/parent/tree/base SHAs,
  definition digest, captures capped stdout/stderr, and computes a collision-free artifact digest.
- `VerifyTargetRepoPreflightContext(ctx context.Context, repoDir string, opts PreflightOptions) (*PreflightBlockerReport, error)`:
  Deterministically verifies target repository admission, prek configuration digest, and hook runner readiness.

**How to use and test.**
Run unit tests with Bazel:
```bash
bazelisk test //internal/runner/...
```
Run repository quality checks:
```bash
bazelisk run //:check
```

**Owner.** Feature 002, Batch Worker Table-Stakes Preflight (Task T063).
