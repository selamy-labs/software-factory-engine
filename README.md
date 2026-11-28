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
bazelisk run //:check
bazelisk test //... //infra/image:image_test
```

To run the synthetic browser journey through the real BFF with a local
gRPC owner, run:

```sh
bazelisk test //web/e2e:board_e2e_test //web/e2e:hosted_story_test
```

GitHub Actions runs the full suite on standard GitHub-hosted Linux runners.
The recording job verifies the synthetic browser and CLI evidence before
uploading it. The image tests build OCI layouts for inspection.

## Run with your own configuration

`factoryboard --config /absolute/path/to/board.json` serves the React assets
and Connect RPCs from a single loopback origin. Supply a private protobuf
JSON file matching `BoardConfig` in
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
