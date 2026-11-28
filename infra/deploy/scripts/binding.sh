#!/usr/bin/env bash
# Bind a saved plan to the exact manifest, infrastructure revision, and profile.
# The planning stage writes the binding. The apply stage recomputes it and
# requires an exact match.
#
# Usage: binding.sh <revision> <tfplan> <release.json> <standard-v1.json> <output>
#
# Byte format. Let hex() be lower-case hexadecimal SHA-256 of a file's bytes.
# The binding input is exactly these four lines, each terminated by "\n":
#
#   tfplan:<hex(tfplan)>
#   release:<hex(release.json)>
#   infra_revision:<infra_revision from release.json>
#   profile:<hex(standard-v1.json)>
#
# binding_sha256 = hex(SHA-256(binding input)). The output file is one line,
# keys in this order, no whitespace, terminated by "\n":
#
#   {"revision":"<revision>","infra_revision":"<r>","tfplan_sha256":"<h>",
#    "release_sha256":"<h>","profile_sha256":"<h>","binding_sha256":"<h>"}
#
# Before writing, the script checks that `profile_digest` in the manifest
# equals "sha256:" + hex(standard-v1.json); a manifest that names a profile
# other than the one at this commit is refused.
set -euo pipefail

revision="${1:?revision}"
tfplan="${2:?tfplan}"
release="${3:?release.json}"
profile="${4:?standard-v1.json}"
output="${5:?output}"

for tool in jq sha256sum; do
  command -v "$tool" >/dev/null || {
    echo "refuse: $tool is not available in this build step" >&2
    exit 1
  }
done

hex() { sha256sum "$1" | cut -d' ' -f1; }

infra_revision="$(jq -er '.infra_revision' "$release")"
profile_digest="$(jq -er '.profile_digest' "$release")"
if ! [[ "$infra_revision" =~ ^[0-9a-f]{40}$ ]]; then
  echo "refuse: release.json infra_revision is not a full commit SHA" >&2
  exit 1
fi

tfplan_sha="$(hex "$tfplan")"
release_sha="$(hex "$release")"
profile_sha="$(hex "$profile")"

if [ "$profile_digest" != "sha256:$profile_sha" ]; then
  echo "refuse: release.json profile_digest $profile_digest does not match the profile at this commit (sha256:$profile_sha)" >&2
  exit 1
fi

binding_sha="$(
  printf 'tfplan:%s\nrelease:%s\ninfra_revision:%s\nprofile:%s\n' \
    "$tfplan_sha" "$release_sha" "$infra_revision" "$profile_sha" | sha256sum | cut -d' ' -f1
)"

printf '{"revision":"%s","infra_revision":"%s","tfplan_sha256":"%s","release_sha256":"%s","profile_sha256":"%s","binding_sha256":"%s"}\n' \
  "$revision" "$infra_revision" "$tfplan_sha" "$release_sha" "$profile_sha" "$binding_sha" >"$output"
echo "binding $binding_sha (revision $revision, infra_revision $infra_revision)"
