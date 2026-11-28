# Software Factory Constitution

<!--
Sync Impact Report
- Version: 1.1.3 (public CI uses standard GitHub-hosted runners and checks
  the first commit against the inherited Go complexity inventory)
- Originally ratified: 2026-10-28
- Templates checked: spec-template, plan-template, tasks-template (Spec Kit 1.0.9); no deviations
- Follow-ups: none
-->

## Core Principles

### I. Spec before implementation

Every change starts as a specification under `specs/NNN-name/` written with
Spec Kit, with a plan, acceptance tests and ordered tasks, before any code or
infrastructure. List active specifications in `specs/README.md`. A specification
records its operator decisions with the operator's verbatim words and the date.

### II. Evidence before completion

Work is complete only with evidence a reviewer can re-check: CI success on
the exact commit, exported durable records, or system-of-record queries. A
clean process exit, an agent's own summary, a cached result not bound to the
exact commit, or a plan without an apply are not evidence. Every new gate must
be proven to reject a representative bad change before it counts. Workflow
prerequisites are executable dependencies: the evidence of one step decides
whether the next step is permitted, and every piece of evidence names the
exact revision it was produced for. Missing, failed or contradictory
evidence is never treated as passed. Recorded design, implementation and
live proof are three different statuses and are never conflated.

### III. One durable truth, fenced

Each unit of work has one durable record changed only by compare-and-swap,
with an epoch that fences every attempt, artifact and publication. State
transitions are pure functions in `internal/protocol`, property-tested
against the invariants in the data model. GitHub issues and pull requests are
the human interface; they are never the authoritative state.

### IV. Contracts are protobuf, and they are permanent

Every message that crosses a process, a job boundary or a bucket is a
protobuf under `proto/selamy/factory/v1`, written to Google's API design
guidance (the AIPs) and gated by `buf lint` (STANDARD), `buf breaking` (FILE,
against the pull request base) and the Google API linter. Published field
numbers and JSON names are permanent; removed names and tags are reserved.
Zero enum values are `UNSPECIFIED`. A contract with no consumer is a
placeholder and is not merged: every implemented contract names its real
caller, its observable behaviour and its acceptance evidence. A path that
is deliberately unimplemented fails explicitly when reached; it never
returns success. The one admitted exception is a contract shape the
operator has explicitly decided to record ahead of its implementation.
The engine rejects `CacheConfig` when present. Its fields, variants and
plumbing must wait for an implemented consumer. One component owns each
state transition. The development
harness that builds the factory and the runtime worker that executes a task
are distinct responsibilities with no duplicated lifecycle definitions.

### V. Credentials are references, short-lived and per attempt

No request, record or job carries a secret. Requests name secrets by Secret
Manager reference against an allowlist. Workers receive short-lived
credentials scoped to one repository and one attempt, with spend capped
before the attempt starts. The factory GitHub App is the only path to a
repository; its installation is the enforceable prerequisite. No long-lived
tokens, no SSH keys, no credentials copied between identities.

### VI. Declarative, reviewed operation

Infrastructure and GitHub settings originate in the operator's versioned
OpenTofu configuration. The operator applies an exact reviewed, merged
revision using short-lived credentials. Public CI runs on standard
GitHub-hosted runners with a read-only `GITHUB_TOKEN`, SHA-pinned actions,
and no secrets or deployment steps. Operators can deploy separately with
Cloud Build using a trusted deploy identity.

### VII. Hermetic Bazel, mechanically enforced quality

The repository builds with Bazel (bzlmod, enforced lockfile, pinned Go SDK,
pinned tool binaries). No host toolchain is used. Good practice is enforced
by machines, not remembered by agents: every check is a Bazel target, and the
same targets run at three places with verified parity:

- **Git lifecycle**, through prek pinned by Bazel, with repository-local
  hooks only (no downloaded hook repositories or language runtimes). Staged
  hygiene at `pre-commit` (goal: under ten seconds), message rules at
  `commit-msg`, affected tests, drift and compatibility at `pre-push` (goal:
  under two minutes). Hooks are installed by versioned bootstrap in every
  execution environment, including disposable workers. A failing hook
  returns a non-zero status, the failed check's name and actionable
  diagnostics to the caller's bounded repair loop; it is never recorded as a
  successful commit or push.
- **Trusted CI** on the exact head, which does not trust the hooks.
- **The publication gate**, which does not trust CI's claim either but
  re-reads the check-run bound to the exact commit.

Quality floors (coverage per package, mutation score, complexity ≤ 10, test
structure) live in versioned files and may only tighten. Suppressions,
exclusions and weakened checks are rejected by the gate unless they carry a
reviewed justification in the versioned allowlist; inherited baselines are
never silently reset, and a ratchet is trusted only after its own rejection
of a bad change has been shown. The initial public commit measures all
tracked Go production files and identifies inherited scores above 10 by
path, function and exact score. Subsequent checks enforce 10 on changed
production files. Heavy whole-workspace analyzers run once per invocation
with bounded concurrency.

### VIII. Small, bounded, budgeted autonomy

One worker at a time, one repository per item, bounded queue and run time,
attempt caps and a remediation-round cap. Every paid run has a reservation
before spend and a settlement after, so the total cost per accepted task,
including failed attempts and review rework, is a query over durable records.
Independent adversarial review with an explicit SHIP or REVISE verdict
precedes any claim of readiness; a human approval precedes any merge.

## Governance

This constitution supersedes any other practice in this repository. Propose
amendments in a pull request and record the operator's verbatim decision in
the amendment. Bump the version here (MAJOR for a removed or redefined
principle, MINOR for a new principle or section, PATCH for wording). Every
plan carries a constitution check. A conflict blocks the plan until an
amendment lands. Compliance is reviewed on every pull request.

**Version**: 1.1.3 | **Originally ratified**: 2026-10-28
