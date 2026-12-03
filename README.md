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
uploading it. The image tests build OCI layouts for inspection.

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
origin. Supply a protobuf JSON file matching `BoardConfig` in
[operating.proto](proto/selamy/factory/v1/operating.proto). Keep the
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
