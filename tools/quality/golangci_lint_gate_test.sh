#!/usr/bin/env bash
# Deterministic planted-violation proof for the pinned golangci-lint ratchet gate.
set -euo pipefail

runfiles="$PWD"
check_bin="$runfiles/$CHECK"
config_src="$runfiles/$GOLANGCI_CONFIG"
ratchet_bin="$runfiles/$GOLANGCI_RATCHET"
go_bin="$(readlink -f "$runfiles/$GO_BIN")"
goroot="$(dirname "$(dirname "$go_bin")")"

tmp="$(mktemp -d "${TMPDIR:-/tmp}/golangci-gate-test.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT

repo="$tmp/repo"
mkdir -p "$repo/tools/quality" "$tmp/gocache" "$tmp/glcache"
cp "$config_src" "$repo/.golangci.yml"

export GO_LINT_NO_BAZEL=1 GOPROXY=off GOCACHE="$tmp/gocache" GOLANGCI_LINT_CACHE="$tmp/glcache"

git -C "$repo" init -q
git -C "$repo" config user.email "test@example.com"
git -C "$repo" config user.name "Test"

printf 'module example.com/planted\ngo 1.26.0\n' >"$repo/go.mod"
printf '{"version":1,"linters":["exhaustive","gocognit","gocyclo","gosec","nestif","revive","unused"],"files":{}}\n' \
  >"$repo/tools/quality/golangci_lint_ratchet.json"
printf 'package planted\n\nfunc Add(a, b int) int { return a + b }\n' >"$repo/clean.go"

git -C "$repo" add -A
git -C "$repo" commit -q -m "base clean"
base_sha="$(git -C "$repo" rev-parse HEAD)"

run_gate() { (cd "$runfiles" && BUILD_WORKSPACE_DIRECTORY="$repo" "$check_bin" "$@"); }
fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# 1. Clean repo passes with empty ratchet.
run_gate --gate go-lint || fail "clean repo should pass"

# 2. Planted violations across all 7 enabled linters must fail non-zero.
cat >"$repo/planted.go" <<'EOF'
package planted

import (
	"fmt"
	"os"
)

type Status int

const (
	StatusPending Status = iota
	StatusRunning
	StatusDone
)

func HighComplexity(x int) int {
	if x == 1 { return 1 }
	if x == 2 { return 2 }
	if x == 3 { return 3 }
	if x == 4 { return 4 }
	if x == 5 { return 5 }
	if x == 6 { return 6 }
	if x == 7 { return 7 }
	if x == 8 { return 8 }
	if x == 9 { return 9 }
	if x == 10 { return 10 }
	if x == 11 { return 11 }
	return 0
}

func DeepNest(a, b, c, d bool) int {
	if a { if b { if c { if d { return 1 } } } }
	return 0
}

func NonExhaustive(s Status) string {
	switch s {
	case StatusPending: return "pending"
	case StatusRunning: return "running"
	}
	return ""
}

func ElseAfterReturn(ok bool) int {
	if ok { return 1 } else { return 2 }
}

func ReadUnsafe(p string) ([]byte, error) { return os.ReadFile(p) }
func deadHelper() string                  { return fmt.Sprintf("unused") }
EOF

out=""
if out="$(run_gate --gate go-lint 2>&1)"; then
  fail "planted violations should have failed"
fi
for linter in exhaustive gocognit gocyclo gosec nestif revive unused; do
  grep -q "planted.go $linter:" <<<"$out" || fail "missing $linter failure in output: $out"
done

# 3. Exact ratchet passes whole-tree; --base-sha rejects loosened ratchet.
report="$tmp/planted-report.json"
(cd "$repo" && env GOROOT="$goroot" PATH="$goroot/bin:$PATH" \
  "$runfiles/$GOLANGCI_LINT" run --config .golangci.yml --output.json.path "$report" --output.text.path /dev/null --issues-exit-code 0 ./...)
"$ratchet_bin" generate --report "$report" --out "$repo/tools/quality/golangci_lint_ratchet.json" --workspace "$repo"
run_gate --gate go-lint || fail "exact ratchet should pass"

out=""
if out="$(run_gate --base-sha "$base_sha" --gate go-lint 2>&1)"; then
  fail "loosened ratchet vs --base-sha should have failed"
fi
grep -q "ratchet count increased" <<<"$out" || fail "expected monotonic rejection, got: $out"

# 4. Complexity increase on already-ratcheted function (12 -> 13) fails even with count=1.
sed -i 's/if x == 11 { return 11 }/if x == 11 { return 11 }\n\tif x == 12 { return 12 }/' "$repo/planted.go"
out=""
if out="$(run_gate --gate go-lint 2>&1)"; then
  fail "complexity increase on ratcheted function should have failed"
fi
grep -q "planted.go gocyclo: complexity ceiling exceeded" <<<"$out" || fail "expected gocyclo complexity ceiling failure, got: $out"
grep -q "planted.go gocognit: complexity ceiling exceeded" <<<"$out" || fail "expected gocognit complexity ceiling failure, got: $out"

# 5. Stale baseline fails whole-tree; subset pre-commit mode on clean file passes.
sed -i '/func deadHelper/d; /"fmt"/d; /if x == 12/d' "$repo/planted.go"
out=""
if out="$(run_gate --gate go-lint 2>&1)"; then
  fail "stale ratchet ceiling should have failed whole-tree"
fi
grep -q "planted.go unused: stale ratchet ceiling" <<<"$out" || fail "expected stale unused ceiling failure, got: $out"
run_gate --gate go-lint clean.go || fail "subset pre-commit check on clean file should pass"

echo "ok    golangci_lint_gate_test (all planted-violation and ratchet proofs passed)"
