#!/usr/bin/env bash
# Consumer: the `smoke` step of infra/deploy/cloudbuild-build.yaml.example, which passes
# this to bash inside the worker image as its own user, with no network, before any
# push. It takes the place of the Dockerfile's build-time smoke RUN. No key or
# inference is involved. bazel and bazelisk download on first use, so only their
# presence is checked here.
set -euo pipefail

# entrypoint_verdict <exit status> <output file>: an empty environment must
# reach the launcher and be refused there. Exit 70 alone is not enough: the
# entry point also uses it when the launcher is missing, and only the exact
# refusal shows the launcher ran. A crash, a timeout (124) or a clean exit fails.
entrypoint_verdict() {
  [ "$1" = 70 ] && [ "$(cat "$2")" = 'launcher: refuse: env-missing' ]
}

if [ "${1:-}" = --entrypoint-verdict ]; then
  entrypoint_verdict "$2" "$3"
  exit
fi

workdir="$(mktemp -d)"
cd "$workdir"

[ "$(id -u):$(id -g)" = "65532:65532" ]
[ "$(id -un)" = nonroot ]
[ "$HOME" = /home/nonroot ]
touch "$HOME/.smoke-writable"
rm -f "$HOME/.smoke-writable"

[ "$(timeout 30 opencode --version)" = 1.18.30 ]
git --version
curl --version
bash --version
command -v bazel
command -v bazelisk
for tool in apt apt-get dpkg dpkg-query; do
  if command -v "$tool"; then
    echo "worker smoke: $tool must be absent" >&2
    exit 1
  fi
done

# Compile, link and run, as C toolchain detection and `cc_binary` do.
echo 'int main(void) { return 0; }' >smoke.c
echo '#include <vector>
int main() { std::vector<int> v(1); return v[0]; }' >smoke.cc
gcc -x c -o c-smoke smoke.c
cc -x c -o cc-smoke smoke.c
g++ -x c++ -o cxx-smoke smoke.cc
c++ -x c++ -o cplusplus-smoke smoke.cc
./c-smoke
./cc-smoke
./cxx-smoke
./cplusplus-smoke

python3 -c 'import json, sqlite3, ssl; assert ssl.get_default_verify_paths().cafile; assert ssl.create_default_context().cert_store_stats()["x509_ca"] > 100'
perl -e 'exit 0'
git init -q repository
git -C repository -c user.name=smoke -c user.email=smoke@invalid commit -q --allow-empty -m smoke

status=0
timeout 30 /usr/local/bin/entrypoint >launcher.out 2>&1 || status=$?
if ! entrypoint_verdict "$status" launcher.out; then
  echo "worker smoke: entry point did not reach the launcher (exit $status)" >&2
  cat launcher.out >&2
  exit 1
fi
echo "worker smoke: passed"
