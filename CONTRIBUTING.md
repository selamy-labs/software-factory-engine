# Contributing

Keep changes focused and include a behavioral assertion for any changed
contract. Run the same checks used in CI from a Linux x86-64 checkout.

```sh
bazelisk run //tools/hooks:install
prek run                 # fast pre-commit hooks on staged files
prek run --all-files     # fast pre-commit hooks across the whole tree
bazelisk run //:check -- --base-sha origin/main
bazelisk test //... //infra/image:image_test //web/e2e:film_scenes_test //web/e2e:hosted_story_test
```

Run the coverage ratchet (`//:coverage.check`) and Docker smoke tests
(`//infra/image:recording_publisher_tarball` and
`//infra/image:recording_poller_tarball`) when changing covered code or
recording images; see [README.md](README.md).

Use synthetic fixtures for examples, browser evidence and integration tests.
Provide credentials, real repository policies and deployment settings outside
the checkout. Include the current revision and reproduction commands when
reporting CI evidence.

## Merging

- Squash merge, public repository.
- Bot-authored, single-commit PRs only.
