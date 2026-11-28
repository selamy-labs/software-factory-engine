# cmd/controller

**Purpose.** The `factory-controller` Cloud Run Job (plan.md *Passes*,
contracts/infrastructure.md *Invocation*, layer 10; T026): one bounded pass
per invocation, `Observe` for `PilotState.active_item` then `Claim`, over
`internal/controller` wired to the real adapters (`store.NewGCS`,
`batch.NewGCP`, `internal/gcp` signer, Secret Manager, OpenRouter keys and
the in-process source bundler, which fetches with the GitHub reader App
through `github.Client`). The pass is bounded by a 4-minute context and is
idempotent by the PilotState CAS, so a duplicate tick is harmless.

**Invocation.**

| Flag | Meaning |
| --- | --- |
| `--once` (default) | one pass: Observe, then Claim; exit |
| `--print-release` | the B10 / P04 dry pass: prints `worker=<digest> profile=<digest>` from `WORKER_IMAGE_DIGEST` and `PROFILE_DIGEST` and refuses (exit 1) a `PROFILE_DIGEST` that is not the SHA-256 of the profile file in the image |

| Environment | Required | Meaning |
| --- | --- | --- |
| `FACTORY_PROJECT`, `FACTORY_REGION` | yes | Batch project and region |
| `FACTORY_STATE_BUCKET`, `FACTORY_ARTIFACTS_BUCKET` | yes | the two buckets |
| `FACTORY_RELEASE` | yes | the release revision (logged on every line) |
| `FACTORY_WORKER_IMAGE` | yes | worker image path without digest |
| `WORKER_IMAGE_DIGEST`, `PROFILE_DIGEST` | yes | from the release manifest; the profile digest is checked against the file |
| `FACTORY_WORKER_SERVICE_ACCOUNT` | yes | the worker SA the Batch job runs as |
| `FACTORY_MODEL_PARENT_SECRET` | yes | the SecretReference of the OpenRouter management key `Revoke` uses (`infra/profiles/model-keys.json`) |
| `FACTORY_READER_APP_ID` | yes | the `factory-reader` GitHub App ID (B2), a positive integer |
| `FACTORY_READER_APP_KEY_SECRET` | yes | the SecretReference of its private key, `projects/<p>/secrets/factory-reader-app-key` (layer 6) |
| `FACTORY_CONTROLLER_SERVICE_ACCOUNT` | no | the signing identity; default: the metadata server's email |
| `FACTORY_AGENT_MODEL` | yes | the `provider/model` OpenCode runs with, rendered into every request's `policy.agent_model`; pinned in the runtime root, never chosen by the worker |
| `FACTORY_PROFILE_PATH`, `FACTORY_RUBRIC_PATH` | no | defaults `/infra/profiles/standard-v1.json`, `/specs/002-single-worker-batch-pilot/rubric.md`, baked in by //infra/image:controller_image |
| `FACTORY_TENANTS_DIR` | no | default `/infra/profiles/tenants`, the tenant policies (commit trailers) |

Exit codes: 0 pass complete (nothing to do included), 1 error, 3
`controller.ErrStuckJob` (logged at ERROR with `STUCK JOB`; the item and
slot stay for the next tick). Logs are JSON lines on stdout with
`pass_id`, `release`, and `item`, `epoch`, `outcome`, `job_id` where they
apply. No secret value is logged: the adapters return handles only.

**What to read first.** `run` and `pass` in `main.go`; `wireGCP` and
`loadConfig` in `wire.go`.

**Decisions.**

- No specification is baked in: each attempt receives the spec stored at
  admission (`items/{id}/spec.md`, pinned by `spec_sha256`), so a release
  from another revision cannot strand an admitted item. A spec, issue or
  tenant trailer that refuses every attempt parks the item
  `PARKED_REASON_INVALID_INPUT` (logged as the claim's `reason`).
- The Cloud Run Job needs at least 1 GiB of memory (2 GiB set); the staged
  source pack lives on the in-memory filesystem
  (contracts/infrastructure.md, *Controller memory*).

- The runtime root sets three variables today (layer 10); the others
  above are additions this binary needs and the runtime root must set
  (`ops/software-factory-runtime`), recorded here so the infrastructure
  PR has the list.
- The source bundle is fetched with the reader App (`readerApp` in
  `wire.go`): the App key is read from Secret Manager by reference with
  the controller's own metadata token, the installation is resolved per
  repository (`GET /repos/{owner}/{repo}/installation`) and its token is
  minted and cached by `github.Client`; `internal/gcp.SourceBundler` uses
  it as the BasicAuth password of one in-process upload-pack request. No
  `git` runs, so the image stays distroless. A repository without the
  reader App installed fails the claim's Prepare with
  `github.ErrNotInstalled`; the claim is abandoned cleanly and the pass
  exits 1.
- `wireGCP` takes client options (and the package variables
  `metadataBase`, `secretManagerBase`, `githubAPIBase`, `gitBase`) so its
  wiring is tested against local stand-ins; production passes none and
  uses Application Default Credentials.

**How to use and test.** `bazelisk build //cmd/controller`;
`bazelisk test //cmd/controller:controller_test` (rapid, seed 336) runs
`run` over the store, Batch and credentials fakes (nothing to do, claim,
observe-then-claim, stuck job, every refusal) and `wireGCP` over local
endpoints, including the wired bundler's reader-App path (metadata token,
Secret Manager key read, per-repository installation lookup). Only `main` is untested. Deployed: `gcloud run jobs execute
factory-controller --args=--print-release` (B10).

**Owner.** Feature 002, T026.
