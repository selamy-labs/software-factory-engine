#!/usr/bin/env bash
# Measures each hook stage over the whole tree against its budget. Advisory:
# the output is evidence for specs/002 SC-009, not a gate.
#   pre-commit  < 10 s      pre-push  < 120 s
set -euo pipefail

prek="$PWD/${PREK:?run through bazel run}"
cd "${BUILD_WORKSPACE_DIRECTORY:?run through bazel run}"

measure() {
  local stage="$1" budget="$2" start end took
  start=$(date +%s)
  "$prek" run --all-files --hook-stage "$stage" >/dev/null 2>&1 && rc=0 || rc=$?
  end=$(date +%s)
  took=$((end - start))
  printf '%-11s %4ds (budget %3ds) rc=%d %s\n' "$stage" "$took" "$budget" "$rc" "$([ "$took" -le "$budget" ] && echo within || echo OVER)"
}

measure pre-commit 10
measure pre-push 120
