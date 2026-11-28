# internal/credentials

**Purpose.** The per-attempt capability bundle of contracts/infrastructure.md
*Credential handoff* and contracts/job.md *Rendering* (FR-007, FR-026).
`Prepare` writes the task inputs `task/spec.md`, `task/issue.md` and, for a
review, `task/rubric.md` (from `Preparer.Task`: the baked rubric and the
admitted copies in the state bucket, `items/{item}/spec.md` (`SpecObject`)
and `items/{item}/issue.md` (`IssueObject`); each must hash to the
request's pin, so an admitted copy that is missing or no longer matches
refuses the attempt with `ErrInvalidInput`, which the controller parks,
before anything else is fetched), then `attempts/{item}/{epoch}/source.bundle`
(the git bundle at `parent_sha`, streamed from the bundler into the bucket
with `store.PutFrom`, never held whole), `request.binpb` (the `JobRequest`, the worker's copy) and
`credentials.json` (signed GET for the bundle, the model child key and its
credit, signed GETs for the task inputs (`task_urls`), signed PUTs for
`manifest.json` and the fixed log objects, the
expiry and `Input.Feedback` verbatim, refused when it is not JSON: for a
work attempt as the `feedback` member (its `feedback.json`), for a review
attempt as the `critic_findings` member (the critic's own earlier
findings, never feedback)) into the artifacts bucket and returns the three job environment
values: `FACTORY_REQUEST_URL`, `FACTORY_REQUEST_SHA256`,
`FACTORY_CREDENTIALS_URL`. Every lifetime is queue bound + run bound +
10 min. `Cleanup` revokes the child key (its ID is read back from
`credentials.json`) and deletes those objects and the task inputs; the manifest stays for
the publisher. The key is written into `credentials.json` and nowhere
else.

**What to read first.** The three ports (`Signer`, `SourceBundler`,
`ModelKeys`) and `Preparer` in `credentials.go`; then
`TestPrepareWritesTheCapabilityBundle`.

**API.** `Preparer{Artifacts, Signer, Bundler, Keys, Now, Task, LogObjects}`;
`Task{Rubric, Admitted, Tenants, AgentModel}` (the controller's
`Render` reads the trailer policy and model from it too), `Tenants`,
`TenantTrailers`; task names `TaskSpec`, `TaskIssue`, `TaskRubric`,
`TaskObject`, `IssueObject`
with `Prepare(ctx, Input) (Env, error)` and `Cleanup(ctx, item, epoch)`;
`Input`, `Env` (`Map`), `Bundle`, `Lifetime`, `Grace`, `ModelRouteNone`,
`DefaultLogObjects`; object names `AttemptPrefix`, `RequestObject`,
`CredentialsObject`, `BundleObject`, `ManifestObject`, `IssueObject`,
`SpecObject`, `ItemID`;
`ErrInvalidInput`, `ErrInvalidDeps`. Fakes: `FakeSigner` (deterministic
`https://signed.example/<object>?exp=<unix>`, records every signing),
`FakeBundler` (`Bundles` keyed by `BundleKey(repo, sha)`),
`FakeModelKeys` (`child-key-<n>` / `child-<n>`, `Live`, `Key`),
`FakeTenants`.

**How to use and test.** Build a `Preparer` with the fakes and
`store.NewMemory()`; the controller calls `Prepare` before `batch.Create`
and `Cleanup` at terminal observation. `bazelisk test
//internal/credentials:credentials_test` (rapid, seed 336). The real
signer (V4 `signBlob` with the controller SA), bundler (reader App) and
model-key adapters (OpenRouter) arrive with the publisher and launcher
tasks; `model_route: none` mints nothing.

**Owner.** Feature 002, T022.
