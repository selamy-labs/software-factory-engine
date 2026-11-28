# selamy.factory.v1

**Purpose.** The factory's contracts: every message that crosses a process,
a job boundary or a bucket. Written to Google's API design guidance (AIPs).

**What to read first.** `intake.proto` (what a request is and why it is
refused), then `item.proto` (the one durable record and its states), then
`job.proto`, `review.proto`, `feedback.proto`.

**API.** `IntakeRequest` / `IntakeDecision`; `Item` with embedded `Attempt`
and `PublishIntent`; `JobRequest` with the presence-bearing `CacheConfig`;
`ReviewManifest` → `ReviewReceipt`; `FeedbackItem`. Go package
`github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1`
(`factoryv1`), built by `//proto/selamy/factory/v1:factory_go_proto`.

**How to use and test.** `bazelisk build //proto/...`;
`bazelisk run //:check` runs buf format, buf lint (STANDARD), the Google API
linter and, with `--base-sha`, buf breaking (FILE). Field numbers and JSON
names are permanent; reserve on removal. No in-file suppressions.

**Owner.** Feature 002 (`specs/002-single-worker-batch-pilot`).
