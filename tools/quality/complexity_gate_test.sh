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

# Whole-tree explicit file lists (as `prek run --all-files` passes) must check
# earlier changed Go files even when HEAD^ only touched non-Go files, while
# still permitting untouched inherited baseline files.
repo2="$TEST_TMPDIR/repo_whole_tree"
git init -q -b main "$repo2"
g2() { git -C "$repo2" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false "$@"; }
gate2() { BUILD_WORKSPACE_DIRECTORY="$repo2" bash "$check" --gate complexity "$@" 2>&1; }

mkdir -p "$repo2/tools/quality"
cp "$repo/safe.go" "$repo2/safe.go"
cat >"$repo2/complex.go" <<'GO'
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
printf '15 complex.go complex\n' >"$repo2/tools/quality/complexity_initial_baseline.txt"
g2 add .
g2 commit -q -m root

# Commit 2 adds a clean new Go file.
printf 'package fixture\n\nfunc cleanNew() int { return 1 }\n' >"$repo2/clean_new.go"
g2 add clean_new.go
g2 commit -q -m add_clean
gate2 complex.go clean_new.go safe.go >/dev/null || fail "whole-tree check failed on untouched inherited + clean new file"

# Commit 3 adds an over-budget Go file; Commit 4 touches only README.md.
cp "$repo2/complex.go" "$repo2/earlier_bad.go"
sed -i 's/func complex(/func earlierBad(/' "$repo2/earlier_bad.go"
g2 add earlier_bad.go
g2 commit -q -m add_bad
printf 'docs\n' >"$repo2/README.md"
g2 add README.md
g2 commit -q -m docs_only

if output=$(gate2 complex.go clean_new.go earlier_bad.go safe.go); then
  fail "whole-tree explicit file check passed despite an earlier over-budget Go file: $output"
fi
grep -q 'earlier_bad.go:' <<<"$output" || fail "earlier over-budget Go file was omitted: $output"

# Untouched inherited file edited in working tree must be rejected by explicit file check.
g2 rm -q earlier_bad.go
g2 commit -q -m remove_bad
printf '\n// Local edit.\n' >>"$repo2/complex.go"
if output=$(gate2 complex.go clean_new.go safe.go); then
  fail "explicit file check accepted an inherited score after local edit: $output"
fi
grep -q 'complex.go:' <<<"$output" || fail "edited inherited file violation was omitted: $output"
g2 checkout -q -- complex.go

# Missing analyzer binary must fail non-zero, never exit 0.
if output=$(BUILD_WORKSPACE_DIRECTORY="$repo2" COMPLEXITY="nonexistent-complexity-bin" bash "$check" --gate complexity safe.go 2>&1); then
  fail "missing complexity analyzer exited 0: $output"
fi
