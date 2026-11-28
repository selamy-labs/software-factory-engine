#!/usr/bin/env bash
# Consumer: the worker image (//infra/image:worker_image), as its
# entry point; Batch starts it for every attempt the controller renders
# (contracts/job.md, *Launcher*). It does one thing: replace itself with the
# launcher binary. If the launcher is not in the image (T027 has not landed,
# or the build staged nothing) the attempt fails explicitly with exit 70
# (EX_SOFTWARE) so the controller records INFRA_FAILURE; it never exits 0
# without running a job (constitution IV: a deliberately unimplemented path
# fails when reached).
set -euo pipefail

launcher=/usr/local/bin/launcher
if [ ! -x "$launcher" ]; then
  echo "worker image: $launcher is missing; this image was built before //cmd/launcher (T027) and cannot run an attempt" >&2
  exit 70
fi
exec "$launcher" "$@"
