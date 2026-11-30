#!/usr/bin/env bash
# Smoke-test the recording publisher OCI image as UID 65532 with no network
# and no credentials, verifying python3, shared libs, TLS roots, and imports.
set -euo pipefail

image="${1:-factory-recording-publisher:smoke}"
policy="$(mktemp)"
trap 'rm -f "$policy"' EXIT
printf '{}\n' >"$policy"
chmod 0644 "$policy"

docker run --rm --network=none --entrypoint /usr/bin/python3 "$image" -E -s -B /opt/factory/recording/publish_recording.py --help >/dev/null

docker run --rm --network=none \
  -e PATH=/usr/bin:/bin \
  -e SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt \
  --entrypoint /usr/bin/python3 "$image" \
  -E -s -B -c "import os, ssl, sys, tempfile; uid, gid = os.getuid(), os.getgid(); assert uid == 65532 and gid == 65532, f'uid/gid={uid}:{gid}'; cas = ssl.create_default_context().cert_store_stats()['x509_ca']; assert cas > 100, f'x509_ca={cas}'; tempfile.TemporaryDirectory().cleanup(); sys.path.insert(0, '/opt/factory/recording'); import publish_recording, app_run, app_writer, comment_renderer, evidence_schema"

rc=0
bare_out="$(docker run --rm --network=none "$image" 2>&1)" || rc=$?
if [ "$rc" -ne 1 ] || [[ "$bare_out" != *"read mounted target policy:"* ]]; then
  echo "unexpected bare entrypoint smoke verdict (rc=$rc): $bare_out" >&2
  exit 1
fi

rc=0
mounted_out="$(docker run --rm --network=none -v "$policy:/etc/factory/recording-targets.json:ro" "$image" 2>&1)" || rc=$?
if [ "$rc" -ne 1 ] || [[ "$mounted_out" != *"expected repository, PR number, run ID and attempt"* ]]; then
  echo "unexpected mounted entrypoint smoke verdict (rc=$rc): $mounted_out" >&2
  exit 1
fi
