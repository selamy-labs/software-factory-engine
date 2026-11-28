#!/usr/bin/env bash
# Fetch the infrastructure repository at the SHA pinned by the release.
# Usage: fetch_infrastructure.sh <project id> <region> <connection> \
#   <repository link> <infra revision> <destination> <GitHub owner/repo>
# The Cloud Build connection supplies a short-lived token for its linked
# repository. Git reads the token through a credential helper.
set -euo pipefail

project="${1:?project id}"
region="${2:?region}"
connection="${3:?connection}"
repository="${4:?repository link}"
infra_revision="${5:?infra_revision}"
dest="${6:?destination directory}"
github_repo="${7:?GitHub owner/repository}"

if ! [[ "$infra_revision" =~ ^[0-9a-f]{40}$ ]]; then
  echo "refuse: infra_revision must be a full 40-hex commit SHA, got '$infra_revision'" >&2
  exit 1
fi
if ! [[ "$github_repo" =~ ^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9][A-Za-z0-9._-]*$ ]]; then
  echo "refuse: configure the connected GitHub owner/repository" >&2
  exit 1
fi
for tool in curl gcloud git jq; do
  command -v "$tool" >/dev/null || {
    echo "refuse: $tool is not available in this build step" >&2
    exit 1
  }
done

endpoint="https://cloudbuild.googleapis.com/v2/projects/${project}/locations/${region}/connections/${connection}/repositories/${repository}:accessReadToken"
INFRA_READ_TOKEN="$(
  curl -fsS --retry 3 -X POST -H "Content-Length: 0" \
    -H "Authorization: Bearer $(gcloud auth print-access-token)" \
    "$endpoint" | jq -er '.token'
)"
export INFRA_READ_TOKEN
# The helper prints the token from the environment; git never sees it as an
# argument. `x-access-token` is the fixed username GitHub expects for an App
# installation token.
helper='!f() { printf "username=x-access-token\npassword=%s\n" "$INFRA_READ_TOKEN"; }; f'

rm -rf "$dest"
mkdir -p "$dest"
git -C "$dest" init -q
git -C "$dest" -c credential.helper="$helper" \
  fetch -q --depth 1 "https://github.com/${github_repo}.git" "$infra_revision"
git -C "$dest" checkout -q FETCH_HEAD
unset INFRA_READ_TOKEN

fetched="$(git -C "$dest" rev-parse HEAD)"
echo "infrastructure fetched at $fetched"
if [ "$fetched" != "$infra_revision" ]; then
  echo "refuse: fetched HEAD $fetched does not equal infra_revision $infra_revision" >&2
  exit 1
fi
