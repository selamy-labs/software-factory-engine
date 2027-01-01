# Software Factory Engine

Software Factory runs bounded software delivery jobs with durable state,
repeatable verification, review evidence, and explicit publication gates.

The React operating board calls a generated Connect client on the Go BFF.
The BFF obtains observations from the typed Core service. Core owns the
job and observation state. The operator CLI also exposes the supported
authenticated Core gRPC interface.

## Verify locally

Use Linux x86-64, Git and [Bazelisk](https://github.com/bazelbuild/bazelisk).
Bazel selects the pinned tools and SDK.

```sh
bazelisk run //:check -- --base-sha origin/main
bazelisk test //... //infra/image:image_test
bazelisk coverage --combined_report=lcov //...
bazelisk run //:coverage.check -- \
  --lcov "$(bazelisk info output_path)/_coverage/_coverage_report.dat" \
  --floors "$PWD/tools/quality/package_coverage_floors.json"
```

To run the public fixture directly from a clean checkout without any account,
secrets, or configuration file, run:

```sh
bazelisk run //bff/testfixture
```

`//bff/testfixture` launches the Connect BFF over an instrumented loopback fake
gRPC owner and prints a single JSON readiness line with its local origin and
ephemeral access credential. Documented defaults when optional flags are
omitted:

- `--assets`: embedded `//web/app:dist` React operating board bundle
- `--scene`: `""` (default paused synthetic fixture; use `--scene=film-populated`, `film-released`, `film-stale`, `film-multi-repo`, `hosted-cross-repo`, `hosted-safe-links`, `film-single-source-failure`, `film-rate-limited`, `film-control-missing`, or `film-control-malformed` for other profiles)
- `--listen`: `127.0.0.1:0` (ephemeral loopback port)
- `--state-dir`: empty (ephemeral in-memory store; supply a path for restart persistence)
- `--receipt-log`: empty (disabled; supply a JSONL path to record wire receipts)
- `--outage-call`: `0` (disabled; supply a 1-based RPC index to inject transient gRPC `Unavailable`)
- `--github-delay`: `0s` (simulated per-call GitHub API latency, respecting context cancellation)
- `--github-rate-limit-after`: `0` (unlimited; supply a positive call quota before simulated GitHub HTTP 429 rate-limit errors)
- `--github-rate-limit-reset`: `0s` (simulated GitHub rate-limit reset window after quota exhaustion; `0s` uses the default `30s` retry window)

To smoke-test the recording OCI images in Docker:

```sh
bazelisk build //infra/image:recording_publisher_tarball //infra/image:recording_poller_tarball
docker load -i "$(bazelisk info bazel-bin)/infra/image/recording_publisher_load/tarball.tar"
./infra/image/recording_publisher_smoke.sh factory-recording-publisher:smoke
docker load -i "$(bazelisk info bazel-bin)/infra/image/recording_poller_load/tarball.tar"
./infra/image/recording_poller_smoke.sh factory-recording-poller:smoke
```

To run the synthetic browser suites through the real BFF with a local
gRPC owner (CI runs all three), run:

```sh
bazelisk test //web/e2e:board_e2e_test //web/e2e:film_scenes_test //web/e2e:hosted_story_test
```

GitHub Actions runs the full suite on standard GitHub-hosted Linux runners.
The recording job verifies the synthetic browser and CLI evidence before
uploading it, captures the public fixture result, and links hosted evidence to
the tested revision. The image tests build OCI layouts for inspection.

## Run locally or with your own configuration

For a credentialless synthetic board preview without private config, build the
frontend bundle and run `//bff/testfixture`:

```sh
bazelisk build //web/app:dist
bazelisk run //bff/testfixture -- --assets "$(bazelisk info bazel-bin)/web/app/dist"
```

For private repositories, `bazelisk run //cmd/factoryboard -- --config /absolute/path/to/board.json`
(`--config` must be an absolute path to a mode-`0600` file in a mode-`0700`
directory) serves the React assets and Connect RPCs from a single loopback
origin. Omitting `--config` fails closed with an actionable message pointing to
`--config` and `README.md`. Supply a protobuf JSON file matching `BoardConfig`
in [operating.proto](proto/selamy/factory/v1/operating.proto) (optional
`BoardConfig` fields default to `listen_address` `127.0.0.1:8787`,
`refresh_interval` `60s`, and `collection_interval` `300s`). Keep the
configuration, state directory, app credentials and deployment policy
outside the checkout. For execution or admission, point
`FACTORY_TARGET_ALLOWLIST_PATH` at the private target policy JSON. Supply an
explicit `targets` array of repository names, pinned commits, configuration
digests and gate commands. Enable descendant revisions per target when needed. The checked-in
profiles and deployment files describe
synthetic fixture environments.

See the [generic task specification](specs/002-single-worker-batch-pilot/spec.md),
[review rubric](specs/002-single-worker-batch-pilot/rubric.md) and
[BFF provenance](web/PROVENANCE.md).

## License

Apache-2.0. See [LICENSE](LICENSE), [NOTICE](NOTICE) and the retained
[MIT notice for the browser foundation](web/LICENSE.bff-template).
