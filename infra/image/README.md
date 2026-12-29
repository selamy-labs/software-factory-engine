# Images

Bazel builds all five `oci_image` targets with `rules_oci`; there is no Dockerfile and no
image step outside the graph. `factory-build` only orders Bazel, a smoke run and
the push (`../deploy/cloudbuild-build.yaml.example`). Local, CI and Cloud Build run the
same targets. Two clean output bases on one host gave identical digests; another
host is untested.

```sh
bazelisk build //infra/image:images //infra/image:recording_publisher_image //infra/image:recording_poller_image
bazelisk test //infra/image:image_test   # inspect the real outputs
```

| Target | Base | Adds |
| --- | --- | --- |
| `:controller_image` | `distroless/static-debian12:nonroot` by digest | static binary, job profile, model keys, tenants, rubric |
| `:publisher_image` | same | static binary, tenants, rubric |
| `:recording_publisher_image` | `debian:bookworm-slim` by digest | static binary, Python 3.11 runtime packages, CA certs, recording scripts |
| `:recording_poller_image` | `distroless/static-debian12:nonroot` by digest | static binary |
| `:worker_image` | `debian:bookworm-slim` by digest | the packages below, bazelisk, OpenCode, launcher, entry point, `nonroot` |

## Pins

| Input | Pinned by |
| --- | --- |
| Base images | `oci.pull` digest in `MODULE.bazel` |
| Debian packages | Snapshot URL and SHA-256 per package in `MODULE.bazel.lock`, resolved once by `apt.install` and verified against `keys/debian-archive-keyring.gpg` |
| bazelisk, OpenCode | URL and SHA-256 in `MODULE.bazel` |
| Go binaries | `pure`, `goos` and `goarch` on the `go_binary`; `-c` and `--strip` still change the bytes, so every runner builds in the default mode |

`MODULE.bazel` lists every package the base image lacks, one by one, because
transitive resolution would also pull in `dpkg` and `debconf`. To change one:
edit the list and the snapshot date, then run
`bazelisk mod deps --lockfile_mode=update` where `gpgv` is on `PATH`. A fresh
checkout needs neither the Debian indexes nor `gpgv`, because the lock holds
the result.

## What `apt-get` did that this must do by hand

Bazel unpacks packages and never runs their maintainer scripts:

| Script effect | Here |
| --- | --- |
| `cc`, `c++`, `c89`, `c99` and `/lib/cpp` alternatives | links in `:worker_tools_layer` |
| `update-ca-certificates` | `cacerts` writes the bundle; `/usr/lib/ssl/cert.pem` links it for OpenSSL, because no hashed directory exists |
| `/etc/ld.so.cache` | not refreshed; the loader falls back to the default directories. Runtime evidence only |
| `dpkg` status | base status kept; added packages in `/var/lib/dpkg/status.d` |
| `.pyc` compilation | not done; Python compiles on import |

`apt`, `dpkg` and `update-alternatives` are hidden with OCI whiteouts in the last
layer. As with the `rm` it replaced, their bytes stay in the base layer.

## Evidence, and its limit

`image_test` validates each layout with `go-containerregistry`, flattens it and
checks the configuration, modes, owners, exact bytes of what ships, static
binaries, absent tools, and that each library a kept ELF file needs is present
(programs, shared libraries, GCC, git and Python extensions, not every file). It also breaks
the loaded worker image in several ways and requires the checks to notice.

That is static evidence. It does not show that a program loads or runs: symbol
versions and loader behaviour are runtime facts. CI builds
`:recording_publisher_tarball` and `:recording_poller_tarball`, loads them with
`docker load`, and runs `recording_publisher_smoke.sh` and
`recording_poller_smoke.sh`. `worker/smoke.sh` is not wired in CI
(`//infra/image:smoke_verdict_test` checks its verdict script);
`:controller_image` and `:publisher_image` receive static `image_test` checks
only.

## Build mode

`factory-build` used to pass `-c opt`. These targets build in Bazel's default
mode, so one command and one digest serve local, CI and Cloud Build, with
`pure`, `goos` and `goarch` set on each `go_binary`. Go's compiler optimises the
same in both modes; the difference is linker stripping. No behaviour change was
measured, and none has been tested in a running service.

## Why these tools

- **rules_oci 2.3.0**, the requested ruleset. Upstream states it is unfunded and
  in maintenance mode, and recommends `rules_img` where remote cache or remote
  execution makes moving whole layers costly. This repository uses neither for
  images, so that cost does not apply; see specification 003 before adding one.
- **rules_distroless 0.11.0**, through `archive_override` because it is not in
  the Bazel Central Registry; 0.9.4 is. It needs `gawk` compiled from source
  where 0.11.0 uses a prebuilt `awk`. Upstream calls it beta.
- **rules_pkg** for layers. Its Python tool makes Bazel resolve a C toolchain
  during analysis, and `tar.bzl`'s rule does too through `gawk`, so the
  `factory-build` Bazel step needs a compiler and uses a different builder image
  from the push step. That image and the Debian base come through `mirror.gcr.io`,
  to avoid Docker Hub's pull limits.
- **go-containerregistry** reads the layouts. `container-structure-test` has no
  check for byte equality with a source file, static ELF or broken-image negative
  controls, and its command tests need Docker.
