# cmd/publisher

**Purpose.** The `factory-publisher` Cloud Run Job (plan.md *Passes*,
contracts/infrastructure.md *Invocation*, layer 10;
contracts/publication.md): one bounded `publisher.Pass` per invocation
over the real adapters: the state and artifacts buckets
(`store.NewGCS`), GitHub as the `factory-publisher` App
(`internal/github.Client`, which also serves the issue read through
`publisher.IssueSource`), the tenant policies (`publisher.DirPolicies`)
and the review rubric baked into the image. The pass is bounded by a
4-minute context and fenced by the publisher lease, so a duplicate tick
is harmless.

**Invocation.** No flags; the scheduler runs the job as is.

| Environment | Required | Meaning |
| --- | --- | --- |
| `FACTORY_STATE_BUCKET`, `FACTORY_ARTIFACTS_BUCKET` | yes | the two buckets |
| `FACTORY_RELEASE` | yes | the release revision (logged on every line) |
| `FACTORY_PUBLISHER_APP_ID` | yes | the `factory-publisher` GitHub App ID (B2), a positive integer |
| `FACTORY_PUBLISHER_APP_KEY_SECRET` | yes | the SecretReference of its private key, `projects/<p>/secrets/factory-publisher-app-key` (layer 6) |
| `FACTORY_TENANTS_DIR` | no | default `/infra/profiles/tenants`, baked in by //infra/image:publisher_image |
| `FACTORY_RUBRIC_PATH` | no | default `/specs/002-single-worker-batch-pilot/rubric.md`, baked in likewise |

Exit codes: 0 the pass completed (nothing to do, and another live pass
holding the lease, included); 1 any error, including a missing or empty
rubric, a missing tenants directory and every pass failure.
`publisher.ErrPolicyUndecided` is logged at ERROR with `POLICY
UNDECIDED` and the item, and exits **0**: the pass changed nothing,
retrying cannot help until the operator decides the tenant policy, and a
failed execution would only make the scheduler churn (and alert) every
five minutes. Logs are JSON lines on stdout with `pass_id`, `release`
and, where it applies, `item`, `state` and `actions`; the package's
own decision lines are logged at INFO. No secret value is logged: the
App key and installation tokens never leave internal/github.

**What to read first.** `run` in `main.go`; `wireGCP` and `loadConfig`
in `wire.go`.

**Decisions.**

- The runtime root sets `FACTORY_RELEASE` today (layer 10); the other
  required variables above are additions this binary needs and the
  runtime root (`ops/software-factory-runtime`) must set.
- The App key is read from Secret Manager by reference with the job's
  own metadata-server token (`gcp.SecretManager` over `gcp.Metadata`);
  the installation is resolved per repository by the client. The
  publisher service account needs `secretmanager.versions.access` on
  `factory-publisher-app-key` only.
- The issue (title and Scope) is read with the publisher App too. B2
  registers `factory-publisher` with contents:write, pull_requests:write
  and checks:read; reading a (non-pull-request) issue needs
  **issues:read**, so either B2 adds it or the read fails explicitly
  (GitHub answers 403/404 and the pass exits 1). Nothing is published
  without the scope check.
- The rubric is pinned with `publisher.LoadRubric` under
  `specs/002-single-worker-batch-pilot/rubric.md`, the controller's
  `RubricRepositoryPath`, so the receipt step accepts exactly the review
  requests the controller renders. `Config.Validate` refuses an unset
  rubric; `wireGCP` refuses before any pass, and a pass handed a config
  without one exits 1 (tested).
- `wireGCP` takes storage options (and the package variables
  `metadataBase`, `secretManagerBase`, `githubAPIBase`, `gitBase`) so
  its wiring is tested against local stand-ins; production passes none
  and uses Application Default Credentials.

**How to use and test.** `bazelisk build //cmd/publisher`;
`bazelisk test //cmd/publisher:publisher_test` (rapid, seed 336) runs
`run` over the store and GitHub fakes (nothing to do, lease held,
undecided policy, missing rubric, pass failures, every usage error) and
`wireGCP` over a local Storage endpoint and a local stand-in for the
metadata server, Secret Manager and the GitHub API. Only `main` is
untested. Deployed (B10): `gcloud run jobs execute factory-publisher`
with no item: one `pass complete` line with an empty item.

**Owner.** Feature 002, T023/T026 integration.
