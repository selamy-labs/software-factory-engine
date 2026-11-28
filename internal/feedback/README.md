# internal/feedback

**Purpose.** The executable form of *Feedback*, *Settled set*, *Tenant
policy* and the approval rule of *Readiness and merge* in
`specs/002-.../contracts/publication.md` (FR-017), and of the operator
decline in `contracts/review.md` (I10). Source trust, head-keying,
carry-forward, stale marking, claim-once, the settled-set gate,
`feedback.json` rendering and declines; fault tests F05, F20, F26, F27 and
invariants I3, I10, A8.

**What to read first.** `Classify` and the trust table comment in
`feedback.go`; then `Ingest` and `CarryForward` in `ingest.go` for how a
record is keyed to a head; then the ordering comment on `Decline`.

**API.** `Policy` (`ParsePolicy`, `LoadPolicy`, `Undecided`, `IsOperator`),
`Event`, `Kind`, `Classify`, `Approval`, `Ingest`, `CarryForward`,
`Claimable`, `Declined`, `Claim`, `Settled` (`DefaultCIBound`),
`RenderDelivery` (`Delivered`), `Decline`, `ParseDecline`
(`DeclineCommand`), `CloseCritic`; names `Name`, `EventID`,
`CriticID`, `DeclineID`; errors `ErrInvalidPolicy`, `ErrInvalidEvent`,
`ErrInvalidItem`, `ErrStaleEpoch`, `ErrAlreadyConsumed`, `ErrNotClaimable`,
`ErrNotOperator`, `ErrInvalidDecline`.

**Decisions this package makes that the contract leaves open.**

- The policy is the three trust fields of `infra/profiles/tenants/{owner}.json`:
  `operator_accounts`, `ci_check_name`, `ci_app_id`. Other fields are
  tolerated (the publisher's own parser owns them). Any of the three unset
  is `Undecided()`: `Classify` then returns `SOURCE_IGNORED` for every
  event and the publisher must refuse to publish for the tenant. The pilot
  tenant file carries no `ci_check_name` or `ci_app_id` yet; adding them is
  a reviewed change to that file, not a default here. Operator logins are
  compared case-insensitively, as GitHub does.
- `SOURCE_IGNORED` events are not recorded. `Ingest` returns the classified
  record with `DISPOSITION_UNSPECIFIED` and `created == false` so the
  caller can log it; nothing is written. The proto has no disposition for
  "recorded, never claimable", and A8 only needs that such items never
  reach `claimed_feedback_ids` or `feedback.json`. Note that
  *Merge (D20)* in the publication contract says an approval at another
  commit or by another account "is recorded as `SOURCE_IGNORED` feedback";
  that sentence and this choice must be reconciled (either a disposition
  for audit records is added to the proto, or the contract is amended to
  "logged and ignored").
- Events with nothing to deliver are not recorded either: a bare approval
  (empty body; `Approval` handles the merge decision) and an unconcluded
  check run.
- Record IDs are `{kind}:{github id}` (`comment:`, `review-comment:`,
  `review:`, `check-run:`), so a redelivered event collapses by a
  create-only `Put` (F05) and distinct GitHub ID spaces never collide.
  Critic items are `critic:{receipt_epoch}:{fingerprint}` (written by the
  publisher from a receipt; round-scoped, so a finding re-raised in a later
  round is a new record for that round's remediation attempt, FR-014) and
  declines are `decline:{findingID}`. The fingerprint is the last segment.
- Head-keying at ingest: an operator conversation comment or review body
  is keyed to the head the publisher re-read on the pass and is `OPEN`. A
  line comment is keyed to its `commit_id` and a check run to its
  `head_sha`; each is `OPEN` only when that equals the current head,
  `STALE` otherwise.
- `CarryForward` changes only `OPEN` items: operator conversation comments
  move to the new head; CI, critic and line-comment items not already at
  the new head become `STALE`. A `STALE`, `CONSUMED` or declined item is
  never reopened (rapid property).
- `Claimable` excludes a `SOURCE_CI` record whose body is `success`: it is
  the head's CI fact (read by the controller's settled gate and by the
  publisher's readiness) but nothing for a worker to act on, and it never
  revokes `READY`. A declined critic item is excluded by its disposition
  alone (`CLOSED_DECLINED`, written by `Decline` or `CloseCritic`), never
  by the declined set: a record does not carry its finding's class, and a
  fingerprint in the declined set must not hide a critical-class finding,
  which keeps blocking and keeps reaching the worker (I10). The
  `declined` argument is kept for the callers' signature and is unused.
- `Claim` sets `consumer_epoch` and `DISPOSITION_CONSUMED` by CAS per
  record, in order, stopping at the first failure. The same epoch may
  repeat the claim (idempotent); another epoch is `ErrAlreadyConsumed`
  (I3); a record that is not `OPEN` is `ErrNotClaimable` (A8); an epoch
  older than the item's is `ErrStaleEpoch`. A claim that lands and whose
  attempt then fails keeps the items consumed: the contract says at most
  one attempt, and reopening is a controller decision this package does
  not take.
- `Settled`: an absent branch is settled; a conclusion other than
  `UNSPECIFIED` settles the head, `SUCCESS` additionally needs the receipt;
  `OTHER` (cancelled, skipped) counts as concluded and leaves the counting
  to the controller. Only an unconcluded run past `bound` parks
  (`CI_TIMEOUT`); a concluded success waiting for its receipt never parks.
- `feedback.json` is an array of `{id, source, head_sha, path, line,
  body}`; `source` is the enum name; every `body` is a JSON string (F26).
  `RenderDelivery` refuses any item whose source is not deliverable or
  whose disposition is not `OPEN` or `CONSUMED` (A8).
- `Decline` is operator-only and takes the finding's class from its
  receipt. It writes, in order: the declined-set key onto the stored item
  by CAS (the fingerprint for a non-critical class, `id:{finding-id}`,
  `review.DeclineKeyID`, for `CRASH`, `SECURITY`, `DATA_CORRUPTION` and
  `ACCEPTANCE`; the caller's copy may be stale and the stored item is
  returned), the decline record (create-only, `CLOSED_DECLINED`, body =
  reason), then, for a non-critical class only, every critic item
  `critic:*:{fp}` (all rounds) to `CLOSED_DECLINED` when it is `OPEN` or
  `STALE` (the fingerprint covers the class, so these are all of that
  class). A critical class closes nothing by fingerprint; its round's item
  is closed by the caller with `CloseCritic`. A `CONSUMED` critic item
  keeps its epoch; an absent one needs nothing, triage closes the finding
  at the next receipt. Each write is idempotent, so a redelivered decline
  finishes an interrupted one.
- `ParseDecline` reads the operator's decline comment,
  `/factory decline <finding-id> <reason…>` (the trimmed body; the reason
  is the rest and may span lines). Any body starting with the command word
  is a command, never feedback, well formed or not; the publisher applies
  well-formed ones. `CloseCritic` closes one round's critic item, for a
  critical-class finding declined by its own ID (`review.DeclineKeyID`),
  which `Decline`'s fingerprint match does not reach.

**How to use and test.** Load the tenant policy once per pass; on each
pass `Ingest` every PR event with the head just re-read; at a work claim
compute `Claimable(records, head)`, `Claim` the IDs with
the attempt's epoch and `RenderDelivery` them into the job; in the
completion CAS store `CarryForward(records, newHead)`; gate the claim with
`Settled`. `bazelisk test //internal/feedback:feedback_test` (rapid, seed
336).

**Owner.** Feature 002, T025.
