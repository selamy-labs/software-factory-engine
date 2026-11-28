# internal/publisher

**Purpose.** The publisher pass (T023): the one owner of every item
transition after a work attempt's artifact exists and before the operator's
approval is acted on (specs/002-single-worker-batch-pilot/contracts/
publication.md, FR-010 to FR-017; data-model.md I1, I2, I3, I9, I12,
I13). `AWAITING_PUBLISH → PUBLISHING → PUBLISHED`, `PUBLISHED →
REVIEWING | ADMITTED | PARKED(CI_TIMEOUT)`, `REVIEW_RUNNING → READY |
REMEDIATING | PARKED(REVIEW_CAP)`, `REMEDIATING → READY` (operator
declines), `READY → ADMITTED | MERGED`, the P2 rejection
`AWAITING_PUBLISH → ADMITTED | PARKED(ATTEMPT_CAP)`, and
`AWAITING_PUBLISH → PARKED(OPERATOR)` when the issue facts cannot be
established, and `→ PARKED(PR_CLOSED)` from every state with a pull
request and no live attempt or push in flight, once the PR is closed
unmerged. The
controller owns claims and attempt observation; this package never claims.

**What to read first.** `Pass` in `publisher.go` (P0, RECONCILE, then the
`steps` table); `publish` and `resume` in `publish.go` (P1 to P5 as one
resumable path); `Verify` in `verify.go` (P2, F18); `maintain`, `ready`
and `applyReceipt` in `converge.go`; `recordReceipt` in `receipt.go`;
`declineCommand` and `remediating` in `decline.go`.

**API.** `Publisher` (`State`, `Artifacts`, `GitHub`, `Issues`,
`Policies`, `Now`, `PassID`, `Config`, `Log`), `Pass`, `Report`, `Config`
/ `DefaultConfig`; `Manifest`, `Artifact`; `Verify`, `VerifyInput`,
`Rejection`, the `Reason*` constants, `Trailers`, `InScope`,
`SecretShaped`; `TenantPolicy`, `ParsePolicy`, `Policies`, `DirPolicies`,
`FakePolicies`; `IssueFacts`, `IssueSource` (`Reader`, `State`),
`IssueBodyName`, `FakeIssueFacts`, `ScopePrefixes`; `IntentName`, `MergeName`, `LedgerMarker`,
`PilotStateName`; `Rubric`, `PinRubric`, `LoadRubric` (the review
rubric pin, `Config.Rubric`); errors `ErrInvalidConfig`, `ErrInvalidDeps`,
`ErrPolicyUndecided`, `ErrProtocol`, `ErrInvalidPolicy`, `ErrIssueChanged`.

**The pass.**

1. **P0 lease.** `publisher_lease` in `PilotState` by CAS: holder =
   `PassID`, expiry = now + `LeaseTTL` (5 min). Another holder's unexpired
   lease ends the pass (`Report.Held` false). The lease is renewed before
   the push and released at the end of the pass, on a fresh 10 s context
   (so a pass that ran out of time still releases), so ticks need no
   expiry to run back to back; an expired lease is taken over.
2. **RECONCILE.** Every `PUBLISHING` item is resumed before anything else
   (I12): intent absent → write it; `COMPLETED` → finish the item;
   `SUPERSEDED` → park; `PENDING` with head = `new_sha` → complete, head =
   `old_sha` → push again, anything else → supersede and park
   (`EXTERNAL_BRANCH_MOVEMENT`).
3. **The active item** (`PilotState.active_item`). On every pass its pull
   request's comments, review comments, reviews and check runs are
   ingested as untrusted feedback keyed to the current head
   (`feedback.Ingest`), except operator decline commands, which are
   applied and never recorded as feedback (*Operator declines* below);
   readiness is revoked wherever the pull request is
   ready without the item being `READY` at that exact head, and repaired
   where the item is `READY` at the head but the pull request is a draft.
   A pull request closed and not merged (GitHub's `merged` flag) parks the
   item (`PARKED_REASON_PR_CLOSED`, `ready_sha` cleared): the operator's
   non-merge exit (`closedUnmerged`); an item whose attempt is live
   (`RUNNING`, or `REVIEW_RUNNING` before its outcome is recorded) or
   that is `PUBLISHING` parks on a later pass, after it settles; a
   `REVIEW_RUNNING` item whose review is terminal parks at once. Then
   the state's step runs.
4. **P1 to P5.** Manifest and pack by object name, digest checked;
   `Verify`; readiness revoked; item CAS to `PUBLISHING` (the fence
   against a stale pass, F15: it precedes the intent); create-only intent
   `items/{item}/intents/{epoch}` with `old_sha` = head (empty for
   creation); `PushFastForward` (a refusal whose observed head is already
   `new_sha`, an overlapping pass's push, completes rather than
   supersedes); head re-read; intent `COMPLETED`;
   `feedback.Claim` of the attempt's `claimed_feedback_ids` (idempotent
   per epoch, I3) and `feedback.CarryForward` of every open record; draft
   pull request found or created; item `PUBLISHED`.
5. **CI, review, readiness, merge.** `PUBLISHED`: the configured check
   run on the head (`CheckRun` with the policy's name and App ID) decides
   `REVIEWING` or `ADMITTED` (the publishing work attempt is re-recorded
   `SEMANTIC_FAILURE`, `reason: ci: failure on <sha>`; the semantic cap
   parks); unconcluded past `CIBound` parks `CI_TIMEOUT`.
   `REVIEW_RUNNING`: once the review attempt is observed terminal (I7)
   and succeeded, the publisher is the one writer of its receipt: with no
   `items/{item}/reviewReceipts/{epoch}` it reads
   `attempts/{item}/{epoch}/manifest.json` by name (envelope epoch
   checked), parses the protojson `review` member, runs
   `review.ValidateManifest` against item, epoch, the request's
   `review_round`, `reviewed_sha` = the attempt's `parent_sha`, the item's
   `base_sha`, `Config.Rubric` and the finding IDs of the item's earlier
   receipts (none may be reused),
   `review.Triage` with the previous round's receipt, the declined set,
   `remediation_rounds` and `RemediationCap`, reads the protected check
   run on `reviewed_sha`, and `review.Record`s the receipt create-once
   (`critic_route` from the `items/{item}/jobs/{epoch}` request's
   `model_route`). A rejected manifest (F25) re-records the attempt
   `INFRA_FAILURE`, `reason: manifest-rejected: <reason>`, and moves
   `REVIEWING` (or parks `ATTEMPT_CAP` at `InfraCap`); no receipt is
   written. Then `review.ApplyGuard` (I13) and `review.Outcome`:
   clean → `READY` at `reviewed_sha` only after CI success on it (A7),
   the deferral ledger as the consolidated comment, `SetReady(true)` with
   the head re-read before and after; accept → one
   `critic:{receipt_epoch}:{fingerprint}` feedback record per remaining
   finding (create-only, round-scoped) and
   `REMEDIATING`; at the remediation cap with findings → `PARKED
   (REVIEW_CAP)`. `REMEDIATING`: when declines leave the receipt of the
   last review attempt with no remaining accept findings and nothing else
   is claimable at its `reviewed_sha`, the clean-receipt path runs with
   `EventDeclinesCleared` (PR open at `reviewed_sha`, CI success on it,
   head re-read around `SetReady`) and the item is `READY` without a work
   attempt. `READY`: claimable feedback at `ready_sha` (other than the
   body of an approval at `ready_sha`) → readiness revoked, `ADMITTED`,
   even when an approval arrived in the same pass; otherwise an operator
   approval at `ready_sha` (`feedback.Approval`) → head re-read,
   `SquashMerge(expectedHead = ready_sha)`, merge commit at
   `merge/{item}` (create-only), `MERGED`.

**Operator declines.** An operator closes a critic finding with a pull
request comment (conversation comment, review comment or review body)
whose whole body, trimmed, is

```text
/factory decline <finding-id> <reason…>
```

for example `/factory decline R1-03 the helper is the documented
pattern`. The finding ID is the first word after the command; the reason
is the rest of the body (it may span lines) and is required. Any comment
starting with `/factory decline` is a command and is never recorded as
feedback, so its text never reaches a worker. It takes effect only when it
is well formed, written by an operator account of the tenant policy and
names a finding some receipt of the item carries (the receipt that first
carried the ID; an ID naming two different findings is ambiguous and
ignored); otherwise it is ignored and logged (`decline ignored` in the
report). The declined-set key is the finding's fingerprint, or
`id:{finding-id}` (`review.DeclineKeyID`) for a critical class (`CRASH`,
`SECURITY`, `DATA_CORRUPTION`, `ACCEPTANCE`), which no fingerprint
decline closes. `feedback.Decline` gets the finding's class from the
receipt, adds the key to `declined_fingerprints`, writes
`decline:{finding-id}` as `SOURCE_OPERATOR`/`CLOSED_DECLINED` (body =
reason; never claimable or rendered) and, for a non-critical class only,
closes the fingerprint's critic items of every round. A critical class is
closed by nothing but its own ID: the publisher closes that round's critic
item (`feedback.CloseCritic`) once no undeclined accept finding of the
round shares the fingerprint. Whether a critic item is delivered depends
only on its disposition (`feedback.Claimable` does not consult the
declined set), so a fingerprint in the declined set leaves a
critical-class finding both blocking and delivered to the worker. Comments are re-read every
pass and every write is idempotent, so a crashed decline is finished by
the next pass.

**The artifact.** `attempts/{item}/{epoch}/manifest.json` with `artifact:
{commit_sha, parent_sha, bundle_base64, sha256}`; `bundle_base64` is a
self-contained packfile (`git pack-objects --revs --stdout` of
`<commit> ^<parent>`), `sha256` over the raw bytes. A thin pack (what `git
bundle` writes) is rejected: the publisher verifies offline against the
parent's tree listing from GitHub and never fetches delta bases.

**How to use and test.** Inject the two stores, `github.Publisher`, an
`IssueFacts`, a `Policies`, a clock and a pass ID; call `Pass` once per
tick. `bazelisk test //internal/publisher:publisher_test` (rapid, seed
336) runs the simulated fault tests F02, F04, F05, F08, F15, F18, F19,
F24, F25, F27, F28, F29, F34, F37 (F21 is in internal/github) with A1, A2, A3, A7
and A8 asserted after every clean pass, a rapid property over interleaved
passes, CI conclusions, feedback and artifacts, and a failure-injection
property: every GitHub method and every store operation failing at any
call still surfaces the error and converges to the same durable state on
the next clean passes.

**Decisions this package makes that the contract leaves open.**

- The push is one receive-pack request with the old hash on the command
  line (see internal/github); go-git's higher-level `Push` and its
  `ForceWithLease` were not needed. The window between the refusal and
  the head re-read only affects which error is reported, never what is
  on the branch.
- The item CAS to `PUBLISHING` precedes the intent write, so F15 holds
  with no cross-object transaction; a crash between the two is resumed by
  RECONCILE from the manifest.
- The secret scan is built in (`SecretShaped`): OpenRouter (`sk-or-`, the
  shape intake redacts), GitHub, AWS, Google, Slack and OpenAI key
  prefixes and PEM private keys over every changed blob's full content.
  Intake's second pattern (any 32+ base64 run) is not used: it would
  reject every lockfile digest. The contract names gitleaks; running the
  binary needs the Cloud Run image, which is T026's.
- Scope comes from the `### Scope` section of the issue body as admitted:
  `IssueSource` reads `items/{item}/issue.md` (`IssueBodyName`, written by
  intake at admission) from `State`, so a later edit of the issue (a
  ticked acceptance checkbox) changes nothing. Without that object it
  falls back to the live body only while it still hashes to
  `issue_body_sha256`; otherwise, or when the stored copy does not hash to
  it, `ErrIssueChanged`. The title is the live issue's (`{repo}#{n}` when
  the issue is gone). When the facts cannot be established
  (`ErrIssueChanged`, `github.ErrIssueNotFound`) the item awaiting
  publication parks `OPERATOR` with `reason: issue-facts: …` on the work
  attempt instead of failing every pass; after the push, only the title
  is missing and the fallback title is used. Other errors are retried.
- `remediation_rounds` is incremented by the controller when the
  remediation attempt is claimed (data-model.md), not when the receipt is
  applied; the cap check here reads the counter.
- A `SOURCE_CI` record whose body is `success` is kept as the head's CI
  fact but is never claimable (`feedback.Claimable` excludes it), so it
  neither reaches a worker nor counts as feedback for leaving `READY`.
- A check-run conclusion other than `success` or `failure` (cancelled,
  skipped) keeps `PUBLISHED` waiting until `CIBound` parks it.
- A `READY` item whose head is no longer `ready_sha`, and a
  `REVIEW_RUNNING` item whose terminal review reviewed a head the open PR
  no longer has, has its pull request reverted to a draft and `ready_sha`
  cleared, and parks `EXTERNAL_BRANCH_MOVEMENT` by `EventBranchMoved`.
  `ready_sha` and `reviewed_sha` are the latest `COMPLETED` intent's
  `new_sha`, so the head moved outside the factory (ruleset B leaves only
  a bypass push); returning to `ADMITTED` would render every work attempt
  on a parent P2 rejects, until `ATTEMPT_CAP` (contracts/publication.md).
- Any claimable feedback at `ready_sha` blocks a merge, not only feedback
  newer than the approval: the rule needs no ordering of GitHub events.
  The body of an approval at `ready_sha` is not counted against itself.
- There is no ready-PR counter: capacity counts `READY` items
  (intake). `MERGED` and `PARKED` leave nothing in the pilot state for
  the publisher to undo.
- Pagination (internal/github) follows `Link: rel="next"` only on the API
  base's scheme, host and path.
- An undecided tenant policy is `ErrPolicyUndecided`: the pass does
  nothing for the item and the entry point logs it; nothing is parked.
- `BaseBranch` (`main`) is configuration; the pull request base is not in
  any record.
- The receipt step reads the review attempt's `JobRequest` for the critic
  route and refuses (`ErrInvalidConfig`) a request whose rubric pin
  differs from `Config.Rubric`: a controller and publisher released with
  different rubrics is a deployment fault, not the critic's. A missing
  request is `ErrProtocol`; `review.ErrInvalidRequest` (for example an
  item without `base_sha`) is returned, never a rejection.
- The previous round is the latest earlier review attempt that has a
  receipt; a failed review attempt in between has none and is skipped.
- A missing manifest object, a manifest that is not JSON, an envelope
  epoch other than the attempt's, an absent `review` member and a
  `review` member protojson refuses (unknown fields included) are
  rejections like `ValidateManifest`'s, with their own reason text.
- A rejected manifest counts toward `InfraCap` (default 2, the
  controller's): INFRA_FAILURE, TIMEOUT and CANCELLED attempts share it;
  at the cap the item parks `ATTEMPT_CAP`, as the controller would.
- `ErrReceiptExists` from `Record` (another pass, or a crash between the
  record and the item write) is success: the stored receipt is loaded
  and applied, never rewritten.

**Owner.** Feature 002, T023.
