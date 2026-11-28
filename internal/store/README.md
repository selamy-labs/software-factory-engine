# internal/store

**Purpose.** The compare-and-swap object store port: `Get`, `Put` and
`Delete` conditioned on the object generation, plus `List`. Every durable
record in `specs/002-.../data-model.md` (*Records*) lives behind it, so the
fences in I2, I3, I5 and I12 reduce to "the write carried the generation the
caller last read".

**What to read first.** The `Store` interface and its error contract in
`store.go`; then `RunContractTests` in `contract_test.go`, which is the
executable form of that contract.

**API.** `Store`, `ErrNotFound`, `ErrPreconditionFailed`, `PreconditionError`,
`ActualGeneration`; `Streamer` and `PutFrom` (write an object from a
reader: GCS uploads it in chunks, so a source bundle is never held whole;
a Store that is not a Streamer is read into memory for `Put`); `NewMemory`
(the fake); `NewGCS` (the Cloud Storage
adapter, `storage.Conditions` on every write and delete; `GCS.Get` reads at
most `MaxReadBytes`, default `DefaultMaxReadBytes` = 64 MiB, and returns
`ErrTooLarge` beyond it).

**How to use and test.** Inject a `Store`; use `NewMemory` in tests.
`bazelisk test //internal/store:store_test` (rapid, seed 336) runs the
contract against the fake and against the GCS adapter over an in-process
fake of the Storage API, so CI stays credentialless. To run the same contract
against a real bucket (the authority on Storage semantics):
`FACTORY_STORE_TEST_BUCKET=<bucket> bazelisk test //internal/store:store_test
--test_env=FACTORY_STORE_TEST_BUCKET --test_env=GOOGLE_APPLICATION_CREDENTIALS
--test_env=HOME`; otherwise that case skips with a message. A new
implementation of the port must pass `RunContractTests`.

**Owner.** Feature 002, T020.
