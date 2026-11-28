#!/usr/bin/env bash
# Proves that the prek hooks, the check catalogue and trusted CI agree:
#  1. every hook entry calls tools/hooks/run.sh with a known subcommand;
#  2. every `gate <name>` or `gates <names>` hook names a catalogue gate;
#  3. every pre-commit and pre-push catalogue gate has a hook;
#  4. the CI workflow runs the catalogue (`//:check`) and the test suite.
set -euo pipefail

config=".pre-commit-config.yaml"
catalogue="tools/quality/check.sh"
workflow=".github/workflows/ci.yml"
runner="tools/hooks/run.sh"

fail() {
  echo "parity: $*" >&2
  exit 1
}

mapfile -t catalogue_gates < <(sed -n '/^catalogue() {/,/^EOF/p' "$catalogue" | awk 'NF >= 3 && $2 ~ /^(pre-commit|pre-push|ci-only)$/ {print $1 " " $2}')
[ ${#catalogue_gates[@]} -gt 0 ] || fail "no gates parsed from $catalogue"

mapfile -t entries < <(grep -E '^\s+entry:' "$config" | sed -E 's/^\s+entry:\s*//')
[ ${#entries[@]} -gt 0 ] || fail "no hook entries parsed from $config"

declare -A hooked=()
for entry in "${entries[@]}"; do
  [[ "$entry" == "$runner "* ]] || fail "hook entry does not use $runner: $entry"
  read -r _ sub rest <<<"$entry"
  case "$sub" in
    gate) hooked["$rest"]=1 ;;
    gates) for g in $rest; do hooked["$g"]=1; done ;;
    buildifier | commit-msg | drift | proto-compat | affected-tests) ;;
    *) fail "unknown runner subcommand in hook: $entry" ;;
  esac
done

for g in "${!hooked[@]}"; do
  grep -qE "^gate_${g}\(\)" "$catalogue" || fail "hook names gate '$g' that is not in the catalogue"
done

# proto-lint, api-linter and proto-breaking are reached through the
# `proto-compat` runner subcommand rather than a `gate` entry.
for pair in "${catalogue_gates[@]}"; do
  read -r name stage <<<"$pair"
  case "$stage" in
    pre-commit | pre-push)
      case "$name" in
        proto-lint | api-linter) grep -q "gate $name" "$runner" || fail "$name is not run by proto-compat" ;;
        *) [ -n "${hooked[$name]:-}" ] || fail "catalogue gate '$name' ($stage) has no hook" ;;
      esac
      ;;
    ci-only) grep -q "gate $name" "$runner" || fail "$name is not run by proto-compat" ;;
  esac
done

grep -qE 'bazel(isk)? run //:check' "$workflow" || fail "CI does not run //:check"
grep -qE 'bazel(isk)? test //\.\.\.' "$workflow" || fail "CI does not run bazel test //..."
grep -qE 'bazel(isk)? coverage' "$workflow" || fail "CI does not run bazel coverage"
echo "parity: ${#catalogue_gates[@]} gates, ${#entries[@]} hooks, CI runs the catalogue"
