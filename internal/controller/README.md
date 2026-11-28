# internal/controller

**Purpose.** The controller pass of plan.md *Passes* (FR-005 to FR-008,
FR-018, FR-025, FR-026): one bounded `Claim` and one bounded `Observe` per
invocation over `store.Store` (state and artifacts buckets), `batch.Jobs`,
`credentials.Preparer`, the versioned profile (`tools/deploy.ParseProfile`
of `infra/profiles/standard-v1.json`) and a `Clock`. Every state change
goes through `protocol.Next`.

- **Claim**: with the slot free, first sweep every terminal attempt
  lacking its `attempts/{item}/{epoch}/cleaned` marker (state bucket)
  through `Preparer.Cleanup` and write the marker; a failed sweep stops
  the pass, so no credentials are minted while an old key may be live.
  Then the one claimable item (`ADMITTED`, `REMEDIATING` or `REVIEWING`,
  owner `FACTORY`): the active item when claimable; nothing while the
  active item is unfinished; else, when the active item is `MERGED`,
  `PARKED` or has no record, the lexically first claimable item (B3, the
  same rule intake admits by); its head (the
  latest `COMPLETED` intent's `new_sha`, else `base_sha`); for a work
  claim, the *Settled set* gate of contracts/publication.md after a
  publication (CI on the head concluded, read from the publisher's
  `SOURCE_CI` record keyed to the head or a receipt's `ci_result`; on
  `success` a receipt for the head exists). An unsettled head skips the
  pass; the `CI_TIMEOUT` park is the publisher's (`PUBLISHED` step). A
  work claim then takes `feedback.Claimable(items/{item}/feedback/*, head)`
  as `Attempt.claimed_feedback_ids` and passes
  `feedback.RenderDelivery` of them to `Preparer.Prepare` (the `feedback`
  member of `credentials.json`); nothing is consumed here (the publisher's
  completion does, P5), so a comment arriving during the attempt goes to
  the next one (F20). A review claim receives no feedback: it passes the
  critic's own earlier findings (`review.EarlierFindings` of the item's
  receipts, nil before the first; the `critic_findings` member) and renders
  `review_round = remediation_rounds + 1`; the reservation is
  `per_attempt` for a model-backed item and, for a fixture item
  (`model_route: none`), the compute estimate for the profile's run bound
  (`ceil(compute hourly × run bound)`, at least 1, at most `per_attempt`);
  budget check
  (item total and pilot total, else park `BUDGET`); the epoch is one past
  the item's and every epoch already rendered under
  `items/{item}/jobs/` (an epoch is never reused); render `JobRequest`
  (profile digest = `sha256:` of the profile bytes, `model_route: none`
  for items whose `requester` starts with `fixture:`, `cache` never set and
  refused if present); a render refusal (`ErrInvalidConfig`, such as a
  missing or undecided tenant policy) is the release's and fails the
  pass with nothing taken and the item still claimable; PilotState CAS
  takes the slot, the reservation and the take time (a lost CAS is a clean no-op: F03, F17,
  F38); record the request create-only as `items/{item}/jobs/{epoch}`;
  `Preparer.Prepare` (task inputs first: an admitted spec or issue that
  is missing or does not match its pin is `credentials.ErrAdmittedInput`,
  the item's own fault, and the item is parked `INVALID_INPUT` once the
  epoch is retired, before any bundle is fetched; any other refusal fails
  the pass without parking); `Create` the job `{item}-{epoch}` (on an unknown outcome or an
  existing job, adopt it only when it is live, labelled with the item and
  epoch and carries this request's digest, F06; `QUOTA` attempt on a
  quota denial, F09); append the `Attempt`; CAS the item with
  `EventClaimed`. Any failure after the slot was taken (a lost claim CAS
  included) retires the unrecorded epoch: the job `{item}-{epoch}` is
  cancelled and waited for until terminal; a job that started is recorded
  as a `CANCELLED` attempt settled like any other (compute plus the
  provider's usage, read before the key is revoked) and counted against
  the caps; the job is deleted (labels matching), the credentials are
  withdrawn, and only then is the slot freed (the reservation returned
  when the job never started); a step that fails (`ErrStuckJob` for a job
  that will not stop) keeps the slot for Observe to retry.
- **Observe**: with a live attempt, `Get` the job; past the queue or run
  bound, `Cancel` and wait up to `Config.CancelWait` (`ErrStuckJob` when
  still live: the item and slot stay, I7); classify the terminal state
  (`TIMEOUT` at a bound, `INFRA_FAILURE` on failure or a success without
  `manifest.json`, `SEMANTIC_FAILURE` when a work attempt's manifest says
  so (a review attempt's `semantic_failure` is `INFRA_FAILURE`),
  `CANCELLED`, `SUCCEEDED` with a manifest of the attempt's own epoch);
  settle (`compute hourly × run time + model spend`, never above the
  reservation). Model spend is read from the provider through
  `Controller.Usage` (`UsageReader.KeyUsage` of the child key named in
  `credentials.json`, before the key is revoked): 0 for a fixture item,
  and the item's full model credit with reason `model-usage-unknown` when
  it cannot be read; the manifest's model cost is untrusted and
  overwritten. Record `AttemptMetrics` (queue time from the job, the rest
  from the manifest); apply the caps (2 infra / 2 semantic /
  3 quota); move the item (`EventArtifactVerified`, `EventAttemptFailed`,
  `EventCapReached`); release the slot; delete the job only when its
  labels name the item and epoch (I6); `Preparer.Cleanup` and the
  cleaned marker. With no live attempt, Observe reconciles a slot the item
  still holds: a recorded epoch's settlement is carried and the slot
  freed; an unrecorded epoch (a crash between taking the slot and
  recording the claim) is retired as above, its reservation read from
  `items/{item}/jobs/{epoch}` or recomputed, but only once
  `Config.PassTimeout` (4 min) has passed since the slot's take time, so a
  pass still claiming is never undone by an overlapping one. A review
  success leaves the item in `REVIEW_RUNNING` for the receipt step
  (`internal/review`).
- **PrintRelease**: the `--print-release` dry pass (P04) from
  `WORKER_IMAGE_DIGEST` and `PROFILE_DIGEST`.

**What to read first.** `Config` and `Controller` in `controller.go`;
`Claim` in `claim.go`; `Observe` and `classify` in `observe.go`.

**API.** `Controller{State, Artifacts, Jobs, Preparer, Usage, Clock, Config}`
(`Usage` is a `UsageReader`, implemented by `gcp.ModelKeys`; nil settles
every model-backed attempt at its full credit)
with `Claim`, `Observe`, `Render`; `ValidateRequest`; `Config`
(`DefaultConfig`, `Validate`, `ProfileDigest`); `Clock`, `RealClock`;
`Claim`, `Observation`, `Manifest`, `Release`, `PrintRelease`; names
`PilotStateName`, `JobRequestName`, `JobID`, `CleanedName`; `ErrStuckJob`,
`ErrCacheConfigured`, `ErrInvalidConfig`, `ErrInvalidDeps`.

**How to use and test.** The Cloud Run Job entry point (T026) builds a
`Controller`, runs `Observe` for the active item then `Claim`, and logs
`ErrStuckJob`. `bazelisk test //internal/controller:controller_test`
(rapid, seed 336) runs the simulated fault suite F01, F03, F06, F07, F09,
F10, F11, F14, F17, F22, F23, F36, F38 over the fakes and a property over
interleaved passes asserting A4, A5 and A6 after every step.

**Owner.** Feature 002, T022.
