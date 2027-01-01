# Deployment validation

This Go package validates the release manifest and worker profile. The manifest binds a source revision, infrastructure revision, OCI image digests, and the exact profile digest. An unreleased example uses placeholder revisions and digests and remains paused.

Run `bazelisk test //tools/deploy:deploy_test` to validate manifest lifecycle, profile parsing, and the offline Cloud Build examples under [`infra/deploy`](../../infra/deploy/).
