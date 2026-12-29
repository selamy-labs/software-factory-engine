# Infrastructure

- [`image/`](image/) builds and tests the controller, publisher, recording publisher, recording poller, and worker OCI images.
- [`profiles/`](profiles/) provides synthetic configuration for the credentialless tests.
- [`deploy/`](deploy/) contains offline examples of the build and release contracts.

For a deployment, supply your own configuration and authorization outside this checkout. GitHub CI exercises the repository's credentialless build and test targets.
