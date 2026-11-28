#!/usr/bin/env bash
# Holds the smoke's entry point decision against the real launcher and the real
# entry point script. Nothing here runs inside an image.
set -euo pipefail

smoke="$1"
launcher="$2"
entrypoint="$3"
output="$(mktemp -p "$TEST_TMPDIR")"

accepts() {
  bash "$smoke" --entrypoint-verdict "$1" "$output" || {
    echo "refused: $2 (exit $1)" >&2
    cat "$output" >&2
    exit 1
  }
}

refuses() {
  if bash "$smoke" --entrypoint-verdict "$1" "$output"; then
    echo "accepted: $2" >&2
    exit 1
  fi
}

# The real launcher, in an empty environment, is what a healthy image reaches.
status=0
raw="$(mktemp -p "$TEST_TMPDIR")"
env -i "$launcher" >"$raw" 2>&1 || status=$?
# The coverage runtime can add a diagnostic to the deliberately empty environment.
sed -E \
  -e '/^warning: GOCOVERDIR not set, no coverage data emitted$/d' \
  -e '/^[0-9]{4}\/[0-9]{2}\/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} Not collecting coverage: COVERAGE_DIR is not set$/d' \
  "$raw" >"$output"
accepts "$status" "the launcher's own refusal"

refuses 0 "a clean exit"
refuses 1 "another exit status with the same text"
refuses 124 "a timeout"
refuses 139 "a segfault"

printf 'launcher: refuse: digest-mismatch\n' >"$output"
refuses 70 "a different refusal"
printf 'launcher: refuse: env-missing\nmore\n' >"$output"
refuses 70 "extra output"
printf 'launcher: refuse: env-missing\nlauncher: refuse: env-missing\n' >"$output"
refuses 70 "a duplicate refusal"
: >"$output"
refuses 70 "no output"

# The real entry point on a host with no launcher in place: exit 70, wrong text.
# Inside the worker image the launcher exists, so this case cannot arise there.
if [ ! -e /usr/local/bin/launcher ]; then
  status=0
  env -i /bin/bash "$entrypoint" >"$output" 2>&1 || status=$?
  [ "$status" = 70 ]
  refuses "$status" "the entry point's missing-launcher exit"
fi
