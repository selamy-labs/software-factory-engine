#!/usr/bin/env bash
# Regression for check.sh's proto-breaking gate, with the pinned buf on a toy
# module (no remote deps): a README-only base has no compatibility baseline and
# passes; an existing schema is still compared, so a compatible change passes
# and a breaking one fails, even with a quoted module path or a renamed module
# directory or a non-ASCII proto filename; a base missing from the clone fails.
set -euo pipefail

check="$PWD/$CHECK"
export HOME="$TEST_TMPDIR/home" BUF_CACHE_DIR="$TEST_TMPDIR/buf-cache"
mkdir -p "$HOME"
repo="$TEST_TMPDIR/repo"
git init -q -b main "$repo"
g() { git -C "$repo" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false "$@"; }

printf '# seed\n' >"$repo/README.md"
g add README.md
g commit -q -m seed
seed=$(g rev-parse HEAD)

cat >"$repo/buf.yaml" <<'YAML'
version: v2
modules:
  - path: proto
breaking:
  use:
    - FILE
YAML
mkdir -p "$repo/proto/t/v1"
cat >"$repo/proto/t/v1/t.proto" <<'PROTO'
syntax = "proto3";

package t.v1;

message Item {
  string name = 1;
}
PROTO
g add -A
g commit -q -m schema
schema=$(g rev-parse HEAD)

# check.sh resolves tools against its starting directory (the runfiles), then
# changes into BUILD_WORKSPACE_DIRECTORY itself.
gate() { BUILD_WORKSPACE_DIRECTORY="$repo" bash "$check" --base-sha "$1" --gate proto-breaking 2>&1; }
fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# 1. First adoption: the README-only seed has no baseline.
out=$(gate "$seed") || fail "README-only base should pass: $out"
grep -q "no compatibility baseline" <<<"$out" || fail "missing no-baseline report: $out"

# 2. A compatible change is compared against the existing schema and passes.
sed -i 's/  string name = 1;/  string name = 1;\n  string note = 2;/' "$repo/proto/t/v1/t.proto"
g commit -q -am compatible
out=$(gate "$schema") || fail "compatible change should pass: $out"
! grep -q "no compatibility baseline" <<<"$out" || fail "existing schema must be compared: $out"

# 3. A breaking change against the existing schema fails.
sed -i 's/  string name = 1;/  int64 name = 1;/' "$repo/proto/t/v1/t.proto"
g commit -q -am breaking
if out=$(gate "$schema"); then fail "breaking change should fail: $out"; fi
grep -q "t.proto" <<<"$out" || fail "breaking failure should name the file: $out"
! grep -q "no compatibility baseline" <<<"$out" || fail "existing schema must be compared: $out"

# 4. A quoted module path is valid buf.yaml; at the base it must never hide
#    the existing schema.
sed -i 's/^  - path: proto$/  - path: "proto"/' "$repo/buf.yaml"
sed -i 's/  int64 name = 1;/  string name = 1;/' "$repo/proto/t/v1/t.proto"
g commit -q -am quoted-base
grep -q '^  - path: "proto"$' "$repo/buf.yaml" || fail "fixture: quoted path not written"
quoted=$(g rev-parse HEAD)
sed -i 's/  string name = 1;/  int64 name = 1;/' "$repo/proto/t/v1/t.proto"
g commit -q -am breaking-again
if out=$(gate "$quoted"); then fail "breaking change against a quoted-path base should fail: $out"; fi
grep -q "t.proto" <<<"$out" || fail "quoted-path base must be compared: $out"
! grep -q "no compatibility baseline" <<<"$out" || fail "quoted path must not skip: $out"

# 5. Renaming the module directory (and buf.yaml with it) must not hide the
#    old schema: the base still tracks protos, so buf compares and fails.
g mv proto schema
sed -i 's/^  - path: "proto"$/  - path: schema/' "$repo/buf.yaml"
g commit -q -am renamed-module
out=$(gate "$quoted" || true)
! grep -q "no compatibility baseline" <<<"$out" || fail "renamed module must not skip: $out"
if gate "$quoted" >/dev/null; then fail "renamed module with a breaking change should fail"; fi
grep -q "changed type" <<<"$out" || fail "renamed module must fail on the breaking change: $out"

# 6. A non-ASCII proto filename (git quotes it in plain ls-tree output) is
#    still a baseline: a separate repository whose only schema is café.proto.
repo2="$TEST_TMPDIR/repo2"
git init -q -b main "$repo2"
g2() { git -C "$repo2" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false "$@"; }
cp "$repo/buf.yaml" "$repo2/buf.yaml"
sed -i 's/^  - path: schema$/  - path: proto/' "$repo2/buf.yaml"
mkdir -p "$repo2/proto/t/v1"
printf 'syntax = "proto3";\n\npackage t.v1;\n\nmessage Item {\n  string name = 1;\n}\n' >"$repo2/proto/t/v1/café.proto"
g2 add -A
g2 commit -q -m unicode-schema
unicode=$(g2 rev-parse HEAD)
sed -i 's/  string name = 1;/  int64 name = 1;/' "$repo2/proto/t/v1/café.proto"
g2 commit -q -am unicode-breaking
out=$(BUILD_WORKSPACE_DIRECTORY="$repo2" bash "$check" --base-sha "$unicode" --gate proto-breaking 2>&1) && fail "breaking change to café.proto should fail: $out"
! grep -q "no compatibility baseline" <<<"$out" || fail "non-ASCII proto baseline must not skip: $out"
grep -q "changed type" <<<"$out" || fail "café.proto must be compared by buf: $out"

# 7. A base that is not in the clone fails rather than counting as empty.
if out=$(gate 0000000000000000000000000000000000000001); then fail "missing base should fail: $out"; fi
grep -q "is not in this clone" <<<"$out" || fail "missing-base report: $out"

echo "proto-breaking regression: 7 cases ok"
