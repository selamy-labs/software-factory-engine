# internal/review

**Purpose.** Review manifest validation, finding triage, and receipt creation
(FR-013 to FR-015, D12, D13):
`ValidateManifest` runs the contract's *Manifest validation* checks in
order and returns a typed rejection; `Fingerprint` is the controller's
identity of a finding; `Triage` is the disposition table with its
precedence; `RemainingAccept` and `Outcome` decide the protocol event;
`BuildReceipt`, `Record` and `Load` are the create-once
`ReviewReceipt`; `ApplyGuard` is invariant I13; `DeferralLedger` renders
the consolidated PR comment. Fault tests F25 and F28 are table tests;
rapid properties cover fingerprint injectivity and triage totality.

**What to read first.** The `checks` table in `review.go` (one function
per contract check, in order), then `Triage` in `triage.go` and its doc
comment on precedence, then `Record` in `receipt.go`.

**API.** `ManifestRequest`, `ValidateManifest`, `RejectError` /
`ErrRejected` with the `Reason*` constants, `ErrInvalidRequest`;
`ParseRubric`, `Rubric`, `Criterion`; `Fingerprint`, `DeclineKeyID`,
`Critical`, `Declined`, `BlockerCount`; `Triage`, `RemainingAccept`,
`Outcome`; `PRState`, `ApplyGuard`; `ReceiptName`, `BuildReceipt`,
`Record`, `Load`, `ErrReceiptExists`; `DeferralLedger`; `SHA256Hex`;
`FindingIDPrefix`, `FindingID`, `FindingIDs`, `EarlierFinding`,
`EarlierFindings`, `RenderEarlierFindings`, `ParseEarlierFindings`,
`NextFindingNumber`.

**Decisions this package makes that the contract leaves open.**

- Finding IDs are unique per item: `ValidateManifest` rejects an ID
  without the prefix `R{ManifestRequest.Round}-`, one repeated in the
  manifest, and one in `ManifestRequest.EarlierIDs` (every ID of the
  item's earlier receipts), so an `id:` decline key matches one finding.
  `EarlierFindings` lists each ID once, from the receipt that first
  carried it, without disposition: what a later review attempt receives.

- Fingerprint bytes are `criterion ‖ 0x00 ‖ FindingClass.String() ‖
  0x00 ‖ path`, hashed with SHA-256 and rendered lower-case hex. The enum
  name (`FINDING_CLASS_SECURITY`), not its number, is hashed, so a
  renumbered enum would change fingerprints and a renamed one would too;
  both are forbidden by the proto rules anyway.
- The declined set is `Item.declined_fingerprints` as a map plus per-ID
  keys `id:` + finding ID (`DeclineKeyID`). A fingerprint key closes
  every non-critical finding with that fingerprint; a critical finding
  (CRASH, SECURITY, DATA_CORRUPTION, ACCEPTANCE) closes only by its own
  ID key. How the operator's decline comment is turned into those keys is
  the feedback package's job.
- `RESOLVED` entries are appended after the round's findings, in the
  previous receipt's order, with the previous finding copied. A previous
  `ACCEPT` finding that was declined before it disappeared is
  `CLOSED_DECLINED`, not `RESOLVED` (decline precedes resolution).
- "At or after the cap" is `remediationRounds >= cap`. The caller passes
  the item's counter and the D12 cap (2).
- A severity other than `BLOCKER` is `DEFER`, including an unspecified
  one, so `Triage` is total; `ValidateManifest` rejects the unspecified
  case before triage.
- `Outcome` returns `EventReceiptClean` whenever nothing remains, even
  with caps exhausted: a verified head is `READY`, not `PARKED`. Only a
  receipt with remaining findings and exhausted caps is `EventCapReached`.
- The rubric's default class is parsed but not enforced: a critic may
  report a criterion under a different class.
- A malformed `ManifestRequest` (empty pin, rubric bytes that do not hash
  to `RubricSHA256`, a rubric with no rows) is `ErrInvalidRequest`, never
  a `RejectError`; it is the controller's fault, not the critic's.
- `ValidateManifest` also requires `item` and `epoch` to equal the
  request's, which the contract implies through I2 but does not list.
- `Record` is a create-only `Put` (generation 0). A second write for the
  same name is `ErrReceiptExists` whatever its content; the first write
  is the truth. `ApplyGuard` returning false does not stop `Record`: the
  controller records the receipt and applies no transition.
- The deferral ledger is one Markdown table ordered by finding ID; a
  receipt with nothing deferred renders a one-line note.

**How to use and test.** Validate with the pinned request (item, epoch,
both commits, rubric bytes and digest); `Triage` the findings with the
previous receipt and the declined set; `RemainingAccept` plus `Outcome`
give the event; `ApplyGuard` on the re-read PR decides whether to apply
it; `BuildReceipt` then `Record` either way.
`bazelisk test //internal/review:review_test` (rapid, seed 336).

**Owner.** Feature 002, T024.
