#!/usr/bin/env bash
# Proves tools/hooks/parity_test.sh rejects pass_filenames: false on the
# complexity hook even when the rest of the config is valid.
set -euo pipefail

runfiles="$PWD"
if [ -n "${TEST_TMPDIR:-}" ]; then
  tmp="$TEST_TMPDIR"
else
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
fi
work="$tmp/parity_regression"
rm -rf "$work"
mkdir -p "$work/.github/workflows" "$work/tools/hooks" "$work/tools/quality"

cp "$runfiles/.pre-commit-config.yaml" "$work/.pre-commit-config.yaml"
cp "$runfiles/.prek-version" "$work/.prek-version"
cp "$runfiles/.github/workflows/ci.yml" "$work/.github/workflows/ci.yml"
cp "$runfiles/multitool.lock.json" "$work/multitool.lock.json"
cp "$runfiles/tools/hooks/parity_test.sh" "$work/tools/hooks/parity_test.sh"
cp "$runfiles/tools/hooks/run.sh" "$work/tools/hooks/run.sh"
cp "$runfiles/tools/quality/check.sh" "$work/tools/quality/check.sh"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

run_parity() {
  (cd "$work" && bash tools/hooks/parity_test.sh) 2>&1
}

# Baseline: the real configuration passes.
run_parity >/dev/null || fail "baseline config unexpectedly failed parity_test.sh"

# Case 1: reverting complexity from require_serial: true to pass_filenames: false
# must fail the parity check.
awk '
  /^[[:space:]]*-[[:space:]]*id:[[:space:]]*complexity([[:space:]]|#|$)/ { in_complexity=1 }
  in_complexity && /^[[:space:]]*require_serial:[[:space:]]*true/ {
    sub(/require_serial:[[:space:]]*true/, "pass_filenames: false")
    in_complexity=0
    mutated=1
  }
  { print }
  END { if (!mutated) exit 2 }
' "$runfiles/.pre-commit-config.yaml" >"$work/.pre-commit-config.yaml" || fail "failed to mutate complexity hook (case 1)"

if output=$(run_parity); then
  fail "parity_test.sh passed when complexity used pass_filenames: false: $output"
fi
grep -q 'complexity hook must not set pass_filenames: false' <<<"$output" || fail "unexpected failure message (case 1): $output"

# Case 2: setting pass_filenames: false alongside require_serial: true (with a
# trailing YAML comment) must also fail.
awk '
  /^[[:space:]]*-[[:space:]]*id:[[:space:]]*complexity([[:space:]]|#|$)/ { in_complexity=1 }
  in_complexity && /^[[:space:]]*require_serial:[[:space:]]*true/ {
    print
    print "        pass_filenames: false # regression guard"
    in_complexity=0
    mutated=1
    next
  }
  { print }
  END { if (!mutated) exit 2 }
' "$runfiles/.pre-commit-config.yaml" >"$work/.pre-commit-config.yaml" || fail "failed to mutate complexity hook (case 2)"

if output=$(run_parity); then
  fail "parity_test.sh passed with pass_filenames: false + comment: $output"
fi
grep -q 'complexity hook must not set pass_filenames: false' <<<"$output" || fail "unexpected failure message (case 2): $output"
