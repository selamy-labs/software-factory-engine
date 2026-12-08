#!/usr/bin/env bash
# Proves that the prek hooks, the check catalogue and trusted CI agree:
#  1. every repo in .pre-commit-config.yaml is builtin or local (no remote downloads);
#  2. every hook entry calls tools/hooks/run.sh with a known subcommand and language: system;
#  3. every `gate <name>` or `gates <names>` hook names a catalogue gate;
#  4. every pre-commit and pre-push catalogue gate has a hook;
#  5. the complexity hook never sets pass_filenames: false;
#  6. .prek-version, .pre-commit-config.yaml, multitool.lock.json, and CI pin the same prek version;
#  7. the CI workflow runs the catalogue (`//:check`), prek, and the test suite.
set -euo pipefail

config=".pre-commit-config.yaml"
catalogue="tools/quality/check.sh"
workflow=".github/workflows/ci.yml"
runner="tools/hooks/run.sh"
prek_version_file=".prek-version"
multitool_lock="multitool.lock.json"

fail() {
  echo "parity: $*" >&2
  exit 1
}

mapfile -t repos < <(grep -E '^[[:space:]]*-[[:space:]]*repo:' "$config" | sed -E 's/^[[:space:]]*-[[:space:]]*repo:[[:space:]]*//')
[ ${#repos[@]} -gt 0 ] || fail "no repos parsed from $config"
for r in "${repos[@]}"; do
  case "$r" in
    builtin | local) ;;
    *) fail "disallowed remote/external repo in $config: $r" ;;
  esac
done

while IFS= read -r lang; do
  [ "$lang" = "system" ] || fail "local hook must use language: system, got: $lang"
done < <(grep -E '^[[:space:]]+language:' "$config" | sed -E 's/^[[:space:]]+language:[[:space:]]*//')

if awk '
  /^[[:space:]]*-[[:space:]]*id:[[:space:]]*complexity([[:space:]]|#|$)/ { in_complexity=1; next }
  /^[[:space:]]*-[[:space:]]*(id|repo):/ { in_complexity=0 }
  in_complexity && /^[[:space:]]*pass_filenames:[[:space:]]*false([[:space:]]|#|$)/ { found=1 }
  END { exit !found }
' "$config"; then
  fail "complexity hook must not set pass_filenames: false"
fi

pinned_prek=$(tr -d '[:space:]' <"$prek_version_file")
[ -n "$pinned_prek" ] || fail "$prek_version_file is empty"
grep -qE "^minimum_prek_version:[[:space:]]*\"${pinned_prek}\"" "$config" || fail "minimum_prek_version in $config does not match $pinned_prek"
grep -q "prek/releases/download/v${pinned_prek}/" "$multitool_lock" || fail "$multitool_lock does not pin prek v${pinned_prek}"
lock_sha=$(awk '
  /"prek":/ { in_prek=1 }
  in_prek && /"sha256":/ { gsub(/[",]/, "", $2); print $2; exit }
' "$multitool_lock")
[ -n "$lock_sha" ] || fail "could not read prek sha256 from $multitool_lock"
grep -qE "PREK_VERSION:[[:space:]]*\"${pinned_prek}\"" "$workflow" || fail "CI PREK_VERSION does not match $pinned_prek"
grep -qE "PREK_SHA256:[[:space:]]*\"${lock_sha}\"" "$workflow" || fail "CI PREK_SHA256 does not match $lock_sha"

mapfile -t catalogue_gates < <(sed -n '/^catalogue() {/,/^EOF/p' "$catalogue" | awk 'NF >= 3 && $2 ~ /^(pre-commit|pre-push|ci-only)$/ {print $1 " " $2}')
[ ${#catalogue_gates[@]} -gt 0 ] || fail "no gates parsed from $catalogue"

mapfile -t entries < <(grep -E '^[[:space:]]+entry:' "$config" | sed -E 's/^[[:space:]]+entry:[[:space:]]*//')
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
grep -qE 'prek run --all-files' "$workflow" || fail "CI does not run prek run --all-files"
grep -qE 'bazel(isk)? test //\.\.\.' "$workflow" || fail "CI does not run bazel test //..."
grep -qE 'bazel(isk)? coverage' "$workflow" || fail "CI does not run bazel coverage"
echo "parity: ${#catalogue_gates[@]} gates, ${#entries[@]} hooks, prek ${pinned_prek}, CI runs the catalogue"
