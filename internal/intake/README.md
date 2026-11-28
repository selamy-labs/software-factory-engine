# internal/intake

**Purpose.** The executable form of
`specs/002-.../contracts/intake.md` (FR-001 to FR-005a, User Story 3):
`Decide` evaluates an `IntakeRequest` against the contract's checks in the
contract's order and returns an `IntakeDecision`; `Admit` is `Decide` plus
the durable writes. Every rejection reason has a table test (F30 to F33,
F35, F14, F16); a rapid property checks that every valid request's `Item`
round-trips through the store with ordered limits.

**What to read first.** The `checks` table in `intake.go` (one function per
contract step, in order), then the ordering comment on `Admit`, then
`write.go` for the fences.

**API.** `Config` (`DefaultConfig`, `Validate`), `PilotLimits`, `Deps`,
`Decide`, `Admit`; object names `ItemName`, `IssueName`, `SpecName`, `DecisionName`, `IndexName`,
`BranchName`, `PilotStateName`; `Redacted`; the `Default*` constants (D10
limits, marker, watcher label and prefix, K); `ErrInvalidRequest`,
`ErrInvalidConfig`, `ErrInvalidDeps`.

**Decisions this package makes that the contract leaves open.**

- Reasons accumulate: a request learns every applicable reason at once,
  deduplicated, in contract order. `APP_NOT_INSTALLED` alone
  short-circuits, because nothing else can be read without the App.
- A missing issue is `ISSUE_NOT_OPEN` (the enum's own wording); the form
  and label checks need a body and are skipped for it.
- `Config.OptInLabel`, when set, is the only label a request may name;
  empty accepts the request's label. Either way the issue must carry the
  request's label.
- Absent limit fields take the D10 defaults field by field (as the proto
  says) and the filled limits are what the `Item` records, so the
  controller reserves against what intake checked. Each field must also
  stay within its pilot counterpart, not only the total.
- The recorded request is the caller's request with any key-shaped value
  in `requester` replaced by `[redacted]` (`sk-or-` keys and any 32-plus
  character base64 or hex run). The caller's message is never mutated.
- The tenant policy check is `Deps.TenantDecided`, a function of the
  owner, so `Decide` stays free of the filesystem; `factoryctl` passes
  `publisher.DirPolicies.Decided` over the checkout's
  `infra/profiles/tenants` (the files the release bakes), so intake and
  the controller read the same policy with the same parser. A missing or
  undecided policy is `TENANT_POLICY_UNDECIDED`; an unreadable one is a
  dependency error.
- Ownership checks the watcher label and the one branch the port can
  name, `{FleetBranchPrefix}{issue}`; the port has no branch listing.
- Capacity is computed from the item records, never from counters: the
  active item is free when absent, missing, or `MERGED`/`PARKED` and not
  holding the worker slot (admission replaces it in the same CAS); K is
  the number of items in `READY` with a non-empty `ready_sha`; there is
  no counter on the pilot state. An item whose PR was closed unmerged is
  `PARKED` (`PARKED_REASON_PR_CLOSED`, by the publisher) and so frees
  both.
- The item records are read outside the `pilot/state` CAS, and that is
  bounded, not racy: every change that could take capacity back writes
  `pilot/state` (a claim sets `active_item` and the slot; an admission
  sets `active_item`) and so fails the CAS, which re-reads and re-checks;
  the only other item that can move is the active one, and admission
  requires it `MERGED` or `PARKED`, both terminal. Only the active item
  ever reaches `READY`. So a stale read refuses, never over-admits, for
  any number of concurrent intake processes. An operator resume of a
  `PARKED` item, which does not exist yet, must write `pilot/state` to
  keep this true (contracts/intake.md, step 5).
- Write order on admission: item, issue body (`items/{id}/issue.md`, the
  bytes `issue_body_sha256` hashes, `IssueName`), spec (`items/{id}/spec.md`,
  the bytes `spec_sha256` hashes, `SpecName`; the controller delivers this
  copy to every attempt), index, pilot state CAS,
  decision. The
  `Admit` doc comment says why item-before-index is the safe order for one
  controller and how each later failure rolls back the earlier writes. A
  contended pilot-state CAS is retried `casAttempts` times; a re-read that
  shows the slot taken is a `CAPACITY` rejection, exhaustion is an error
  the caller retries.
- A malformed request, config or dependency set is an error, not a
  decision; nothing is written for it.

**How to use and test.** Build a `Config` from `DefaultConfig()` plus the
opt-in label, the allowlist and the spec path; inject `Deps` with the
GitHub reader, the store, a clock, an ID source and the pinned spec bytes.
`bazelisk test //internal/intake:intake_test` (rapid, seed 336).

**Owner.** Feature 002, T021.
