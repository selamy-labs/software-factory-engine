#!/usr/bin/env bash
# Planted-violation and allowlist-ratchet regression for check.sh's
# bazel-unused-targets gate: proves unreferenced Bazel targets fail non-zero,
# stale entry-points and stale allowlist entries fail closed, malformed lines
# fail closed, and new legacy-unused entries are rejected against --base-sha.
set -euo pipefail

check="$PWD/$CHECK"
export HOME="$TEST_TMPDIR/home"
repo="$TEST_TMPDIR/repo"
fake_bazel="$TEST_TMPDIR/fake-bazel"
mkdir -p "$HOME" "$repo/tools/quality"
git init -q -b main "$repo"
g() { git -C "$repo" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false "$@"; }

# Deterministic Bazel query double reading graph.txt in the fixture repo:
#   rule <label> <is_test:0|1>
#   edge <from_label> <to_label>
cat >"$fake_bazel" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[ "${1:-}" = "query" ] || {
  echo "unexpected subcommand: ${1:-}" >&2
  exit 2
}
expr="${2:-}"
graph="graph.txt"
[ -f "$graph" ] || {
  echo "missing $graph" >&2
  exit 2
}
awk -v expr="$expr" '
  $1 == "rule" {
    rules[$2] = 1
    if ($3 == "1") tests[$2] = 1
  }
  $1 == "edge" {
    adj[$2, ++deg[$2]] = $3
  }
  END {
    if (expr !~ /except deps\(/) {
      for (r in rules) print r
      exit 0
    }
    # Seed BFS with all test rules plus any explicit "+ //label" roots in expr.
    head = 1
    tail = 0
    for (t in tests) {
      if (!(t in vis)) {
        vis[t] = 1
        q[++tail] = t
      }
    }
    rest = expr
    while (match(rest, /\+ \/\/[a-zA-Z0-9_.\/-]*:[a-zA-Z0-9_.\/+-]+/)) {
      lbl = substr(rest, RSTART + 2, RLENGTH - 2)
      if (!(lbl in rules)) {
        printf "ERROR: no such target %s\n", lbl > "/dev/stderr"
        exit 1
      }
      if (!(lbl in vis)) {
        vis[lbl] = 1
        q[++tail] = lbl
      }
      rest = substr(rest, RSTART + RLENGTH)
    }
    while (head <= tail) {
      u = q[head++]
      for (i = 1; i <= deg[u]; i++) {
        v = adj[u, i]
        if (!(v in vis)) {
          vis[v] = 1
          q[++tail] = v
        }
      }
    }
    for (r in rules) {
      if (!(r in vis)) print r
    }
  }
' "$graph"
SH
chmod +x "$fake_bazel"

gate() {
  BUILD_WORKSPACE_DIRECTORY="$repo" BAZEL_BIN="$fake_bazel" bash "$check" --gate bazel-unused-targets 2>&1
}
gate_with_base() {
  BUILD_WORKSPACE_DIRECTORY="$repo" BAZEL_BIN="$fake_bazel" bash "$check" --base-sha "$1" --gate bazel-unused-targets 2>&1
}
fail() {
  echo "FAIL: $*" >&2
  exit 1
}

allowlist="$repo/tools/quality/bazel_unused_targets_allowlist.txt"
cat >"$repo/graph.txt" <<'GRAPH'
rule //:check 0
rule //tools/quality:check 0
rule //pkg:lib 0
rule //pkg:lib_test 1
rule //pkg:lib_types 0
rule //pkg:sources 0
edge //:check //tools/quality:check
edge //pkg:lib_test //pkg:lib
GRAPH

cat >"$allowlist" <<'ALLOW'
entry-point //:check Umbrella check entry point
macro-generated //pkg:lib_types Implicit _types target
legacy-unused //pkg:sources Pre-existing dead sources filegroup
ALLOW

g add .
g commit -q -m baseline
base_rev=$(g rev-parse HEAD)

# 1. Clean graph matching allowlist passes.
out=$(gate) || fail "baseline graph should pass: $out"
grep -q '^ok    bazel-unused-targets$' <<<"$out" || fail "missing ok line: $out"

# 2. Planted unreferenced target fails non-zero.
printf 'rule //pkg:planted_unused_target 0\n' >>"$repo/graph.txt"
if out=$(gate); then
  fail "planted unused target passed unexpectedly: $out"
fi
grep -q 'unreferenced Bazel target: //pkg:planted_unused_target' <<<"$out" || fail "missing planted target diagnostic: $out"
grep -q '^FAIL  bazel-unused-targets$' <<<"$out" || fail "missing FAIL line: $out"

# 3. Referencing the planted target from a test makes it pass.
printf 'edge //pkg:lib_test //pkg:planted_unused_target\n' >>"$repo/graph.txt"
out=$(gate) || fail "referenced target should pass: $out"

# 4. Stale legacy-unused entry fails when target becomes reachable or removed.
g checkout -- graph.txt
printf 'edge //pkg:lib_test //pkg:sources\n' >>"$repo/graph.txt"
if out=$(gate); then
  fail "stale legacy-unused allowlist entry passed unexpectedly: $out"
fi
grep -q 'stale legacy-unused allowlist entry.*//pkg:sources' <<<"$out" || fail "missing stale legacy-unused diagnostic: $out"

# 5. Stale entry-point fails if already reached by tests.
g checkout -- graph.txt
printf 'edge //pkg:lib_test //:check\n' >>"$repo/graph.txt"
if out=$(gate); then
  fail "entry-point already covered by test passed unexpectedly: $out"
fi
grep -q 'stale entry-point (already reached by tests): //:check' <<<"$out" || fail "missing stale entry-point diagnostic: $out"

# 6. Malformed allowlist line fails closed.
g checkout -- graph.txt
printf 'unknown-category //pkg:x missing\n' >>"$allowlist"
if out=$(gate); then
  fail "malformed allowlist entry passed unexpectedly: $out"
fi
grep -q 'invalid allowlist entry' <<<"$out" || fail "missing invalid allowlist diagnostic: $out"

# 7. Adding a new legacy-unused entry relative to --base-sha fails monotonic check.
g checkout -- graph.txt "$allowlist"
printf 'rule //pkg:new_dead_target 0\n' >>"$repo/graph.txt"
printf 'legacy-unused //pkg:new_dead_target Attempt to add new debt\n' >>"$allowlist"
if out=$(gate_with_base "$base_rev"); then
  fail "new legacy-unused allowlist entry passed unexpectedly: $out"
fi
grep -q 'new legacy-unused allowlist entry forbidden: //pkg:new_dead_target' <<<"$out" || fail "missing monotonic legacy-unused diagnostic: $out"

# 8. Deleting a legacy-unused target and removing its allowlist line passes with --base-sha.
g checkout -- graph.txt "$allowlist"
sed -i '/\/\/pkg:sources/d' "$repo/graph.txt" "$allowlist"
out=$(gate_with_base "$base_rev") || fail "shrunk allowlist should pass: $out"

echo "bazel-unused-targets gate regression: 8 cases ok"
