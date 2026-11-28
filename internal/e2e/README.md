# internal/e2e

**Purpose.** The simulated end-to-end acceptance test of
`specs/002-single-worker-batch-pilot` (T030, evidence class `simulated`).
`TestFixtureItemReachesVerifiedPR` drives the fixture item
(`requester: fixture:e2e`, `model_route: none`, scripted critic) from
`intake.Admit` to `READY` with `ready_sha` = branch head (M1, *Definition of
verified*), then through M2: an approval by a non-operator and one at another
commit do nothing, the operator's approval at `ready_sha` merges once (F34).
`TestFixtureItemWithRevisingCriticNeverReady` is its negative twin: the pinned
task spec's Scope excludes the fixture's evidence path, so the scripted
critic returns REVISE (C01, `ACCEPTANCE`) every round; the item goes
`REMEDIATING`, runs further work attempts and parks at the remediation cap,
never `READY`. `TestRemediationAttemptReceivesRemainingFindings` runs the
same revising world and checks that every remediation attempt's
`feedback.json` carries the critic record of each remaining accept finding
of the receipt that sent the item to `REMEDIATING` (FR-014; a regression
test for round-2 findings colliding with the consumed round-1 record).
`dryrun_test.go` (F45) runs the checked-in tenant policies with only
`commit_author` set: the `example-org` fixture on the checked-in
`fixture-task.md` and the `example-partner` values reach `READY`, and below the
`factoryctl` admission refusal guard, an item admitted on the default `spec.md`
parks on C01. The fake CI concludes the policy's
own check, so `CI` is exercised as well as `ci`.
`TestClosedReadyPRParksAndFreesCapacity` takes the fixture to `READY`,
shows a second issue refused `CAPACITY`, closes the PR unmerged and shows
the next pass park the item (`PARKED_REASON_PR_CLOSED`) and the second
issue admitted (the T032 path without an M2 merge).

**What is real and what is faked.** Real: `internal/intake`, `controller`,
`credentials.Preparer`, `publisher`, `review`, `feedback`, `fixture`, and the
`//cmd/launcher` binary, executed as a process for every Batch job with the
job's three `FACTORY_*` variables. Faked: Cloud Storage (`store.NewMemory`
for the state and artifacts buckets), the V4 signer (an `httptest` server
that honours exactly the URLs it issued, per method, until expiry on the
shared clock), the reader-App bundler (the fake repository's objects bundled
with the host `git`), Batch (`batch.NewFake`, moved to RUNNING and then to
SUCCEEDED/FAILED by the launcher's exit code), GitHub
(`github.FakePublisher` and `FakeReader`), CI (the `ci` check run concluded
`success` on every new head) and `bazelisk` (a script that records its
arguments). The target repository carries only a README and the hooks
target: the spec, rubric and issue reach the launcher as attempt objects
(`task/*`), and the harness writes the admitted issue body
`items/{item}/issue.md` at admission as intake is to. One step is controller `Observe` + `Claim`, the job, a publisher
`Pass` and CI; the loop is bounded at 40 steps.

**What is asserted.** At the end of M1: `READY`, `ready_sha` = head; the
admission record (issue body hash, `base_sha`, spec pin); A1 (branch history =
COMPLETED intents, each once); the head carries the three trailers, has
`base_sha` as parent and changes only the evidence path; its
`Co-Authored-By` is the tenant policy's (a non-default co-author, rendered
by the controller from the tenant file through `controller.TenantDir`); A2; A3 and A8 (no
ignored or stale feedback claimed or delivered in any `feedback.json`, the
stranger's comment never recorded); A4 (settled ≤ reserved per attempt and
in the pilot ledger, item spend = Σ attempts); A5 (≤ 1 live job after every
claim and run, none at the end); A6 (every job's item and epoch labels,
`maxRetryCount` 0); A7 (a receipt for the head with no remaining accept
findings and `ci_result` success on the head, the check run success, the PR
not a draft); the per-attempt capability objects withdrawn and no
signed-URL request refused. The test logs the state sequence it observed
(`go test -v` or `--test_output=streamed`).

**How to run.** `bazelisk test //internal/e2e:e2e_test
--test_output=streamed`. Needs the host `git` (as `//internal/fixture`'s
tests do). This is simulated evidence only: it does not satisfy T031
(deployed fixture) or T032 (real issue).

**Owner.** Feature 002, T030.
