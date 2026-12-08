#!/usr/bin/env bash
# Planted-violation and ratchet regression for check.sh's python-ruff gate:
# proves pinned ruff rejects complexity > 10 (C901), PLR, PT, and syntax
# errors, enforces exact count + complexity/size metric ceilings, rejects stale
# entries, and rejects baseline regressions against --base-sha.
set -euo pipefail

check="$PWD/$CHECK"
ruff_cfg="$PWD/$RUFF_CONFIG"
export HOME="$TEST_TMPDIR/home"
repo="$TEST_TMPDIR/repo"
mkdir -p "$HOME" "$repo/tools/quality"
git init -q -b main "$repo"
g() { git -C "$repo" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false "$@"; }
gate() { BUILD_WORKSPACE_DIRECTORY="$repo" bash "$check" --gate python-ruff "$@" 2>&1; }
gate_with_base() {
  local base="$1"
  shift
  BUILD_WORKSPACE_DIRECTORY="$repo" bash "$check" --base-sha "$base" --gate python-ruff "$@" 2>&1
}
fail() {
  echo "FAIL: $*" >&2
  exit 1
}

cp "$ruff_cfg" "$repo/ruff.toml"
baseline="$repo/tools/quality/python_ruff_baseline.txt"
printf '# Empty baseline\n' >"$baseline"

cat >"$repo/clean.py" <<'PY'
def add(left: int, right: int) -> int:
    return left + right
PY
g add .
g commit -q -m clean

# 1. Clean Python file passes with empty baseline.
out=$(gate) || fail "clean Python file should pass: $out"
grep -q '^ok    python-ruff$' <<<"$out" || fail "missing ok line: $out"

# 2. Planted violation: C901 (>10), PLR0913, PLR2004, PT018 fails non-zero.
cat >"$repo/planted_bad.py" <<'PY'
def classify(a, b, c, d, e, f):
    total = 0
    if a == 42:
        total += 1
    if b:
        total += 2
    if c:
        total += 3
    if d:
        total += 4
    if e:
        total += 5
    if f:
        total += 6
    if a and b:
        total += 7
    if b and c:
        total += 8
    if c and d:
        total += 9
    if d and e:
        total += 10
    if e and f:
        total += 11
    if a and f:
        total += 12
    if b and f:
        total += 13
    return total


def test_planted_assertion():
    assert classify(42, 1, 1, 1, 1, 1) > 0 and True
PY
g add planted_bad.py
if out=$(gate); then
  fail "planted violation passed unexpectedly: $out"
fi
grep -q 'planted_bad.py:.*C901' <<<"$out" || fail "missing C901 violation: $out"
grep -q 'planted_bad.py:.*PLR0912' <<<"$out" || fail "missing PLR0912 violation: $out"
grep -q 'planted_bad.py:.*PLR0913' <<<"$out" || fail "missing PLR0913 violation: $out"
grep -q 'planted_bad.py:.*PLR2004' <<<"$out" || fail "missing PLR2004 violation: $out"
grep -q 'planted_bad.py:.*PT018' <<<"$out" || fail "missing PT018 violation: $out"
grep -q '^FAIL  python-ruff$' <<<"$out" || fail "missing FAIL line: $out"

# 3. Syntax error fails closed (unparsed diagnostic).
printf 'def broken(:\n' >"$repo/syntax_err.py"
g add syntax_err.py
if out=$(gate syntax_err.py); then
  fail "syntax error passed unexpectedly: $out"
fi
grep -q 'unparsed diagnostic' <<<"$out" || fail "syntax error did not fail closed: $out"
g rm -qf syntax_err.py

# 4. Recording exact baseline counts + metrics passes.
cat >"$baseline" <<'BASE'
count planted_bad.py C901 1
count planted_bad.py PLR0912 1
count planted_bad.py PLR0913 1
count planted_bad.py PLR0917 1
count planted_bad.py PLR2004 1
count planted_bad.py PT018 1
metric planted_bad.py C901 14 14
metric planted_bad.py PLR0912 13 13
metric planted_bad.py PLR0913 6 6
metric planted_bad.py PLR0917 6 6
BASE
g add .
g commit -q -m baselined
base_rev=$(g rev-parse HEAD)

out=$(gate) || fail "exact baseline should pass: $out"
grep -q '^ok    python-ruff$' <<<"$out" || fail "missing ok on exact baseline: $out"

# 5. Pre-commit subset mode on clean.py does not flag unchecked baselined file.
out=$(gate clean.py) || fail "subset mode on clean.py should pass: $out"

# 6. Bumping C901 complexity inside an already-baselined function fails even
#    though the violation count stays 1.
sed -i 's/return total/if a or f:\n        total += 12\n    return total/' "$repo/planted_bad.py"
if out=$(gate); then
  fail "complexity score increase passed unexpectedly: $out"
fi
grep -q 'metric ceiling exceeded for planted_bad.py C901' <<<"$out" || fail "missing metric increase error: $out"
g checkout -- planted_bad.py

# 7. Fixing violations without tightening the baseline fails (stale entry).
printf 'def classify() -> int:\n    return 0\n' >"$repo/planted_bad.py"
if out=$(gate); then
  fail "stale baseline passed unexpectedly: $out"
fi
grep -q 'stale baseline' <<<"$out" || fail "missing stale baseline error: $out"

# 8. Raising a baseline ceiling relative to --base-sha fails monotonic check.
g checkout -- planted_bad.py
sed -i 's/^count planted_bad.py PT018 1$/count planted_bad.py PT018 2/' "$baseline"
if out=$(gate_with_base "$base_rev"); then
  fail "raised baseline ceiling passed unexpectedly: $out"
fi
grep -q 'baseline count increased' <<<"$out" || fail "missing monotonic baseline error: $out"

# 9. Lowering the baseline after fixing violations passes with --base-sha.
printf 'def classify() -> int:\n    return 0\n' >"$repo/planted_bad.py"
printf '# All fixed\n' >"$baseline"
out=$(gate_with_base "$base_rev") || fail "tightened baseline should pass: $out"

echo "python-ruff gate regression: 9 cases ok"
