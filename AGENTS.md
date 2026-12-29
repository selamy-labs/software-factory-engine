# Instructions for contributors and agents

Read the [constitution](.specify/memory/constitution.md) and the
[specifications](specs/README.md) (`specs/002-single-worker-batch-pilot/{spec,fixture-task,rubric}.md`
and `specs/003-story-evidence/spec.md`) before changing source. Use CodeGraph
where available and keep its index local.

Use Bazelisk with the pinned toolchain for format, static checks, tests and
coverage. Keep required hooks enabled. Preserve the check inventory and
coverage floors. Add behavioral witnesses for changed contracts.

Use synthetic fixtures when exercising the browser, CLI and service
boundaries. Keep deployment settings, real tenant policies, credentials
and runtime state outside the checkout. The public CI workflows use
standard GitHub-hosted runners.
