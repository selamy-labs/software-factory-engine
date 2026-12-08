#!/usr/bin/env bash
# The canonical check catalogue. Every gate is a function below; the prek
# hooks (.pre-commit-config.yaml), trusted CI (.github/workflows/ci.yml) and
# the umbrella `bazel run //:check` all call this script, so the three can
# never drift. Every tool is a Bazel-provided binary, never a host install.
#
# Usage:
#   bazel run //:check                              run every gate, whole tree
#   bazel run //:check -- --base-sha <sha>          also run proto-breaking
#   bazel run //:check -- --gate <name> [files...]  one gate, staged files
#   bazel run //:check -- --list                    print gate names and stages
set -euo pipefail

runfiles="$PWD"
tool() { printf '%s/%s' "$runfiles" "${!1}"; }

base_sha=""
only=""
list=0
while [ $# -gt 0 ]; do
  case "$1" in
    --base-sha)
      base_sha="$2"
      shift 2
      ;;
    --gate)
      only="$2"
      shift 2
      ;;
    --list)
      list=1
      shift
      ;;
    --)
      shift
      break
      ;;
    *) break ;;
  esac
done
files=("$@")

cd "${BUILD_WORKSPACE_DIRECTORY:?run through bazel run}"

# Gate catalogue: name  stage  description. Stages: pre-commit (staged files,
# fast), pre-push (whole tree), ci-only (needs the base commit).
catalogue() {
  cat <<'EOF'
shell-format        pre-commit  shfmt -d on shell files
shell-lint          pre-commit  shellcheck -S warning on shell files
proto-format        pre-commit  buf format
go-format           pre-commit  gofmt -l through the Bazel Go SDK
complexity          pre-commit  cognitive complexity ceiling <= 10 (gocognit)
merge-markers       pre-commit  no conflict markers in staged files
secrets             pre-commit  gitleaks on the staged diff / git history
spelling            pre-commit  typos
suppressions        pre-commit  no lint suppressions outside the allowlist
no-dockerfile       pre-commit  images are built by //infra/image, not a Dockerfile
actionlint          pre-push    GitHub Actions syntax
zizmor              pre-push    GitHub Actions security audit
workflow-efficiency pre-push    CI efficiency: job timeouts, PR-scoped cancellation, full-matrix reasons
bazel-unused-targets pre-push   bazel query reachability over all first-party rule targets
proto-lint          pre-push    buf lint (STANDARD)
api-linter          pre-push    Google API linter over the descriptor set
proto-breaking      ci-only     buf breaking (FILE) against the base commit
EOF
}

if [ "$list" = 1 ]; then
  catalogue
  exit 0
fi

# --- helpers ----------------------------------------------------------------

# pick <glob>: the files to check, restricted to those passed on the command
# line (a hook) or every tracked file (CI / umbrella).
# Vendored Spec Kit scripts under .specify/ are pinned upstream files and are
# not subject to the repository's own style gates.
pick() {
  if [ ${#files[@]} -gt 0 ]; then
    printf '%s\n' "${files[@]}" | grep -E "$1" | grep -vE '^\.specify/' || true
  else
    git ls-files | grep -E "$1" | grep -vE '^\.specify/' || true
  fi
}

status=0
run_gate() {
  local name="$1"
  if "gate_$name"; then
    echo "ok    $name"
  else
    echo "FAIL  $name" >&2
    status=1
  fi
}

# --- gates ------------------------------------------------------------------

gate_shell-format() {
  local f
  mapfile -t f < <(pick '\.sh$')
  [ ${#f[@]} -eq 0 ] || "$(tool SHFMT)" -d -i 2 -ci "${f[@]}"
}

gate_shell-lint() {
  local f
  mapfile -t f < <(pick '\.sh$')
  [ ${#f[@]} -eq 0 ] || "$(tool SHELLCHECK)" -S warning "${f[@]}"
}

gate_proto-format() {
  local f
  mapfile -t f < <(pick '\.proto$')
  [ ${#f[@]} -eq 0 ] && return 0
  local args=()
  for x in "${f[@]}"; do args+=(--path "$x"); done
  "$(tool BUF)" format --exit-code --diff "${args[@]}"
}

gate_merge-markers() {
  local f
  mapfile -t f < <(pick '.')
  [ ${#f[@]} -eq 0 ] || ! grep -nE '^(<{7}|={7}|>{7})( |$)' "${f[@]}"
}

gate_secrets() {
  if [ ${#files[@]} -gt 0 ]; then
    "$(tool GITLEAKS)" git --staged --no-banner --redact --config .gitleaks.toml .
  else
    "$(tool GITLEAKS)" git --no-banner --redact --config .gitleaks.toml .
  fi
}

# An OpenPGP keyring is binary; typos reads its bytes as words.
gate_spelling() {
  local f
  mapfile -t f < <(pick '.' | grep -vE '[.]gpg$')
  [ ${#f[@]} -eq 0 ] || "$(tool TYPOS)" --config _typos.toml "${f[@]}"
}

# rules_oci builds every image (//infra/image); a Dockerfile would be a second,
# unpinned build path outside the graph. Reads the index, not the staged list,
# so a rename cannot slip past.
gate_no-dockerfile() {
  local hits
  hits=$(git ls-files | grep -iE '(^|/)[^/]*(docker|container)file[^/]*(/|$)' | grep -viE '[.]md$' || true)
  [ -z "$hits" ] || {
    echo "$hits" >&2
    return 1
  }
}

# Suppressions are rejected unless the exact line is listed, with a reason,
# in tools/quality/suppression_allowlist.txt (reviewed like any other change).
gate_suppressions() {
  local f hits
  mapfile -t f < <(pick '\.(go|proto|sh|bzl|bazel|ya?ml|toml|shellcheckrc)$' | grep -vxE 'api-linter.yaml|tools/quality/check.sh')
  [ ${#f[@]} -eq 0 ] && return 0
  hits=$(grep -HnE 'nolint|lint:[[:space:]]*ignore|api-linter:|shellcheck[[:space:]]+disable|zizmor:[[:space:]]*ignore|buildifier:[[:space:]]*disable|coverage-exempt|#[[:space:]]*(noqa|nosec|type:[[:space:]]*ignore)|extend-ignore' "${f[@]}" || true)
  # TOML configuration only: allowlist keys (gitleaks paths/regexes/
  # stopwords/commits) and every pattern line inside an ignore array are
  # suppressions too. In code these keys are ordinary identifiers.
  local tomls
  mapfile -t tomls < <(printf '%s\n' "${f[@]}" | grep -E '\.toml$' || true)
  if [ ${#tomls[@]} -gt 0 ]; then
    hits+=$'\n'$(grep -HnE '^\s*(paths|regexes|stopwords|commits)\s*=' "${tomls[@]}" || true)
    hits+=$'\n'$(grep -HnE '^\s*("([^"\\]|\\.)*"|'"'"'[^'"'"']*'"'"')\s*,?\s*(#.*)?$' "${tomls[@]}" || true)
  fi
  hits=$(printf '%s\n' "$hits" | sed '/^$/d')
  [ -z "$hits" ] && return 0
  while IFS= read -r line; do
    grep -qxF "${line%%:*}:${line#*:*:}" tools/quality/suppression_allowlist.txt || {
      echo "unjustified suppression: $line" >&2
      return 1
    }
  done <<<"$hits"
}

gate_go-format() {
  local f out rc=0
  mapfile -t f < <(pick '\.go$')
  [ ${#f[@]} -eq 0 ] && return 0
  # gofmt exits non-zero on a file it cannot parse; that is a failure too.
  out=$("$(tool GOFMT)" -l "${f[@]}") || rc=$?
  [ "$rc" -eq 0 ] || return "$rc"
  [ -z "$out" ] || {
    printf 'gofmt needed:\n%s\n' "$out" >&2
    return 1
  }
}

gate_complexity() {
  local f initial=0
  if [ ${#files[@]} -gt 0 ]; then
    mapfile -t f < <(pick '\.go$' | grep -vE '_test\.go$' || true)
  elif [ -n "$base_sha" ]; then
    mapfile -t f < <(git diff --name-only "$base_sha" | grep -E '\.go$' | grep -vE '(_test\.go$|^\.specify/)' || true)
  elif git rev-parse --verify -q HEAD^ >/dev/null; then
    mapfile -t f < <(git diff --name-only HEAD | grep -E '\.go$' | grep -vE '(_test\.go$|^\.specify/)' || true)
    if [ ${#f[@]} -eq 0 ]; then
      mapfile -t f < <(git diff --name-only HEAD^ | grep -E '\.go$' | grep -vE '(_test\.go$|^\.specify/)' || true)
    fi
  else
    # A root commit has no diff baseline; check every tracked production file.
    mapfile -t f < <(pick '\.go$' | grep -vE '_test\.go$' || true)
    initial=1
  fi
  [ ${#f[@]} -eq 0 ] && return 0
  local existing=()
  for file in "${f[@]}"; do
    [ -f "$file" ] && existing+=("$file")
  done
  [ ${#existing[@]} -eq 0 ] && return 0
  local tool_bin
  tool_bin="$(tool COMPLEXITY)"
  if [ ! -x "$tool_bin" ]; then
    printf 'complexity analyzer missing or not executable: %s\n' "$tool_bin" >&2
    return 1
  fi
  if [ "$initial" = 1 ]; then
    check_initial_complexity "$tool_bin" "${existing[@]}"
    return
  fi
  "$tool_bin" -over 10 "${existing[@]}"
}

check_initial_complexity() {
  local tool_bin="$1" measurements
  shift
  measurements=$("$tool_bin" -over 0 "$@") || return 1
  awk '
    FILENAME == ARGV[1] {
      if ($0 ~ /^#/ || NF == 0) next
      key = $2 " " $3
      if (NF != 3 || $1 !~ /^[1-9][0-9]*$/ || $1 <= 10 || key in inherited) {
        print "invalid initial complexity entry: " $0 > "/dev/stderr"
        failed = 1
      }
      inherited[key] = $1
      next
    }
    $1 > 10 {
      path = $0
      sub(/^[^ ]+ [^ ]+ [^ ]+ /, "", path)
      sub(/:[0-9]+:[0-9]+$/, "", path)
      key = path " " $3
      if (key in inherited && $1 == inherited[key]) {
        print "inherited initial complexity: " $0
        delete inherited[key]
      } else {
        print
        failed = 1
      }
    }
    END {
      for (key in inherited) {
        print "stale initial complexity entry: " key > "/dev/stderr"
        failed = 1
      }
      exit failed
    }
  ' tools/quality/complexity_initial_baseline.txt - <<<"$measurements"
}

gate_actionlint() { "$(tool ACTIONLINT)" -config-file .github/actionlint.yaml; }

gate_zizmor() { "$(tool ZIZMOR)" --min-severity low --persona regular .github/workflows; }

# CI efficiency rules (tools/quality/workflow_policy); reviewed exceptions,
# each with a reason, live in tools/quality/workflow_policy_baseline.txt.
gate_workflow-efficiency() {
  "$(tool WORKFLOW_POLICY)" --workflows .github/workflows --baseline tools/quality/workflow_policy_baseline.txt
}

# Standard `bazel query` reachability gate over all first-party rule targets.
# Every rule target must be reachable from a *_test target or a documented
# entry-point in tools/quality/bazel_unused_targets_allowlist.txt.
gate_bazel-unused-targets() {
  local allowlist="tools/quality/bazel_unused_targets_allowlist.txt"
  if [ ! -f "$allowlist" ]; then
    printf 'bazel-unused-targets: allowlist missing: %s\n' "$allowlist" >&2
    return 1
  fi
  local bazel_bin="${BAZEL_BIN:-}"
  if [ -z "$bazel_bin" ]; then
    bazel_bin=$(command -v bazelisk || command -v bazel || true)
  fi
  if [ -z "$bazel_bin" ] || [ ! -x "$bazel_bin" ]; then
    printf 'bazel-unused-targets: bazelisk/bazel not found on PATH\n' >&2
    return 1
  fi
  if [ -n "$base_sha" ] && git cat-file -e "${base_sha}:${allowlist}" 2>/dev/null; then
    check_bazel_unused_allowlist_monotonic "$base_sha" "$allowlist" || return 1
  fi
  local parsed_tmp all_tmp test_unreached_tmp final_unreached_tmp qerr_tmp rc=0
  parsed_tmp=$(mktemp "${TMPDIR:-/tmp}/bazel-unused-parsed.XXXXXX") || return 1
  all_tmp=$(mktemp "${TMPDIR:-/tmp}/bazel-unused-all.XXXXXX") || {
    rm -f "$parsed_tmp"
    return 1
  }
  test_unreached_tmp=$(mktemp "${TMPDIR:-/tmp}/bazel-unused-test.XXXXXX") || {
    rm -f "$parsed_tmp" "$all_tmp"
    return 1
  }
  final_unreached_tmp=$(mktemp "${TMPDIR:-/tmp}/bazel-unused-final.XXXXXX") || {
    rm -f "$parsed_tmp" "$all_tmp" "$test_unreached_tmp"
    return 1
  }
  qerr_tmp=$(mktemp "${TMPDIR:-/tmp}/bazel-unused-qerr.XXXXXX") || {
    rm -f "$parsed_tmp" "$all_tmp" "$test_unreached_tmp" "$final_unreached_tmp"
    return 1
  }
  # Validate allowlist syntax and extract normalized `<category> <label>` rows.
  awk '
    /^[[:space:]]*#/ || NF == 0 { next }
    {
      cat = $1
      lbl = $2
      if (NF < 3 || (cat != "entry-point" && cat != "macro-generated" && cat != "legacy-unused") || lbl !~ /^\/\/[a-zA-Z0-9_.\/-]*:[a-zA-Z0-9_.\/+-]+$/) {
        printf "bazel-unused-targets: invalid allowlist entry: %s\n", $0 > "/dev/stderr"
        failed = 1
        next
      }
      if (lbl in seen) {
        printf "bazel-unused-targets: duplicate allowlist target: %s\n", lbl > "/dev/stderr"
        failed = 1
        next
      }
      seen[lbl] = 1
      print cat " " lbl
    }
    END { exit failed }
  ' "$allowlist" >"$parsed_tmp" || rc=$?

  local fp_expr='kind("rule", //...) except filter("^//:(node_modules|\.aspect_rules_js)", //...)'
  if [ "$rc" -eq 0 ]; then
    "$bazel_bin" query "$fp_expr" 2>"$qerr_tmp" | LC_ALL=C sort -u >"$all_tmp" || {
      rc=$?
      cat "$qerr_tmp" >&2
    }
  fi
  if [ "$rc" -eq 0 ]; then
    "$bazel_bin" query "let fp = ${fp_expr} in \$fp except deps(kind(\".*_test rule\", \$fp))" 2>"$qerr_tmp" | LC_ALL=C sort -u >"$test_unreached_tmp" || {
      rc=$?
      cat "$qerr_tmp" >&2
    }
  fi
  if [ "$rc" -eq 0 ]; then
    # Verify every entry-point exists and is not already covered by a *_test.
    awk -v all_file="$all_tmp" -v test_file="$test_unreached_tmp" '
      FILENAME == all_file { exists[$0] = 1; next }
      FILENAME == test_file { unreached[$0] = 1; next }
      $1 == "entry-point" {
        if (!($2 in exists)) {
          printf "bazel-unused-targets: stale entry-point (target does not exist): %s\n", $2 > "/dev/stderr"
          failed = 1
        } else if (!($2 in unreached)) {
          printf "bazel-unused-targets: stale entry-point (already reached by tests): %s\n", $2 > "/dev/stderr"
          failed = 1
        }
      }
      END { exit failed }
    ' "$all_tmp" "$test_unreached_tmp" "$parsed_tmp" || rc=$?
  fi
  if [ "$rc" -eq 0 ]; then
    local roots_expr='kind(".*_test rule", $fp)' cat lbl
    while read -r cat lbl; do
      if [ "$cat" = "entry-point" ]; then
        roots_expr+=" + ${lbl}"
      fi
    done <"$parsed_tmp"
    "$bazel_bin" query "let fp = ${fp_expr} in \$fp except deps(${roots_expr})" 2>"$qerr_tmp" | LC_ALL=C sort -u >"$final_unreached_tmp" || {
      rc=$?
      cat "$qerr_tmp" >&2
    }
  fi
  if [ "$rc" -eq 0 ]; then
    awk -v parsed_file="$parsed_tmp" '
      FILENAME == parsed_file {
        if ($1 == "macro-generated" || $1 == "legacy-unused") {
          allowed[$2] = $1
        }
        next
      }
      NF > 0 {
        actual[$0] = 1
        if (!($0 in allowed)) {
          printf "bazel-unused-targets: unreferenced Bazel target: %s\n", $0 > "/dev/stderr"
          failed = 1
        }
      }
      END {
        for (lbl in allowed) {
          if (!(lbl in actual)) {
            printf "bazel-unused-targets: stale %s allowlist entry (now reachable or deleted): %s\n", allowed[lbl], lbl > "/dev/stderr"
            failed = 1
          }
        }
        exit failed
      }
    ' "$parsed_tmp" "$final_unreached_tmp" || rc=$?
  fi
  rm -f "$parsed_tmp" "$all_tmp" "$test_unreached_tmp" "$final_unreached_tmp" "$qerr_tmp"
  return "$rc"
}

check_bazel_unused_allowlist_monotonic() {
  local base_ref="$1" allowlist="$2" base_tmp rc=0
  base_tmp=$(mktemp "${TMPDIR:-/tmp}/bazel-unused-base.XXXXXX") || return 1
  if ! git show "${base_ref}:${allowlist}" >"$base_tmp"; then
    rm -f "$base_tmp"
    return 1
  fi
  awk -v base_file="$base_tmp" '
    /^[[:space:]]*#/ || NF == 0 { next }
    FILENAME == base_file {
      if ($1 == "legacy-unused" && NF >= 3) old_legacy[$2] = 1
      next
    }
    $1 == "legacy-unused" && NF >= 3 {
      if (!($2 in old_legacy)) {
        printf "bazel-unused-targets: new legacy-unused allowlist entry forbidden: %s\n", $2 > "/dev/stderr"
        failed = 1
      }
    }
    END { exit failed }
  ' "$base_tmp" "$allowlist" || rc=$?
  rm -f "$base_tmp"
  return "$rc"
}

gate_proto-lint() { "$(tool BUF)" lint; }

gate_api-linter() {
  local protos
  mapfile -t protos < <(git ls-files 'proto/*.proto' | sed 's|^proto/||')
  local image rc=0
  image=$(mktemp "${TMPDIR:-/tmp}/factory-image.XXXXXX.binpb")
  # Gates run inside `if`, where `set -e` is off: every status is captured
  # explicitly so a failing build or lint is never masked by the cleanup.
  "$(tool BUF)" build -o "$image" || rc=$?
  if [ "$rc" -eq 0 ]; then
    "$(tool API_LINTER)" --config api-linter.yaml --descriptor-set-in "$image" --set-exit-status "${protos[@]}" || rc=$?
  fi
  rm -f "$image"
  return "$rc"
}

gate_proto-breaking() {
  [ -n "$base_sha" ] || {
    echo "proto-breaking needs --base-sha" >&2
    return 1
  }
  # First proto adoption: a base that tracks no .proto file at all (for
  # example the README-only seed of a new repository) has no compatibility
  # baseline, and buf would fail with "had no .proto files" instead of
  # comparing. Report that and pass; the head's proto-lint and api-linter
  # gates still run. The test is the whole base tree, not buf.yaml's module
  # paths, so no config syntax (quoting, renamed modules) can hide a baseline:
  # one tracked .proto anywhere at the base goes to buf as usual. The listing
  # is NUL-separated (-z), so git never quotes a name (non-ASCII, newline)
  # and every raw name is matched. Only a positively empty inventory skips:
  # a failed git read returns 1 (set -e is off because this runs as an `if`
  # condition, so each step checks its own status).
  git cat-file -e "${base_sha}^{commit}" 2>/dev/null || {
    echo "proto-breaking: base ${base_sha} is not in this clone" >&2
    return 1
  }
  local listing fd name base_protos=0
  listing=$(mktemp) || return 1
  if ! git ls-tree -r -z --name-only "$base_sha" >"$listing" ||
    ! exec {fd}<"$listing"; then
    rm -f "$listing"
    return 1
  fi
  rm -f "$listing"
  while IFS= read -r -d '' -u "$fd" name; do
    if [[ $name == *.proto ]]; then
      base_protos=$((base_protos + 1))
    fi
  done
  exec {fd}<&-
  if [ "$base_protos" -eq 0 ]; then
    # A visible notice in the Actions log, so a skipped comparison is never silent.
    echo "::notice title=proto-breaking::base ${base_sha} tracks no .proto file; no compatibility baseline"
    return 0
  fi
  # buf clones the base from the local .git, 50 commits deep by default; a
  # base further back would fail as "did not match" rather than be checked.
  # Clone exactly as deep as the base lies behind HEAD.
  local depth
  depth=$(git rev-list --count "${base_sha}..HEAD") || {
    echo "proto-breaking: base ${base_sha} is not in this clone" >&2
    return 1
  }
  "$(tool BUF)" breaking --against ".git#ref=${base_sha},depth=$((depth + 1))"
}

# --- dispatch ---------------------------------------------------------------

if [ -n "$only" ]; then
  run_gate "$only"
  exit "$status"
fi

while read -r name stage _; do
  if [ "$stage" = ci-only ] && [ -z "$base_sha" ]; then
    continue
  fi
  run_gate "$name"
done < <(catalogue)

exit "$status"
