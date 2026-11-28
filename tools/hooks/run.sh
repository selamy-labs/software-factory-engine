#!/usr/bin/env bash
# Hook runner. prek calls this with a subcommand; everything runs through
# Bazel-pinned tools. Hooks are bypassable by design (`git commit -n`), which
# is why trusted CI and the publication gate run the same catalogue again.
#
#   run.sh gate <name> [files...]   one catalogue gate from tools/quality/check.sh
#   run.sh gates <name>...          several whole-tree gates, one Bazel run each
#   run.sh buildifier              bazel test //:buildifier_test
#   run.sh commit-msg <file>        message rules
#   run.sh drift                    MODULE.bazel.lock / go.mod / go.sum drift
#   run.sh proto-compat             buf lint, api-linter, buf breaking vs upstream
#   run.sh affected-tests           bazel test over targets affected since upstream
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

# Bound Bazel's own parallelism inside a hook so overlapping heavy analyzers
# never contend with an interactive session; prek serialises hooks of one
# stage, so this is the only concurrency knob that matters.
bazel() {
  local verb="$1"
  shift
  command bazelisk "$verb" --noshow_progress --jobs="${HOOK_JOBS:-4}" "$@"
}
bazel_run() { bazel run "$@"; }

cmd="${1:?subcommand}"
shift

case "$cmd" in
  gate)
    bazel_run //tools/quality:check -- --gate "$@"
    ;;
  gates)
    for g in "$@"; do bazel_run //tools/quality:check -- --gate "$g"; done
    ;;
  buildifier)
    bazel test //:buildifier_test
    ;;
  commit-msg)
    exec tools/hooks/commit_msg.sh "$1"
    ;;
  drift)
    command bazelisk mod deps --lockfile_mode=error >/dev/null
    bazel_run @io_bazel_rules_go//go -- mod tidy -e -diff
    ;;
  proto-compat)
    bazel_run //tools/quality:check -- --gate proto-lint
    bazel_run //tools/quality:check -- --gate api-linter
    upstream=$(git rev-parse --verify -q '@{upstream}' 2>/dev/null || git rev-parse --verify -q origin/main 2>/dev/null || true)
    [ -z "$upstream" ] || bazel_run //tools/quality:check -- --base-sha "$upstream" --gate proto-breaking
    ;;
  affected-tests)
    # Affected = every target whose package has a changed file since upstream
    # (or everything on a fresh branch). One Bazel invocation, never per file.
    upstream=$(git merge-base HEAD '@{upstream}' 2>/dev/null || git merge-base HEAD origin/main 2>/dev/null || true)
    if [ -z "$upstream" ]; then
      bazel test //...
      exit 0
    fi
    mapfile -t changed < <(
      git diff --name-only "$upstream" HEAD
      git diff --name-only --cached
      git diff --name-only
    )
    if [ ${#changed[@]} -eq 0 ]; then exit 0; fi
    if printf '%s\n' "${changed[@]}" | grep -qE '^(MODULE\.bazel|MODULE\.bazel\.lock|go\.mod|go\.sum|\.bazelrc|\.bazelversion|multitool\.lock\.json)$'; then
      bazel test //...
      exit 0
    fi
    pkgs=$(printf '%s\n' "${changed[@]}" | xargs -r -n1 dirname | sort -u | sed 's|^\.$|//...|; t; s|^|//|; s|$|/...|')
    # shellcheck disable=SC2086 # the package list is whitespace-separated on purpose
    # The universe is the non-manual rules, the same set `bazel test //...`
    # selects: rdeps closes over its universe, so a universe of `//...` would
    # load the image targets' package repositories, which fetch outside a
    # worker's egress. A changed image package only seeds the query; its manual
    # targets are not in the universe and cannot be returned.
    universe="//... except attr(tags, '[\\[ ]manual[,\\]]', //...)"
    mapfile -t targets < <(command bazelisk query --keep_going "kind(rule, rdeps($universe, set($pkgs)))" 2>/dev/null || echo '//...')
    [ ${#targets[@]} -eq 0 ] || bazel test "${targets[@]}"
    ;;
  *)
    echo "unknown subcommand: $cmd" >&2
    exit 2
    ;;
esac
