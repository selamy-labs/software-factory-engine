#!/usr/bin/env bash
# Install identical, pinned OpenTofu and jq binaries for plan and apply.
#
# Usage: install_tools.sh <destination directory>
#
# The checksums come from the upstream OpenTofu and jq releases.
set -euo pipefail

TOFU_VERSION="1.9.0"
TOFU_SHA256="48b1e2ec8dd23c107d350432b8d73a4393ef014f8eaee063bdf1d8f481083a42"
JQ_VERSION="1.8.1"
JQ_SHA256="020468de7539ce70ef1bceaf7cde2e8c4f2ca6c3afb84642aabc5c97d9fc2a0d"

dest="${1:?usage: install_tools.sh <destination directory>}"
mkdir -p "$dest"

# fetch <url> <sha256> <output path>: download and refuse on a digest mismatch.
fetch() {
  local url="$1" sum="$2" out="$3"
  curl -fsSL --retry 3 -o "$out" "$url"
  echo "$sum  $out" | sha256sum -c --quiet
}

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fetch "https://github.com/opentofu/opentofu/releases/download/v${TOFU_VERSION}/tofu_${TOFU_VERSION}_linux_amd64.tar.gz" \
  "$TOFU_SHA256" "$tmp/tofu.tar.gz"
tar -xzf "$tmp/tofu.tar.gz" -C "$tmp" tofu
install -m 0755 "$tmp/tofu" "$dest/tofu"

fetch "https://github.com/jqlang/jq/releases/download/jq-${JQ_VERSION}/jq-linux-amd64" \
  "$JQ_SHA256" "$tmp/jq"
install -m 0755 "$tmp/jq" "$dest/jq"

"$dest/tofu" version
"$dest/jq" --version
