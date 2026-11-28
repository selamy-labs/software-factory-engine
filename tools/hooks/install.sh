#!/usr/bin/env bash
# Installs the prek hooks into this checkout using the Bazel-pinned prek.
# Idempotent; run by `bazel run //tools/hooks:install`, by the jump-box
# bootstrap and by the worker image bootstrap, so every execution
# environment has the same hooks.
set -euo pipefail

prek="$PWD/${PREK:?run through bazel run}"
cd "${BUILD_WORKSPACE_DIRECTORY:?run through bazel run}"

"$prek" install --install-hooks -t pre-commit -t commit-msg -t pre-push
"$prek" --version
echo "hooks installed in $(git rev-parse --git-path hooks)"
