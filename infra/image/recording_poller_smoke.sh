#!/usr/bin/env bash
# Smoke-test the recording poller OCI image as UID 65532 with no network
# and no credentials, verifying static binary startup, strict policy read,
# and fail-closed usage validation.
set -euo pipefail

image="${1:-factory-recording-poller:smoke}"
policy="$(mktemp)"
trap 'rm -f "$policy"' EXIT
printf '{}\n' >"$policy"
chmod 0644 "$policy"

rc=0
bare_out="$(docker run --rm --network=none "$image" 2>&1)" || rc=$?
if [ "$rc" -ne 1 ] || [[ "$bare_out" != *"recording-poller: usage:"* ]]; then
  echo "unexpected bare entrypoint smoke verdict (rc=$rc): $bare_out" >&2
  exit 1
fi

env_args=(
  -e FACTORY_PROJECT=example-project
  -e FACTORY_REGION=us-central1
  -e FACTORY_RECORDING_PUBLISHER_JOB=factory-recording-publisher
  -e FACTORY_PUBLISHER_APP_ID=42
  -e FACTORY_PUBLISHER_APP_KEY_SECRET=projects/example-project/secrets/factory-publisher-app-key
)

rc=0
missing_out="$(docker run --rm --network=none "${env_args[@]}" "$image" 2>&1)" || rc=$?
if [ "$rc" -ne 1 ] || [[ "$missing_out" != *"read mounted target policy:"* ]]; then
  echo "unexpected missing-policy smoke verdict (rc=$rc): $missing_out" >&2
  exit 1
fi

mounted_out="$(docker run --rm --network=none "${env_args[@]}" -v "$policy:/etc/factory/recording-targets.json:ro" "$image" 2>&1)"
if [[ "$mounted_out" != *'"targets":0'* ]] || [[ "$mounted_out" != *'"dispatched":0'* ]]; then
  echo "unexpected mounted-policy smoke output: $mounted_out" >&2
  exit 1
fi
