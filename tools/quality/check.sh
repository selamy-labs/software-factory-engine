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
go-lint             pre-commit  golangci-lint (gocyclo/gocognit/nestif/exhaustive/revive/gosec/unused) ratchet
ts-eslint           pre-commit  ESLint + @typescript-eslint + @vitest/eslint-plugin ratchet (web/app, web/client)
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

gate_go-lint() {
  local gl_bin ratchet_bin go_bin goroot
  gl_bin="$(tool GOLANGCI_LINT)"
  ratchet_bin="$(tool GOLANGCI_RATCHET)"
  go_bin="$(readlink -f "$(tool GO_BIN)")" || return 1
  goroot="$(dirname "$(dirname "$go_bin")")"

  local whole_tree=1 scope_files=()
  if [ ${#files[@]} -gt 0 ]; then
    whole_tree=0
    local x
    for x in "${files[@]}"; do
      case "$x" in
        .golangci.yml | tools/quality/golangci_lint_ratchet.json)
          whole_tree=1
          ;;
        *.go)
          if [ -f "$x" ]; then
            scope_files+=("$x")
          fi
          ;;
      esac
    done
    if [ "$whole_tree" -eq 0 ] && [ ${#scope_files[@]} -eq 0 ]; then
      return 0
    fi
  fi

  local use_bazel=0
  if [ "${GO_LINT_NO_BAZEL:-0}" != "1" ] && [ -f MODULE.bazel ] && [ -n "${GOPACKAGESDRIVER_RAW:-}" ]; then
    use_bazel=1
  fi

  local pkgs=()
  if [ "$use_bazel" -eq 1 ]; then
    local non_manual_pkgs=()
    mapfile -t non_manual_pkgs < <(bazelisk query --output=package 'kind("^(go_library|go_test) rule$", //... except attr(tags, "[\[\] ,]manual[\[\] ,]|^manual$", //...))' | sort -u) || return 1
    if [ "$whole_tree" -eq 1 ]; then
      local p
      for p in "${non_manual_pkgs[@]}"; do
        pkgs+=("./$p")
      done
    else
      local -A allowed_pkg=()
      local p d
      for p in "${non_manual_pkgs[@]}"; do
        allowed_pkg["$p"]=1
      done
      local -A seen_pkg=()
      for x in "${scope_files[@]}"; do
        d="$(dirname "$x")"
        d="${d#./}"
        if [ -n "${allowed_pkg[$d]:-}" ] && [ -z "${seen_pkg[$d]:-}" ]; then
          seen_pkg["$d"]=1
          pkgs+=("./$d")
        fi
      done
    fi
  else
    if [ "$whole_tree" -eq 1 ]; then
      pkgs=("./...")
    else
      local -A seen_pkg=()
      local d
      for x in "${scope_files[@]}"; do
        d="$(dirname "$x")"
        if [ "$d" = "." ]; then
          d="."
        else
          d="./${d#./}"
        fi
        if [ -z "${seen_pkg[$d]:-}" ]; then
          seen_pkg["$d"]=1
          pkgs+=("$d")
        fi
      done
    fi
  fi

  [ ${#pkgs[@]} -eq 0 ] && return 0

  local tmpdir report driver_wrap base_ratchet rc=0
  tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/go-lint.XXXXXX") || return 1
  report="$tmpdir/report.json"
  driver_wrap="$tmpdir/driver.sh"
  base_ratchet=""

  local env_args=("GOROOT=$goroot" "PATH=$goroot/bin:$PATH")
  if [ "$use_bazel" -eq 1 ]; then
    local raw_driver
    raw_driver="$(readlink -f "$(tool GOPACKAGESDRIVER_RAW)")" || {
      rm -rf "$tmpdir"
      return 1
    }
    cat >"$driver_wrap" <<EOF
#!/usr/bin/env bash
set -euo pipefail
BUILD_WORKSPACE_DIRECTORY="$PWD" BUILD_WORKING_DIRECTORY="$PWD" "$raw_driver" "\$@" | "$ratchet_bin" patch-driver
EOF
    chmod +x "$driver_wrap" || {
      rm -rf "$tmpdir"
      return 1
    }
    env_args+=("GOPACKAGESDRIVER=$driver_wrap" "GOPACKAGESDRIVER_BAZEL=bazelisk")
  fi

  env "${env_args[@]}" "$gl_bin" run \
    --config .golangci.yml \
    --output.json.path "$report" \
    --output.text.path /dev/null \
    --issues-exit-code 0 \
    "${pkgs[@]}" || rc=$?

  if [ "$rc" -eq 0 ]; then
    local check_args=(check --report "$report" --ratchet tools/quality/golangci_lint_ratchet.json --workspace "$PWD")
    if [ -n "$base_sha" ] && git cat-file -e "$base_sha:tools/quality/golangci_lint_ratchet.json" 2>/dev/null; then
      base_ratchet="$tmpdir/base_ratchet.json"
      git show "$base_sha:tools/quality/golangci_lint_ratchet.json" >"$base_ratchet" || rc=$?
      check_args+=(--base-ratchet "$base_ratchet")
    fi
    if [ "$rc" -eq 0 ]; then
      if [ "$whole_tree" -eq 0 ]; then
        "$ratchet_bin" "${check_args[@]}" "${scope_files[@]}" || rc=$?
      else
        "$ratchet_bin" "${check_args[@]}" || rc=$?
      fi
    fi
  fi

  rm -rf "$tmpdir"
  return "$rc"
}

gate_ts-eslint() {
  local whole_tree=1 target_files=()
  if [ ${#files[@]} -gt 0 ]; then
    whole_tree=0
    local x
    for x in "${files[@]}"; do
      case "$x" in
        tsconfig.json | tools/quality/eslint.config.mjs | tools/quality/tsconfig.eslint.json | tools/quality/ts_eslint_ratchet.json)
          whole_tree=1
          ;;
        *.d.ts) ;;
        web/app/*.ts | web/app/*.tsx | web/client/*.ts | web/client/*.tsx)
          [ -f "$x" ] && target_files+=("$x")
          ;;
      esac
    done
  fi
  if [ "$whole_tree" -eq 1 ]; then
    mapfile -t target_files < <(git ls-files web/app web/client | grep -E '\.tsx?$' | grep -vE '\.d\.ts$' || true)
  fi
  [ ${#target_files[@]} -eq 0 ] && return 0

  local args=(check --workspace "$PWD" --ratchet "$PWD/tools/quality/ts_eslint_ratchet.json" --config "$PWD/tools/quality/eslint.config.mjs")
  [ "$whole_tree" -eq 0 ] && args+=(--subset)

  local base_tmp="" rc=0
  if [ -n "$base_sha" ] && git cat-file -e "$base_sha:tools/quality/ts_eslint_ratchet.json" 2>/dev/null; then
    base_tmp=$(mktemp "${TMPDIR:-/tmp}/ts-eslint-base.XXXXXX.json") || return 1
    git show "$base_sha:tools/quality/ts_eslint_ratchet.json" >"$base_tmp" || rc=$?
    args+=(--base-ratchet "$base_tmp")
  fi
  if [ "$rc" -eq 0 ]; then
    BAZEL_BINDIR=. "$(tool TS_ESLINT_RATCHET)" "${args[@]}" -- "${target_files[@]}" || rc=$?
  fi
  [ -n "$base_tmp" ] && rm -f "$base_tmp"
  return "$rc"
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
