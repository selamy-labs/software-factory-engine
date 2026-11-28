# internal/batch

**Purpose.** The Cloud Batch port: `Create` (idempotent by the deterministic
job ID `{item}-{epoch}`), `Get` (Queued / Running / Succeeded / Failed /
Cancelling / Cancelled / Deleting with create, start and end times),
`Cancel` and `Delete` (terminal jobs only). It is the executable form of
contracts/job.md *Retries* and *Observation*: `maxRetryCount` is always 0,
the image is referenced by digest only, every job carries the labels
`item`, `epoch`, `kind` (I6, A6), and an ambiguous creation is resolved by
`Get`, never by a second submission (F06).

**What to read first.** `JobSpec`, `Jobs` and the error set in `batch.go`;
then `RunContractTests` in `contract_test.go`, the executable contract.

**API.** `Jobs`, `JobSpec` (`Validate`, `Labels`), `JobRef` (`Existed` when
Create found a job under the ID instead of submitting one), `JobStatus`
(`RequestSHA256`, the job's own `FACTORY_REQUEST_SHA256`, so the caller can
tell its submission from another job under the same ID), `State`; `ErrNotFound`, `ErrQuota`, `ErrNotTerminal`, `ErrInvalidSpec`,
`ErrUnknownOutcome`; `NewFake` (scripted transitions: `SetState`,
`CreateTimesOut`, `CreateErr`, `CancelSettles`, `GetErr`; inventory:
`Live`, `All`, `Spec`); `NewGCP` (the adapter over
`cloud.google.com/go/batch/apiv1`, one task group, one container runnable,
`AllocationPolicy` with the profile's machine type, boot disk, VPC and
subnet, no external IP, `STANDARD` provisioning, Cloud Logging).

**How to use and test.** Inject a `Jobs`; use `NewFake` in tests and script
the job with `SetState`. `bazelisk test //internal/batch:batch_test` (rapid,
seed 336) runs the contract against the fake and the GCP adapter against a
scripted stand-in for the client, so CI stays credentialless. Against the
real API: `FACTORY_BATCH_TEST_PROJECT=<project> bazelisk test
//internal/batch:batch_test --test_env=FACTORY_BATCH_TEST_PROJECT
--test_env=FACTORY_BATCH_TEST_IMAGE --test_env=FACTORY_BATCH_TEST_NETWORK
--test_env=FACTORY_BATCH_TEST_SUBNET
--test_env=FACTORY_BATCH_TEST_SERVICE_ACCOUNT
--test_env=GOOGLE_APPLICATION_CREDENTIALS --test_env=HOME`; otherwise that
case skips. The adapter never waits on the cancel or delete operation: the
controller polls `Get` for the terminal state (I7).

**Owner.** Feature 002, T022.
