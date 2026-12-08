# tools/quality

**Purpose.** The check catalogue and the ratchets. `check.sh` is the single
source of truth for every gate; hooks and CI call it.

**What to read first.** The `catalogue()` block in `check.sh` (name, stage,
description per gate), then `package_coverage_floors.json`,
`suppression_allowlist.txt` and `workflow_policy_baseline.txt` (reviewed
exceptions to the CI efficiency rules in `workflow_policy/`).

**API.** `bazelisk run //:check [-- --base-sha <sha> | --gate <name> [files] | --list]`;
`bazelisk run //:coverage.check -- --lcov <report> --floors <json> [--base-floors <json>]`.

**How to use and test.** `bazelisk test //tools/quality/...`. Add gates in
`check.sh` and wire them in `.pre-commit-config.yaml` (checked by
`//tools/hooks:parity_test`). Floors may only rise.

**Owner.** Feature 002.
