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
python-ruff         pre-commit  ruff (E,F,W,I,B,UP,C901,PLR,PT; max-complexity <= 10) with ratchet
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

gate_python-ruff() {
  local tool_bin config="ruff.toml" baseline="tools/quality/python_ruff_baseline.txt"
  tool_bin="$(tool RUFF)"
  if [ ! -x "$tool_bin" ]; then
    printf 'python-ruff analyzer missing or not executable: %s\n' "$tool_bin" >&2
    return 1
  fi
  if [ ! -f "$config" ]; then
    printf 'python-ruff config missing: %s\n' "$config" >&2
    return 1
  fi
  if [ ! -f "$baseline" ]; then
    printf 'python-ruff baseline missing: %s\n' "$baseline" >&2
    return 1
  fi
  if [ -n "$base_sha" ] && git cat-file -e "${base_sha}:${baseline}" 2>/dev/null; then
    check_python_ruff_baseline_monotonic "$base_sha" "$baseline" || return 1
  fi
  local f subset=0 whole=0 x
  if [ ${#files[@]} -gt 0 ]; then
    for x in "${files[@]}"; do
      if [ "$x" = "$config" ] || [ "$x" = "$baseline" ]; then
        whole=1
        break
      fi
    done
    if [ "$whole" = 1 ]; then
      mapfile -t f < <(git ls-files | grep -E '\.py$' | grep -vE '^\.specify/' || true)
    else
      mapfile -t f < <(pick '\.py$')
      subset=1
    fi
  else
    mapfile -t f < <(pick '\.py$')
  fi
  local existing=() file
  for file in "${f[@]}"; do
    [ -f "$file" ] && existing+=("$file")
  done
  if [ ${#existing[@]} -eq 0 ]; then
    if [ "$subset" = 0 ]; then
      check_python_ruff_ratchet "$baseline" 0 "" ""
      return
    fi
    return 0
  fi
  local out rc=0
  out=$("$tool_bin" check --no-cache --config "$config" --output-format=concise "${existing[@]}" 2>&1) || rc=$?
  if [ "$rc" -gt 1 ]; then
    printf '%s\n' "$out" >&2
    return "$rc"
  fi
  local checked_list
  checked_list=$(printf '%s\n' "${existing[@]}")
  check_python_ruff_ratchet "$baseline" "$subset" "$checked_list" "$out"
}

check_python_ruff_baseline_monotonic() {
  local base_ref="$1" baseline="$2" base_tmp rc=0
  base_tmp=$(mktemp "${TMPDIR:-/tmp}/python-ruff-base.XXXXXX") || return 1
  if ! git show "${base_ref}:${baseline}" >"$base_tmp"; then
    rm -f "$base_tmp"
    return 1
  fi
  awk -v base_file="$base_tmp" '
    /^[[:space:]]*#/ || NF == 0 { next }
    FILENAME == base_file {
      if ($1 == "count" && NF == 4) {
        old_cnt[$2 " " $3] = $4 + 0
      } else if ($1 == "metric" && NF == 5) {
        old_max[$2 " " $3] = $4 + 0
        old_sum[$2 " " $3] = $5 + 0
      }
      next
    }
    $1 == "count" && NF == 4 {
      k = $2 " " $3
      v = $4 + 0
      if (!(k in old_cnt) || v > old_cnt[k]) {
        printf "python-ruff: baseline count increased for %s (was %d, now %d)\n", k, (k in old_cnt ? old_cnt[k] : 0), v > "/dev/stderr"
        failed = 1
      }
      next
    }
    $1 == "metric" && NF == 5 {
      k = $2 " " $3
      mx = $4 + 0
      sm = $5 + 0
      if (!(k in old_max) || mx > old_max[k] || sm > old_sum[k]) {
        printf "python-ruff: baseline metric increased for %s (was max=%d sum=%d, now max=%d sum=%d)\n", k, (k in old_max ? old_max[k] : 0), (k in old_sum ? old_sum[k] : 0), mx, sm > "/dev/stderr"
        failed = 1
      }
      next
    }
    {
      printf "python-ruff: invalid baseline entry: %s\n", $0 > "/dev/stderr"
      failed = 1
    }
    END { exit failed }
  ' "$base_tmp" "$baseline" || rc=$?
  rm -f "$base_tmp"
  return "$rc"
}

check_python_ruff_ratchet() {
  local baseline="$1" subset="$2" checked_list="$3" ruff_out="$4" checked_tmp rc=0
  checked_tmp=$(mktemp "${TMPDIR:-/tmp}/python-ruff-checked.XXXXXX") || return 1
  if [ -n "$checked_list" ]; then
    printf '%s\n' "$checked_list" >"$checked_tmp"
  fi
  awk -v baseline_file="$baseline" -v checked_file="$checked_tmp" -v subset="$subset" '
    FILENAME == baseline_file {
      if ($0 ~ /^[[:space:]]*#/ || NF == 0) next
      if ($1 == "count" && NF == 4 && $3 ~ /^[A-Z]+[0-9]+$/ && $4 ~ /^[1-9][0-9]*$/) {
        k = $2 " " $3
        if (k in base_cnt) {
          printf "python-ruff: duplicate baseline count entry: %s\n", k > "/dev/stderr"
          failed = 1
        }
        base_cnt[k] = $4 + 0
        next
      }
      if ($1 == "metric" && NF == 5 && $3 ~ /^(C901|PLR091[12357])$/ && $4 ~ /^[1-9][0-9]*$/ && $5 ~ /^[1-9][0-9]*$/ && ($5 + 0) >= ($4 + 0)) {
        k = $2 " " $3
        if (k in base_max) {
          printf "python-ruff: duplicate baseline metric entry: %s\n", k > "/dev/stderr"
          failed = 1
        }
        base_max[k] = $4 + 0
        base_sum[k] = $5 + 0
        next
      }
      printf "python-ruff: invalid baseline entry: %s\n", $0 > "/dev/stderr"
      failed = 1
      next
    }
    FILENAME == checked_file {
      if (NF > 0) {
        p = $0
        sub(/^\.\//, "", p)
        checked[p] = 1
      }
      next
    }
    {
      if (NF == 0) next
      if ($0 ~ /^All checks passed!$/ || $0 ~ /^Found [0-9]+ errors?\.$/ || $0 ~ /^\[\*\] [0-9]+ fixable/ || $0 ~ /^[0-9]+ unsafe fix(es)? available with / || $0 ~ /^No fixes available/) next
      if ($0 ~ /^[^[:space:]]+:[0-9]+:[0-9]+: [A-Z]+[0-9]+ /) {
        file = $1
        sub(/:[0-9]+:[0-9]+:$/, "", file)
        sub(/^\.\//, "", file)
        code = $2
        k = file " " code
        act_cnt[k]++
        if (sample_n[k] < 5) {
          samples[k] = samples[k] "  " $0 "\n"
          sample_n[k]++
        }
        if (code ~ /^(C901|PLR091[12357])$/) {
          if (match($0, /\([0-9]+ > [0-9]+\)/)) {
            val = substr($0, RSTART + 1, RLENGTH - 2)
            sub(/ > .*$/, "", val)
            val += 0
            if (!(k in act_max) || val > act_max[k]) act_max[k] = val
            act_sum[k] += val
          } else {
            printf "python-ruff: could not parse metric value: %s\n", $0 > "/dev/stderr"
            failed = 1
          }
        }
        next
      }
      printf "python-ruff: unparsed diagnostic: %s\n", $0 > "/dev/stderr"
      failed = 1
    }
    END {
      for (k in act_cnt) {
        b = (k in base_cnt) ? base_cnt[k] : 0
        if (act_cnt[k] > b) {
          printf "python-ruff: violation ceiling exceeded for %s (actual %d > baseline %d)\n%s", k, act_cnt[k], b, samples[k] > "/dev/stderr"
          failed = 1
        }
      }
      for (k in act_max) {
        bm = (k in base_max) ? base_max[k] : 0
        bs = (k in base_sum) ? base_sum[k] : 0
        if (act_max[k] > bm || act_sum[k] > bs) {
          printf "python-ruff: metric ceiling exceeded for %s (actual max=%d sum=%d > baseline max=%d sum=%d)\n%s", k, act_max[k], act_sum[k], bm, bs, samples[k] > "/dev/stderr"
          failed = 1
        }
      }
      for (k in base_cnt) {
        f = k
        sub(/ [^ ]+$/, "", f)
        if (subset == 1 && !(f in checked)) continue
        a = (k in act_cnt) ? act_cnt[k] : 0
        if (a < base_cnt[k]) {
          printf "python-ruff: stale baseline count for %s (actual %d < baseline %d); tighten %s\n", k, a, base_cnt[k], baseline_file > "/dev/stderr"
          failed = 1
        }
      }
      for (k in base_max) {
        if (!(k in base_cnt)) {
          printf "python-ruff: orphan metric baseline without count for %s\n", k > "/dev/stderr"
          failed = 1
        }
        f = k
        sub(/ [^ ]+$/, "", f)
        if (subset == 1 && !(f in checked)) continue
        am = (k in act_max) ? act_max[k] : 0
        as = (k in act_sum) ? act_sum[k] : 0
        if (am < base_max[k] || as < base_sum[k]) {
          printf "python-ruff: stale baseline metric for %s (actual max=%d sum=%d < baseline max=%d sum=%d); tighten %s\n", k, am, as, base_max[k], base_sum[k], baseline_file > "/dev/stderr"
          failed = 1
        }
      }
      exit failed
    }
  ' "$baseline" "$checked_tmp" - <<<"$ruff_out" || rc=$?
  rm -f "$checked_tmp"
  return "$rc"
}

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
