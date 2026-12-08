# Row 110 Bloat Scan — `selamy-labs/software-factory-engine`

Measured on `origin/main` (`e1eec2f`) using Bazel OCI builds (`//infra/image:*`, `//web/app:all`, `//tools/web/browser:browser`) and standard tools (`python3` stdlib, `tar`, `readelf`, `du`, `bazelisk query`). No bespoke measurement machinery was added.

## Executive Summary

- **5 OCI image targets** ship in `//infra/image` (plus 2 small `pkg_tar` layers in `//infra/profiles`). Combined footprint: **336.90 MiB compressed** (`353,266,066 B`), **978.55 MiB uncompressed tars** (`1,026,084,864 B`).
- **`worker_image` dominates** at **255.39 MiB compressed / 728.94 MiB uncompressed** (75.8% of total compressed bytes): driven by `worker_packages_layer` (78 Debian packages: full GCC/G++ 12 + LTO + sanitizers + Perl + 30.81 MiB locales + 13.34 MiB docs) and `opencode` (176.26 MiB single binary).
- **`recording_publisher_image` is 4.4x larger than `recording_poller_image`** (**46.01 MiB vs 10.55 MiB compressed**) solely to ship `debian:bookworm-slim` + Python 3.11 (`36.01 MiB` compressed / `101.00 MiB` uncompressed overhead) to invoke 5 pure-stdlib Python scripts totaling `54.8 KiB` (`1,257` lines).
- **All 5 Go binaries are already DWARF/symtab-stripped by `rules_go`** (`0 B` saved by `strip --strip-all`), yet every binary is **31.8–38.0 MiB** uncompressed because `internal/gcp` and `internal/github` couple lightweight REST/JWT helpers with `cloud.google.com/go/storage` (pulling in gRPC + 43 `envoyproxy` xDS packages + 21 `s2a-go` packages) and `go-git/v5` (pulling in 22 `ProtonMail/go-crypto` + 12 `cloudflare/circl` packages).
- **Declarative CI gate added**: `infra/image/size_budgets.json` + `tools/deploy/ociimage/budget.go` + `//infra/image:image_test`, proven by automated and live planted-violation tests.

---

## (a) OCI Image Targets

### Summary Table

| Target | Base Image | Layers (Base + Own) | Compressed | Uncompressed Tars | Merged Regular Data | Largest Interior File |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| `//infra/image:controller_image` | `distroless/static-debian12:nonroot` | 16 (12 + 4) | 12.56 MiB (`13,173,020 B`) | 41.10 MiB (`43,095,552 B`) | 40.04 MiB (970 files) | `/controller` (38.03 MiB) |
| `//infra/image:publisher_image` | `distroless/static-debian12:nonroot` | 15 (12 + 3) | 12.38 MiB (`12,985,860 B`) | 40.53 MiB (`42,501,632 B`) | 39.49 MiB (968 files) | `/publisher` (37.47 MiB) |
| `//infra/image:recording_poller_image` | `distroless/static-debian12:nonroot` | 13 (12 + 1) | 10.55 MiB (`11,066,821 B`) | 34.90 MiB (`36,593,152 B`) | 33.87 MiB (965 files) | `/recording-poller` (31.86 MiB) |
| `//infra/image:recording_publisher_image` | `debian:bookworm-slim` | 4 (1 + 3) | 46.01 MiB (`48,243,580 B`) | 133.08 MiB (`139,546,112 B`) | 129.60 MiB (3,928 files) | `/recording-publisher` (31.78 MiB) |
| `//infra/image:worker_image` | `debian:bookworm-slim` | 5 (1 + 4) | 255.39 MiB (`267,796,785 B`) | 728.94 MiB (`764,348,416 B`) | 682.28 MiB (10,386 files) | `/usr/local/bin/opencode` (176.26 MiB) |
| **Total (5 images)** | — | — | **336.90 MiB** (`353,266,066 B`) | **978.55 MiB** (`1,026,084,864 B`) | **925.28 MiB** | — |

Pinned base digests (`MODULE.bazel`):
- `gcr.io/distroless/static-debian12` (`nonroot`): `sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab` (12 layers: `0.68 MiB` compressed / `3.03 MiB` uncompressed).
- `mirror.gcr.io/library/debian` (`bookworm-slim`): `sha256:99c0b25c46d0214d5a2091092e7908907dcaecd6a962cde0ac700acee222b6f3` (1 layer: `26.94 MiB` compressed / `74.34 MiB` uncompressed).

Supporting `//infra/profiles` layers:
- `//infra/profiles:job_profile_layer`: `477 B` compressed / `10,240 B` uncompressed (2 files: `model-keys.json`, `standard-v1.json`).
- `//infra/profiles:tenants_layer`: `554 B` compressed / `10,240 B` uncompressed (2 files: `example-org.json`, `example-partner.json`).

### Per-Layer Breakdown

#### Distroless Go Services (`controller_image`, `publisher_image`, `recording_poller_image`)

All three share the identical 12-layer `distroless/static-debian12:nonroot` base (`715,727 B` compressed / `3,180,032 B` uncompressed; largest base layers are `L02` tzdata `445,709 B` / `2.30 MiB`, `L11` ca-certificates `143,347 B` / `0.26 MiB`, and `L00` base-files `83,900 B` / `0.31 MiB`):

| Image | Own Layer | Compressed | Uncompressed Tar | Files |
| --- | --- | ---: | ---: | ---: |
| `controller_image` | `L12 controller_binary_layer` | 11.88 MiB (`12,455,141 B`) | 38.04 MiB (`39,884,800 B`) | 1 |
| `controller_image` | `L13 infra/profiles:job_profile_layer` | 477 B | 10,240 B | 2 |
| `controller_image` | `L14 infra/profiles:tenants_layer` | 554 B | 10,240 B | 2 |
| `controller_image` | `L15 rubric_layer` | 1,121 B | 10,240 B | 1 |
| `publisher_image` | `L12 publisher_binary_layer` | 11.70 MiB (`12,268,458 B`) | 37.48 MiB (`39,301,120 B`) | 1 |
| `publisher_image` | `L13 infra/profiles:tenants_layer` | 554 B | 10,240 B | 2 |
| `publisher_image` | `L14 rubric_layer` | 1,121 B | 10,240 B | 1 |
| `recording_poller_image` | `L12 recording_poller_binary_layer` | 9.87 MiB (`10,351,094 B`) | 31.87 MiB (`33,413,120 B`) | 1 |

Largest interior directories in all three distroless images (excluding root binary): `/usr/share/zoneinfo` (`1.25 MiB`), `/etc` (`0.30 MiB`, mainly `/etc/ssl/certs/ca-certificates.crt` at `0.21 MiB`), `/usr/share/common-licenses` (`0.23 MiB`), `/usr/share/doc` (`0.14 MiB`), `/var/lib/dpkg` (`0.08 MiB`).

#### `recording_publisher_image`

| Layer | Compressed | Uncompressed Tar | Files |
| --- | ---: | ---: | ---: |
| `L00 base[0]` (`debian:bookworm-slim`) | 26.94 MiB (`28,247,437 B`) | 74.34 MiB (`77,946,880 B`) | 3,263 |
| `L01 recording_python_layer` (7 Debian packages) | 9.07 MiB (`9,515,314 B`) | 26.66 MiB (`27,959,808 B`) | 657 |
| `L02 cacerts` | 0.13 MiB (`135,751 B`) | 0.24 MiB (`246,784 B`) | 2 |
| `L03 recording_publisher_layer` | 9.87 MiB (`10,345,078 B`) | 31.85 MiB (`33,392,640 B`) | 6 |

Largest interior files: `/recording-publisher` (`31.78 MiB`), `/usr/bin/python3.11` (`6.49 MiB`), `libcrypto.so.3` (`4.52 MiB`), `/usr/bin/perl` (`3.63 MiB`, base), `libgnutls.so.30.34.3` (`2.11 MiB`, base), `libstdc++.so.6.0.30` (`2.09 MiB`, base), `libapt-pkg.so.6.0.0` (`1.97 MiB`, base).
Largest interior directories: `/usr/lib/x86_64-linux-gnu` (`42.67 MiB`), `/usr/bin` (`26.24 MiB`), `/usr/lib/python3.11` (`12.80 MiB`), `/usr/sbin` (`6.03 MiB`), `/var/lib/dpkg` (`2.59 MiB`), `/usr/share/doc` (`1.98 MiB`), `/var/cache/debconf` (`1.44 MiB`).

#### `worker_image`

| Layer | Compressed | Uncompressed Tar | Files |
| --- | ---: | ---: | ---: |
| `L00 base[0]` (`debian:bookworm-slim`) | 26.94 MiB (`28,247,437 B`) | 74.34 MiB (`77,946,880 B`) | 3,263 |
| `L01 worker_packages_layer` (78 Debian packages) | 151.50 MiB (`158,859,202 B`) | 423.38 MiB (`443,948,032 B`) | 8,249 |
| `L02 cacerts` | 0.13 MiB (`135,751 B`) | 0.24 MiB (`246,784 B`) | 2 |
| `L03 worker_tools_layer` | 76.82 MiB (`80,553,838 B`) | 230.97 MiB (`242,186,240 B`) | 7 |
| `L04 worker_no_package_manager_layer` (whiteouts) | 557 B | 20,480 B | 0 |

Largest interior files in `worker_image`:
1. `/usr/local/bin/opencode` — **176.26 MiB** (`57.71 MiB` gzip)
2. `/usr/local/bin/launcher` — **33.97 MiB** (`10.54 MiB` gzip)
3. `/usr/lib/gcc/x86_64-linux-gnu/12/cc1plus` — **33.82 MiB**
4. `/usr/lib/gcc/x86_64-linux-gnu/12/cc1` — **31.80 MiB**
5. `/usr/lib/gcc/x86_64-linux-gnu/12/lto1` — **30.47 MiB**
6. `/usr/bin/x86_64-linux-gnu-lto-dump-12` — **30.47 MiB**
7. `/usr/local/bin/prek` — **14.12 MiB** (`5.80 MiB` gzip)
8. `/usr/lib/x86_64-linux-gnu/libasan.so.8.0.0` — **7.82 MiB**
9. `/usr/lib/x86_64-linux-gnu/libtsan.so.2.0.0` — **7.62 MiB**
10. `/usr/local/bin/bazelisk` — **6.59 MiB** (`2.75 MiB` gzip)

Largest interior directories in `worker_image`: `/usr/local/bin` (`230.95 MiB`), `/usr/lib/x86_64-linux-gnu` (`119.64 MiB`), `/usr/lib/gcc` (`118.90 MiB`), `/usr/bin` (`80.54 MiB`), `/usr/share/locale` (`30.81 MiB`), `/usr/lib/git-core` (`22.42 MiB`), `/usr/include` (`19.10 MiB`), `/usr/share/perl` (`16.53 MiB`), `/usr/share/doc` (`13.34 MiB`), `/usr/lib/python3.11` (`12.80 MiB`).

Top Debian packages in `worker_packages_layer` (by dpkg `Installed-Size`, total `378.03 MiB` across 78 packages): `gcc-12` (`66.64 MiB`), `git` (`43.84 MiB`), `g++-12` (`35.31 MiB`), `cpp-12` (`33.05 MiB`), `libperl5.36` (`28.20 MiB`), `libstdc++-12-dev` (`18.99 MiB`), `perl-modules-5.36` (`17.40 MiB`), `binutils-common` (`14.67 MiB`), `libgcc-12-dev` (`13.95 MiB`), `libc6-dev` (`11.69 MiB`), `binutils-x86-64-linux-gnu` (`11.16 MiB`), `libpython3.11-stdlib` (`8.14 MiB`), `libasan8` (`7.83 MiB`), `libtsan2` (`7.63 MiB`), `linux-libc-dev` (`6.97 MiB`).

### Shipped Binary Section Check

`readelf -S` and `strip --strip-all` on extracted binaries confirm `rules_go` already omits DWARF and ELF symbol tables (`0 B` savings from stripping). On `/controller` (`38.03 MiB`): `.text` is `15.69 MiB`, `.gopclntab` is `14.78 MiB`, `.rodata` is `6.58 MiB`. Binary size is driven by transitive Go dependency graphs, not debug info.

---

## (b) Dependencies by Ecosystem

| Ecosystem | Manifest / Lockfile | Direct | Total / Locked | Materialized External Size | Unused Findings |
| --- | --- | ---: | ---: | ---: | --- |
| **Go** | `go.mod` / `go.sum` | 29 modules | 94 `go.mod` (65 indirect); 132 modules / 273 lines in `go.sum` | **954.81 MiB** (88 repos incl. Go 1.26.10 SDK `221.84 MiB`, `google.golang.org/api` `406.43 MiB`, `cloudflare/circl` `49.70 MiB`, `genproto` `37.24 MiB`, `otel` `27.71 MiB`, `envoyproxy` `23.73 MiB`) | `go mod tidy -e -diff` exits 0 (clean). No unused modules, but **package coupling** in `internal/gcp` and `internal/github` drags `storage`+`grpc`+`envoyproxy` (43 pkgs) and `go-git/v5`+`ProtonMail/go-crypto` (22 pkgs)+`circl` (12 pkgs) into `recording-poller`, `recording-publisher`, and `launcher`. |
| **Web / Node** | `package.json` / `pnpm-lock.yaml` | 17 (5 prod + 12 dev) | 112 locked packages (197 snapshots) | **257.46 MiB** (135 repos incl. Node 24.22.0 `192.34 MiB`, `npm_typescript` `23.22 MiB`, `@rolldown/binding` gnu+musl `15.76 MiB`, `lightningcss` gnu+musl `7.36 MiB`, duplicate `typescript@5.4.5` `5.56 MiB`) | All 17 direct deps are referenced (unused `prettier` was removed in `#24`). Duplicate `typescript@5.4.5` is pulled transitively via `@typescript/vfs@1.6.5`. `web/app/dist` is `2.1 MiB` (`336 KiB` `main.js` + `1.7 MiB` `main.js.map` for E2E V8 coverage). |
| **Python** | None (`24` `.py` files under `scripts/` and `tools/demo-recording/`) | 0 third-party | 0 third-party (38 stdlib modules only) | `139.36 MiB` (`rules_python` hermetic Python 3.11 fetched transitively by Bazel rules) | Zero third-party Python dependencies. |
| **Bazel** | `MODULE.bazel` / `MODULE.bazel.lock` (`1.18 MiB`) + `multitool.lock.json` | 16 `bazel_dep`, 4 `http_*`, 2 `oci.pull`, 7 multitool binaries | 383 registry hashes, 13 extensions, 325 apt repos in lockfile | **315.96 MiB** browser/Playwright/ffmpeg (`chrome_headless_shell` `271.88 MiB`, `browser_libs` `39.03 MiB`, `ffmpeg` `5.05 MiB`); **235.37 MiB** protobuf/buf/googleapis; **197.05 MiB** CLI tools (`opencode` `176.26 MiB`, `prek` `14.12 MiB`, `bazelisk` `6.59 MiB`); **193.12 MiB** apt repos; **46.70 MiB** OCI bases; **347.52 MiB** other transitive rules (`rules_python`, `rules_kotlin`, `rules_rust`, `bazel_tools`) | `bazel_dep(name = "platforms")` is not directly referenced in `BUILD.bazel`/`.bzl` (implicitly used by transitive rules). Transitive `protobuf@36.2` pulls `rules_android`/`rules_kotlin`/`rules_rust` metadata into `MODULE.bazel.lock`. |

---

## (c) Build Artifacts and Caches

Measured without deleting or mutating any caches:

| Path | Role | Size |
| --- | --- | ---: |
| Working tree (`.`) | Tracked checkout (excluding `.git`) | **6.6 MiB** |
| Git common dir (`.git`) | Repository history | **5.3 MiB** |
| Bazel `output_base` (`3f469555...`) | Workspace outputs + action cache + symlinks | **1.3 GiB** (`bazel-out` `874 MiB`, `external` `437 MiB`, `action_cache` `1.5 MiB`) |
| Bazel disk cache (`~/.cache/bazel/software-factory/disk`) | Local CAS (`7.0 GiB`) + AC (`39 MiB`), capped at `10G` / `24h` in `.bazelrc` (`3G` in CI) | **7.0 GiB** |
| Bazel repo cache (`~/.cache/bazel-repo-cache`) | Shared host repository contents cache (read-only/shared across workspaces) | **18 GiB** |
| Bazelisk cache (`~/.cache/bazelisk`) | Downloaded Bazel binaries | **336 MiB** |
| Prek cache (`~/.cache/prek`) | Git hook runner cache | **103 MiB** |

Host root filesystem at scan completion: `/dev/md2` `1.8T` total, `1.6T` used, `44G–49G` available (`98%` full).

---

## Ranked Reduction Plan

Ranked by expected compressed + uncompressed byte reduction per unit of engineering effort:

| Rank | Opportunity | Target(s) | Estimated Savings | Effort / Risk | Notes |
| ---: | --- | --- | --- | --- | --- |
| **1** | **Strip non-runtime docs, locales, and manpages from `worker_packages_layer`** (filter `/usr/share/locale`, `/usr/share/doc`, `/usr/share/man`, and drop `git-man` + unused GCC sanitizers `libasan8`/`libtsan2`/`libubsan1`/`liblsan0` + `lto-dump` if unused) | `worker_image` | **~45–60 MiB compressed / ~100–140 MiB uncompressed** | Low / Low | `/usr/share/locale` (`30.8 MiB`) + `/usr/share/doc` (`13.3 MiB`) + `/usr/share/man` (`2.7 MiB`) + GCC sanitizers (`20.9 MiB`) + `lto-dump-12` (`30.5 MiB`) are never needed for normal worker builds. Verify with `image_test` + `worker/smoke.sh`. |
| **2** | **Port the 5 stdlib Python scripts (`54.8 KiB`, 1,257 lines) into `cmd/recording-publisher` and rebase onto `distroless/static-debian12:nonroot`** | `recording_publisher_image` | **~35.5 MiB compressed (-77%) / ~98 MiB uncompressed (-74%)** | Medium / Low | Eliminates `debian:bookworm-slim` (`26.94 MiB` comp) + `recording_python_layer` (`9.07 MiB` comp) + `cacerts` layer. Language consolidation is cheap and justified because the scripts use zero third-party packages and already wrap a Go binary. |
| **3** | **Split `internal/gcp` and `internal/github` into lightweight REST/auth packages vs heavy `storage`/`go-git` packages** | `recording_poller_image`, `recording_publisher_image`, `worker_image` (`launcher`), `publisher_image` | **~12–20 MiB compressed across 4 images / ~40–65 MiB uncompressed** | Medium / Low | Stops `recording-poller`, `recording-publisher`, and `launcher` from linking `cloud.google.com/go/storage` (gRPC + 43 Envoy xDS pkgs + 21 S2A pkgs) and `go-git/v5` (ProtonMail crypto + Cloudflare CIRCL). |
| **4** | **Audit GCC/G++ 12 & Perl requirement in `worker_image`** (replace full `g++-12` + `libstdc++-12-dev` + `perl-modules-5.36` if workers only build pure-Go/Node/Bazel targets, or use a leaner C toolchain) | `worker_image` | **~50–85 MiB compressed / ~140–230 MiB uncompressed** | High / Medium | `gcc-12`+`g++-12`+`cpp-12`+`libstdc++-12-dev`+`binutils`+`perl` account for `~255 MiB` uncompressed inside `worker_packages_layer`. Requires verifying `rules_pkg`/CGo/target-repo build needs first. |
| **5** | **Evaluate `opencode` binary footprint (`176.26 MiB` uncompressed / `57.71 MiB` compressed)** | `worker_image` | **Up to ~40–55 MiB compressed** (if replaced with a lighter Go/Rust agent CLI or smaller upstream release) | High / High | Single largest file in the repository (`25.8%` of `worker_image`). Upstream packaging choice (Bun standalone binary); track upstream size or alternative runner only when warranted. |
| **6** | **Drop duplicate `typescript@5.4.5` & unused native platform optional deps in `pnpm-lock.yaml`, and separate prod/coverage Vite source maps** | Web build & `output_base` | **~15–20 MiB repo cache / `1.7 MiB` `web/app/dist`** | Low / Low | Keep `main.js.map` only in E2E coverage builds; keep production `web/app/dist` at `~345 KiB`. |

---

## CI Image-Size Budget Gate

To prevent silent regressions, this change adds a declarative OCI image-size budget gate reusing the existing `//infra/image` and `//tools/deploy/ociimage` test pipeline (which already executes in GitHub Actions `ci.yml` via `bazelisk test //... //infra/image:image_test` and in Cloud Build pre-push):

- **Declarative budgets**: `infra/image/size_budgets.json` sets `max_compressed_bytes`, `max_uncompressed_bytes`, and `max_layers` per image (~5–9% headroom above the `e1eec2f` baseline).
- **Policy enforcement**: `tools/deploy/ociimage/budget.go` measures exact compressed layer bytes, uncompressed tar bytes, and layer count from the OCI layout, and validates inventory parity against every `oci_image(...)` target in `infra/image/BUILD.bazel`.
- **CI integration**: `//infra/image:image_test` enforces `TestImageSizeBudgets` across all 5 built images and proves failure detection via `TestImageSizeBudgetsRejectPlantedViolation` (plus synthetic layout tests in `//tools/deploy/ociimage:ociimage_test`).
- **Egress preserved**: `//infra/image:image_test` remains `manual`, keeping `bazelisk test //...` free of Debian/registry egress.
