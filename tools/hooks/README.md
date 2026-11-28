# tools/hooks

**Purpose.** Git lifecycle integration through prek (pinned in
`multitool.lock.json`), with repository-local hooks that call the check
catalogue through Bazel. Includes the parity test that proves hooks, the
catalogue and CI agree.

**What to read first.** `.pre-commit-config.yaml` at the root, then `run.sh`.

**API.** `bazelisk run //tools/hooks:install`; `bazelisk run //tools/hooks:timing`;
`bazelisk test //tools/hooks:parity_test`.

**How to use and test.** Install once per checkout. Stages: pre-commit
(< 10 s), commit-msg, pre-push (< 2 min). `HOOK_JOBS` bounds Bazel
parallelism inside a hook (default 4).

**Owner.** Feature 002 (`contracts/hooks.md`).
