# Contributing

Keep changes focused and include a behavioral assertion for any changed
contract. Run the same checks used in CI from a Linux x86-64 checkout.

```sh
bazelisk run //tools/hooks:install
prek run                 # fast pre-commit hooks on staged files
prek run --all-files     # fast pre-commit hooks across the whole tree
bazelisk run //:check
bazelisk test //... //infra/image:image_test
```

Use synthetic fixtures for examples, browser evidence and integration tests.
Provide credentials, real repository policies and deployment settings outside
the checkout. Include the current revision and reproduction commands when
reporting CI evidence.
