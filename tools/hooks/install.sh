#!/usr/bin/env bash
# Installs the prek hooks into this checkout using the Bazel-pinned prek.
# Idempotent; run by `bazel run //tools/hooks:install`, by the jump-box
# bootstrap and by the worker image bootstrap, so every execution
# environment has the same hooks. Building this target also stages all
# Bazel-pinned hook tools so hooks run without runtime network access.
set -euo pipefail

prek="$PWD/${PREK:?run through bazel run}"
cd "${BUILD_WORKSPACE_DIRECTORY:?run through bazel run}"

if [ -f .prek-version ]; then
  expected_version=$(tr -d '[:space:]' <.prek-version)
  actual_version=$("$prek" --version)
  if [ "$actual_version" != "prek $expected_version" ]; then
    echo "hooks install: prek version mismatch: expected 'prek $expected_version', got '$actual_version'" >&2
    exit 1
  fi
fi

"$prek" install --install-hooks -t pre-commit -t commit-msg -t pre-push
"$prek" --version
echo "hooks installed in $(git rev-parse --git-path hooks)"
