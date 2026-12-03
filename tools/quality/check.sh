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

grep_matches() {
  local rc=0
  grep "$@" || rc=$?
  [ "$rc" -le 1 ]
}

gate_merge-markers() {
  local f rc=0
  mapfile -t f < <(pick '.')
  [ ${#f[@]} -eq 0 ] && return 0
  grep -nE '^(<{7}|={7}|>{7})( |$)' "${f[@]}" || rc=$?
  [ "$rc" -eq 1 ]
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
  hits=$(grep_matches -HnE 'nolint|lint:[[:space:]]*ignore|api-linter:|shellcheck[[:space:]]+disable|zizmor:[[:space:]]*ignore|buildifier:[[:space:]]*disable|coverage-exempt|#[[:space:]]*(noqa|nosec|type:[[:space:]]*ignore)|extend-ignore' "${f[@]}")
  # TOML configuration only: allowlist keys (gitleaks paths/regexes/
  # stopwords/commits) and every pattern line inside an ignore array are
  # suppressions too. In code these keys are ordinary identifiers.
  local tomls
  mapfile -t tomls < <(printf '%s\n' "${f[@]}" | grep -E '\.toml$' || true)
  if [ ${#tomls[@]} -gt 0 ]; then
    hits+=$'\n'$(grep_matches -HnE '^\s*(paths|regexes|stopwords|commits)\s*=' "${tomls[@]}")
    hits+=$'\n'$(grep_matches -HnE '^\s*("([^"\\]|\\.)*"|'"'"'[^'"'"']*'"'"')\s*,?\s*(#.*)?$' "${tomls[@]}")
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
    check_initial_complexity 1 "$tool_bin" "${existing[@]}"
    return
  fi
  if [ ${#files[@]} -gt 0 ]; then
    check_explicit_complexity "$tool_bin" "${existing[@]}"
    return
  fi
  "$tool_bin" -over 10 "${existing[@]}"
}

check_explicit_complexity() {
  local tool_bin="$1"
  shift
  local baseline="tools/quality/complexity_initial_baseline.txt"
  if [ ! -f "$baseline" ] ||
    ! git rev-parse --verify -q HEAD >/dev/null ||
    [ "$(git rev-parse --is-shallow-repository 2>/dev/null || echo true)" = true ]; then
    "$tool_bin" -over 10 "$@"
    return
  fi
  local roots=()
  mapfile -t roots < <(git rev-list --max-parents=0 HEAD 2>/dev/null || true)
  if [ "${#roots[@]}" -ne 1 ]; then
    "$tool_bin" -over 10 "$@"
    return
  fi
  local root_sha="${roots[0]}" head_sha
  head_sha=$(git rev-parse HEAD)
  declare -A changed=()
  local p
  if [ "$head_sha" != "$root_sha" ]; then
    while IFS= read -r -d '' p; do
      changed["$p"]=1
    done < <(git diff -z --name-only "$root_sha" HEAD)
  fi
  while IFS= read -r -d '' p; do
    changed["$p"]=1
  done < <(git diff -z --name-only HEAD)
  while IFS= read -r -d '' p; do
    changed["$p"]=1
  done < <(git ls-files -z --others --exclude-standard)

  local changed_files=() unchanged_files=() file norm
  for file in "$@"; do
    norm="${file#./}"
    if [ -n "${changed[$norm]:-}" ]; then
      changed_files+=("$file")
    else
      unchanged_files+=("$file")
    fi
  done
  local rc=0
  if [ ${#changed_files[@]} -gt 0 ]; then
    "$tool_bin" -over 10 "${changed_files[@]}" || rc=1
  fi
  if [ ${#unchanged_files[@]} -gt 0 ]; then
    check_initial_complexity 0 "$tool_bin" "${unchanged_files[@]}" || rc=1
  fi
  return "$rc"
}

check_initial_complexity() {
  local require_all="$1" tool_bin="$2" measurements
  shift 2
  measurements=$("$tool_bin" -over 0 "$@") || return 1
  awk -v require_all="$require_all" '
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
      sub(/^\.\//, "", path)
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
      if (require_all == 1) {
        for (key in inherited) {
          print "stale initial complexity entry: " key > "/dev/stderr"
          failed = 1
        }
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
