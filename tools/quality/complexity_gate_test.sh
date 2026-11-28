#!/usr/bin/env bash
set -euo pipefail

check="$PWD/$CHECK"
export HOME="$TEST_TMPDIR/home"
repo="$TEST_TMPDIR/repo"
mkdir -p "$HOME"
git init -q -b main "$repo"
g() { git -C "$repo" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false "$@"; }
gate() { BUILD_WORKSPACE_DIRECTORY="$repo" bash "$check" --gate complexity "$@" 2>&1; }
fail() {
  echo "FAIL: $*" >&2
  exit 1
}

printf 'package fixture\n' >"$repo/safe.go"
mkdir -p "$repo/tools/quality"
baseline="$repo/tools/quality/complexity_initial_baseline.txt"
printf '# No inherited functions\n' >"$baseline"
cat >"$repo/complex.go" <<'GO'
package fixture

func complex(a bool) {
	if a {
		if a {
			if a {
				if a {
					if a {
						return
					}
				}
			}
		}
	}
}
GO
cp "$repo/complex.go" "$repo/example_test.go"
g add .
g commit -q -m root
root=$(g rev-parse HEAD)

if output=$(gate); then
  fail "the clean root checkout passed: $output"
fi
grep -q 'complex.go:' <<<"$output" || fail "the root violation was missing: $output"
! grep -q 'example_test.go:' <<<"$output" || fail "a Go test file was checked: $output"
grep -q '^FAIL  complexity$' <<<"$output" || fail "the analyzer failure was lost: $output"
gate safe.go >/dev/null || fail "the explicit file list was ignored"

printf '15 complex.go complex\n' >"$baseline"
output=$(gate) || fail "an exact inherited root entry was refused: $output"
grep -q '^inherited initial complexity:' <<<"$output" || fail "the inherited entry was omitted: $output"

printf '14 complex.go complex\n' >"$baseline"
if output=$(gate); then
  fail "the root checkout exceeded an inherited score: $output"
fi
grep -q 'complex.go:' <<<"$output" || fail "the increased score was omitted: $output"

printf '15 complex.go complex\n' >"$baseline"
printf '\n// Edit an inherited file.\n' >>"$repo/complex.go"
g commit -q -am edit
if output=$(gate --base-sha "$root"); then
  fail "the diff gate accepted an inherited score: $output"
fi
grep -q 'complex.go:' <<<"$output" || fail "the diff violation was omitted: $output"
