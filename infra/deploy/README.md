# Deployment contracts

The `cloudbuild-*.yaml.example` files illustrate the build, plan, and apply stages. The public test suite reads them as fixtures. The paused `release.json` contains placeholder revisions and image digests. Any live deployment needs separately maintained deployment configuration.

The build example smoke-tests the OCI images before publication and records their immutable digests. The plan example checks out the infrastructure revision recorded in the manifest, refuses deletes, and binds the saved plan to the manifest and profile bytes. The apply example checks plan age and verifies the same binding before applying the saved plan.

`//tools/deploy:deploy_test` validates the manifest, profile, and example pipeline contracts without cloud credentials. See [`../image/`](../image/) for local image builds.
