package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/selamy-labs/software-factory-engine/internal/telemetry"
	"math"
	"regexp"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

var itemPattern = regexp.MustCompile(`^items/[a-z0-9-]{1,63}$`)

// claimable are the states a claim starts from (I5, I8). Every one of
// them has EventClaimed and EventCapReached in the protocol table.
var claimable = map[factoryv1.Item_State]bool{
	factoryv1.Item_STATE_ADMITTED:    true,
	factoryv1.Item_STATE_REMEDIATING: true,
	factoryv1.Item_STATE_REVIEWING:   true,
}

// Claim is the result of a successful claim pass.
type Claim struct {
	Item  string
	Epoch int64
	Kind  factoryv1.Attempt_Kind
	JobID string
	// Adopted is true when the job already existed (a previous pass's
	// create timed out after creating it, F06).
	Adopted bool
	// Parked is true when the item was parked instead of claimed (budget,
	// or a deterministic input refusal); Reason says why.
	Parked bool
	Reason string
}

// Claim performs one claim pass. It returns nil, nil when there is nothing
// to do: no claimable item, the slot is held, or another pass won the
// PilotState CAS (F03, F17, F38). Before picking, with the slot free, it
// sweeps terminal attempts whose credentials were not yet withdrawn
// (sweepCleanup). The request is rendered before the slot is taken; a
// render refusal (a missing, unreadable or undecided tenant policy, a
// request the release cannot complete) is the release's fault, not the
// item's: the pass fails and takes nothing, and the item stays claimable
// for a corrected release (intake refuses an undecided tenant at
// admission). Any failure after the slot was taken retires the unrecorded
// epoch (abandonClaim): its job is cancelled and waited for, its
// credentials withdrawn, then the slot released; whatever cannot be done
// now keeps the slot for reconcileSlot. Only a refusal of the item's own
// pins (credentials.ErrAdmittedInput: its admitted spec or issue is
// missing or does not hash to its pin) parks it
// PARKED_REASON_INVALID_INPUT once retired: no release can cure that.
func (c *Controller) Claim(ctx context.Context) (claim *Claim, err error) {
	ctx, operation := telemetry.Start(ctx, "claim", "")
	defer func() { operation.End(err) }()
	return c.claim(ctx)
}

func (c *Controller) claim(ctx context.Context) (*Claim, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	pilot, _, err := c.readPilot(ctx)
	if err != nil {
		return nil, err
	}
	if pilot.GetSlot() != nil {
		return nil, nil
	}
	items, err := c.listItems(ctx)
	if err != nil {
		return nil, err
	}
	items, err = c.completedAdmissions(ctx, items)
	if err != nil {
		return nil, err
	}
	if err := c.sweepCleanup(ctx, items); err != nil {
		return nil, err
	}
	picked := pickClaimable(items, pilot.GetActiveItem())
	if picked == nil {
		return nil, nil
	}
	return c.claimPicked(ctx, pilot, picked)
}

// completedAdmissions excludes newly written items until intake either
// records the completed decision. Other states have
// already passed admission and retain their existing claim behavior.
func (c *Controller) completedAdmissions(ctx context.Context, items []itemRecord) ([]itemRecord, error) {
	result := make([]itemRecord, 0, len(items))
	for _, record := range items {
		item := record.item
		if item.GetState() != factoryv1.Item_STATE_ADMITTED || item.GetEpoch() != 0 {
			result = append(result, record)
			continue
		}
		complete, err := c.hasAdmissionDecision(ctx, item)
		if err != nil {
			return nil, err
		}
		if complete {
			result = append(result, record)
		}
	}
	return result, nil
}

func (c *Controller) hasAdmissionDecision(ctx context.Context, item *factoryv1.Item) (bool, error) {
	name := "decisions/" + strings.TrimPrefix(item.GetName(), "items/")
	data, _, err := c.State.Get(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("controller: read admission decision: %w", err)
	}
	decision := &factoryv1.IntakeDecision{}
	if err := proto.Unmarshal(data, decision); err != nil {
		return false, fmt.Errorf("controller: decode admission decision: %w", err)
	}
	return decision.GetOutcome() == factoryv1.IntakeDecision_OUTCOME_ADMITTED && decision.GetItem() == item.GetName(), nil
}

func (c *Controller) admitPickedRepo(item *factoryv1.Item) error {
	repo := item.GetRequest().GetRepository()
	allowlist := c.Config.TargetAllowlist
	if len(allowlist) == 0 {
		return fmt.Errorf("target allowlist is nil or empty")
	}
	if _, err := runner.AdmitTargetRepo(repo, item.GetBaseSha(), allowlist, c.Config.TargetEvidence); err != nil {
		return fmt.Errorf("repository %q not in target allowlist: %w", repo, err)
	}
	return nil
}

func (c *Controller) checkSingleAttemptExceeded(ctx context.Context, item *factoryv1.Item) error {
	if !c.Config.SingleAttempt {
		return nil
	}
	if len(item.GetAttempts()) >= 1 {
		return fmt.Errorf("single attempt limit: item already has %d attempt(s)", len(item.GetAttempts()))
	}
	jobID := JobID(item.GetName(), 1)
	if status, err := c.Jobs.Get(ctx, jobID); err == nil && status.State != batch.StateUnspecified {
		return fmt.Errorf("single attempt limit: job %s already exists in batch", jobID)
	}
	return nil
}

func (c *Controller) claimPicked(ctx context.Context, pilot *factoryv1.PilotState, picked *itemRecord) (*Claim, error) {
	item, gen := picked.item, picked.gen
	if err := c.admitPickedRepo(item); err != nil {
		return c.park(ctx, item, gen, factoryv1.ParkedReason_PARKED_REASON_INVALID_INPUT, err)
	}
	in, ok, err := c.prepareInput(ctx, item)
	if err != nil || !ok {
		return nil, err
	}
	reservation := c.reservationFor(item)
	if !c.budgetAllows(pilot, item, reservation) {
		return c.park(ctx, item, gen, factoryv1.ParkedReason_PARKED_REASON_BUDGET, nil)
	}
	if err := c.checkSingleAttemptExceeded(ctx, item); err != nil {
		return c.park(ctx, item, gen, factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP, err)
	}
	epoch, err := c.nextEpoch(ctx, item)
	if err != nil {
		return nil, err
	}
	if c.Config.SingleAttempt && epoch > 1 {
		return c.park(ctx, item, gen, factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP, fmt.Errorf("single attempt limit: job for epoch %d already exists or attempted", epoch-1))
	}
	req, err := c.Render(item, epoch, kindFor(item.GetState()), in.parent, reservation)
	if err != nil {
		return nil, err
	}
	return c.claimRendered(ctx, item, gen, req, in)
}

func (c *Controller) claimRendered(ctx context.Context, item *factoryv1.Item, gen int64, req *factoryv1.JobRequest, in workInput) (*Claim, error) {
	epoch, reservation := req.GetEpoch(), req.GetReservedMicros()
	if err := c.takeSlot(ctx, item.GetName(), epoch, reservation); err != nil {
		if errors.Is(err, store.ErrPreconditionFailed) || errors.Is(err, errSlotTaken) {
			return nil, nil
		}
		return nil, err
	}
	claim, err := c.runClaim(ctx, item, gen, req, in)
	if err == nil {
		return claim, nil
	}
	if abandonErr := c.abandonClaim(ctx, item.GetName(), epoch, reservation); abandonErr != nil {
		return nil, errors.Join(err, abandonErr)
	}
	if refused(err) {
		return c.parkRefused(ctx, item.GetName(), epoch, err)
	}
	return nil, err
}

// refused reports whether err is a refusal no later pass or release can
// cure because it is the item's own: an admitted spec or issue that is
// missing or does not match the pin recorded at admission. A tenant
// policy, a request-check or a rubric fault is the release's, and a
// missing dependency or a transport error is transient; none of them
// parks.
func refused(err error) bool {
	return errors.Is(err, credentials.ErrAdmittedInput)
}

// parkRefused parks the item after a refused claim was retired, from a
// fresh read (the retirement does not write the item, but another writer
// may have). An item that is no longer claimable at the same epoch, or
// that recorded the attempt after all, is left alone and the refusal
// returned.
func (c *Controller) parkRefused(ctx context.Context, itemName string, epoch int64, cause error) (*Claim, error) {
	item, gen, err := c.readItem(ctx, itemName)
	if err != nil {
		return nil, errors.Join(cause, err)
	}
	if !isClaimable(item) || attemptAt(item, epoch) != nil || item.GetEpoch() >= epoch {
		return nil, cause
	}
	return c.park(ctx, item, gen, factoryv1.ParkedReason_PARKED_REASON_INVALID_INPUT, cause)
}

// nextEpoch is the epoch a claim of item renders: one past both the item's
// epoch and every epoch already rendered for it (`items/{item}/jobs/
// {epoch}`). An epoch rendered but never recorded on the item was retired
// (retireUnrecorded); it is never reused, because its job may still exist
// while Batch deletes it, and a Create under its ID would find that job.
func (c *Controller) nextEpoch(ctx context.Context, item *factoryv1.Item) (int64, error) {
	prefix := JobRequestPrefix(item.GetName())
	names, err := c.State.List(ctx, prefix)
	if err != nil {
		return 0, fmt.Errorf("controller: list %s: %w", prefix, err)
	}
	highest := item.GetEpoch()
	for _, name := range names {
		if epoch, err := strconv.ParseInt(strings.TrimPrefix(name, prefix), 10, 64); err == nil {
			highest = max(highest, epoch)
		}
	}
	return highest + 1, nil
}

// itemRecord is an item and the generation it was read at.
type itemRecord struct {
	item *factoryv1.Item
	gen  int64
}

// listItems reads every item record (`items/{item}`), in lexical order.
func (c *Controller) listItems(ctx context.Context) ([]itemRecord, error) {
	names, err := c.State.List(ctx, "items/")
	if err != nil {
		return nil, fmt.Errorf("controller: list items: %w", err)
	}
	var records []itemRecord
	for _, name := range names {
		if !itemPattern.MatchString(name) {
			continue
		}
		item, gen, err := c.readItem(ctx, name)
		if err != nil {
			return nil, err
		}
		records = append(records, itemRecord{item: item, gen: gen})
	}
	return records, nil
}

// finished are the item states that no longer occupy the pilot: an
// active_item in one of them (or with no record) is free, the same rule
// intake applies when it admits the next item (B3).
var finished = map[factoryv1.Item_State]bool{
	factoryv1.Item_STATE_MERGED: true,
	factoryv1.Item_STATE_PARKED: true,
}

// pickClaimable returns the one item a pass may claim: the active item when
// it is claimable; nothing while the active item is still in flight
// (unfinished, but waiting on the publisher or an operator); else, when the
// active item is finished or has no record (F36), the lexically first
// claimable item (F17's two admitted items are still one claim, by the
// PilotState CAS). Only OWNER_FACTORY items qualify (F22).
func pickClaimable(items []itemRecord, active string) *itemRecord {
	var first *itemRecord
	activeInFlight := false
	for i := range items {
		item := items[i].item
		if item.GetName() == active {
			if isClaimable(item) {
				return &items[i]
			}
			activeInFlight = !finished[item.GetState()]
			continue
		}
		if first == nil && isClaimable(item) {
			first = &items[i]
		}
	}
	if activeInFlight {
		return nil
	}
	return first
}

func isClaimable(item *factoryv1.Item) bool {
	return item.GetOwner() == factoryv1.Item_OWNER_FACTORY && claimable[item.GetState()]
}

// reservationFor is what a claim of item reserves: the item's per-attempt
// limit, except for a fixture item (`model_route: none`, which spends
// nothing on a model), which reserves only the compute estimate for the
// profile's run bound, capped by the per-attempt limit (at least 1 micro,
// so the budget check and the request's positive reservation hold).
// Reservations never shrink once recorded; this makes them start
// right-sized.
func (c *Controller) reservationFor(item *factoryv1.Item) int64 {
	perAttempt := item.GetRequest().GetLimits().GetPerAttemptMicros()
	if modelRoute(item) != ModelRouteNone || perAttempt <= 0 {
		return perAttempt
	}
	_, run := c.bounds()
	compute := int64(math.Ceil(float64(c.Config.ComputeHourlyMicros) * run.Hours()))
	return max(1, min(perAttempt, compute))
}

// budgetAllows checks the next reservation against the item's total and
// the pilot's total (I4, F14). Reservations are never released once an
// attempt is recorded, so Σ reserved is what binds (contracts/review.md,
// *Critic route and budget*).
func (c *Controller) budgetAllows(pilot *factoryv1.PilotState, item *factoryv1.Item, reservation int64) bool {
	if c.Config.SingleAttempt && pilot.GetReservedMicros() > 0 {
		return false
	}
	var itemReserved int64
	for _, a := range item.GetAttempts() {
		itemReserved += a.GetReservedMicros()
	}
	return reservation > 0 &&
		itemReserved+reservation <= item.GetRequest().GetLimits().GetTotalMicros() &&
		pilot.GetReservedMicros()+reservation <= c.Config.PilotTotalMicros
}

// park moves the item to PARKED with reason through the protocol; cause,
// when set, is reported as the claim's reason.
func (c *Controller) park(ctx context.Context, item *factoryv1.Item, gen int64, reason factoryv1.ParkedReason, cause error) (*Claim, error) {
	next, err := protocol.Next(item.GetState(), protocol.EventCapReached)
	if err != nil {
		return nil, err
	}
	item.State = next
	item.ParkedReason = reason
	if err := c.writeItem(ctx, item, gen); err != nil {
		return nil, err
	}
	claim := &Claim{Item: item.GetName(), Epoch: item.GetEpoch(), Parked: true, Reason: reason.String()}
	if cause != nil {
		claim.Reason += ": " + cause.Error()
	}
	return claim, nil
}

var errSlotTaken = errors.New("controller: slot taken")

// takeSlot is the claim CAS on PilotState: one attempt, so two racing
// passes resolve to exactly one winner (F03). It re-checks the slot
// against the generation it writes with, and stamps the take time that
// reconcileSlot waits out before it retires an unrecorded epoch.
func (c *Controller) takeSlot(ctx context.Context, item string, epoch, reservation int64) error {
	return c.casPilot(ctx, 1, func(s *factoryv1.PilotState) error {
		if s.GetSlot() != nil {
			return errSlotTaken
		}
		s.ActiveItem = item
		s.Slot = &factoryv1.PilotState_Slot{Item: item, Epoch: epoch, TakeTime: timestamppb.New(c.Clock.Now())}
		s.ReservedMicros += reservation
		return nil
	})
}

// abandonClaim undoes a claim that failed after the slot was taken. When
// the item recorded the attempt after all (a write whose answer was lost),
// nothing is undone: Observe owns a recorded attempt. Otherwise the
// unrecorded epoch is retired (retireUnrecorded). An error keeps the slot;
// the next pass's reconcileSlot retries.
func (c *Controller) abandonClaim(ctx context.Context, itemName string, epoch, reserved int64) error {
	item, _, err := c.readItem(ctx, itemName)
	if err != nil {
		return err
	}
	if attemptAt(item, epoch) != nil {
		return nil
	}
	return c.retireUnrecorded(ctx, item, epoch, reserved)
}

// retireUnrecorded retires an epoch that holds the slot but was never
// recorded on the item (a claim that failed or crashed between takeSlot and
// recordClaim). In order: the deterministic job `{item}-{epoch}`, when it
// exists, is cancelled and waited for until terminal; a job that started
// ran with the epoch's credentials, so it is recorded as a CANCELLED
// attempt settled like any other (recordRetired: compute over its run time
// plus the provider's usage for its key, read before the key is revoked),
// which keeps its reservation and counts toward the item's budget and
// infra cap (S2); the job is deleted when its labels match; the
// credentials are withdrawn (any minted key revoked); only then is the
// slot freed and, for a job that never started (it spent nothing), the
// reservation returned. The epoch itself is never claimed again
// (nextEpoch): Batch deletes a job asynchronously, so its ID may still
// name the deleting job. Any step that fails returns its error with the
// slot held (ErrStuckJob for a job that will not stop), so nothing is
// re-claimed while a job or a key of the epoch may still be live.
func (c *Controller) retireUnrecorded(ctx context.Context, item *factoryv1.Item, epoch, reserved int64) error {
	itemName := item.GetName()
	attempt := &factoryv1.Attempt{
		Epoch: epoch, Kind: c.unrecordedKind(ctx, item, epoch), JobId: JobID(itemName, epoch), ReservedMicros: reserved,
	}
	status, err := c.Jobs.Get(ctx, attempt.GetJobId())
	switch {
	case errors.Is(err, batch.ErrNotFound):
		// No job ever ran with the epoch's credentials: nothing was spent.
	case err != nil:
		return fmt.Errorf("controller: get job %s: %w", attempt.GetJobId(), err)
	default:
		if err := c.retireJob(ctx, item, attempt, status); err != nil {
			return err
		}
	}
	if err := c.cleanup(ctx, itemName, epoch); err != nil {
		return err
	}
	settled, unreserved := attempt.GetSettledMicros(), reserved
	if attempt.GetOutcome() != factoryv1.Attempt_OUTCOME_UNSPECIFIED {
		unreserved = 0
	}
	err = c.releaseSlot(ctx, itemName, epoch, settled, unreserved)
	if errors.Is(err, errSlotNotHeld) {
		return nil
	}
	return err
}

func (c *Controller) retireJob(ctx context.Context, item *factoryv1.Item, attempt *factoryv1.Attempt, status batch.JobStatus) error {
	var err error
	if !status.State.Terminal() {
		if status, err = c.cancelAndWait(ctx, attempt.GetJobId()); err != nil {
			return err
		}
	}
	if !status.StartTime.IsZero() || c.Config.SingleAttempt {
		if err := c.recordRetired(ctx, item, attempt, status); err != nil {
			return err
		}
	}
	_, err = c.deleteJob(ctx, item.GetName(), attempt, &observed{JobStatus: status})
	return err
}

// unrecordedKind is the kind of the retired epoch's job: the kind of the
// request rendered for it (`items/{item}/jobs/{epoch}`, which the claim
// records before any job of the epoch can exist), not the kind a claim
// from the item's current state would start: the item may have moved on
// (a REVIEWING claim retired after the publisher parked the item is still
// a review). Without a recorded request no job ran, and the state's kind
// stands.
func (c *Controller) unrecordedKind(ctx context.Context, item *factoryv1.Item, epoch int64) factoryv1.Attempt_Kind {
	req := &factoryv1.JobRequest{}
	err := c.readMessage(ctx, JobRequestName(item.GetName(), epoch), req)
	if err == nil && req.GetEpoch() == epoch && req.GetKind() != factoryv1.Attempt_KIND_UNSPECIFIED {
		return req.GetKind()
	}
	return kindFor(item.GetState())
}

// reasonRetired is the reason of an attempt recorded at retirement.
const reasonRetired = "retired: the claim was never recorded"

func (c *Controller) updateRetiredState(current *factoryv1.Item, attempt *factoryv1.Attempt) error {
	current.Attempts = append(current.GetAttempts(), attempt)
	if claimable[current.GetState()] && c.capReached(current) {
		next, err := protocol.Next(current.GetState(), protocol.EventCapReached)
		if err != nil {
			return err
		}
		current.State, current.ParkedReason = next, factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP
	}
	return nil
}

// recordRetired settles the retired epoch's started job as a CANCELLED
// attempt and appends it to the item, applying the caps (an item at its
// infra cap parks ATTEMPT_CAP, as at observation). It re-reads the item
// for each CAS attempt; an item that already carries the epoch is left
// alone.
func (c *Controller) recordRetired(ctx context.Context, item *factoryv1.Item, attempt *factoryv1.Attempt, status batch.JobStatus) error {
	model, known := c.modelSpend(ctx, item, attempt)
	reason := reasonRetired
	reason = retainDiagnosticFailure(reason, status.Reason)
	if !known {
		reason = joinReason(reason, reasonModelUsageUnknown)
	}
	c.recordOutcome(attempt, &observed{JobStatus: status}, nil, factoryv1.Attempt_OUTCOME_CANCELLED, reason, model)
	for range recordAttempts {
		current, gen, err := c.readItem(ctx, item.GetName())
		if err != nil {
			return err
		}
		if attemptAt(current, attempt.GetEpoch()) != nil {
			return nil
		}
		if err := c.updateRetiredState(current, attempt); err != nil {
			return err
		}
		err = c.writeItem(ctx, current, gen)
		if !errors.Is(err, store.ErrPreconditionFailed) {
			return err
		}
	}
	return fmt.Errorf("%w: item %s", errPilotContended, item.GetName())
}

// attemptAt returns the item's attempt at epoch, nil when none is recorded.
func attemptAt(item *factoryv1.Item, epoch int64) *factoryv1.Attempt {
	for _, a := range item.GetAttempts() {
		if a.GetEpoch() == epoch {
			return a
		}
	}
	return nil
}

// runClaim is everything after the slot is held: record the rendered
// request, prepare credentials (with the work attempt's feedback.json),
// create or adopt the job, record the attempt with its claimed feedback IDs
// and move the item.
func (c *Controller) runClaim(ctx context.Context, item *factoryv1.Item, gen int64, req *factoryv1.JobRequest, in workInput) (*Claim, error) {
	policy := c.Config.TargetAllowlist[req.GetRepository()]
	policyJSON, err := json.Marshal(policy)
	if err != nil {
		return nil, fmt.Errorf("controller: encode target policy: %w", err)
	}
	kind, epoch, reservation := req.GetKind(), req.GetEpoch(), req.GetReservedMicros()
	req.TraceParent = telemetry.Carrier(ctx)
	if err := c.recordRequest(ctx, req); err != nil {
		return nil, err
	}
	env, err := c.Preparer.Prepare(ctx, credentials.Input{
		Request: req, ModelCreditMicros: item.GetRequest().GetLimits().GetModelCreditMicros(),
		Feedback: in.delivery,
	})
	if err != nil {
		return nil, err
	}
	attempt := &factoryv1.Attempt{
		Epoch: epoch, Kind: kind, JobId: JobID(item.GetName(), epoch),
		ReservedMicros: reservation, ParentSha: in.parent,
		ClaimedFeedbackIds: in.ids,
		CreateTime:         timestamppb.New(c.Clock.Now()),
	}
	adopted, err := c.createOrAdopt(ctx, c.jobSpec(req, env, policyJSON))
	if errors.Is(err, batch.ErrQuota) {
		return c.recordQuota(ctx, item, gen, attempt, err)
	}
	if err != nil {
		return nil, err
	}
	if err := c.recordClaimRetrying(ctx, item, gen, attempt); err != nil {
		// The job exists but the item did not record it: Claim's
		// abandonClaim cancels it and keeps the slot until it is terminal.
		return nil, err
	}
	return &Claim{Item: item.GetName(), Epoch: epoch, Kind: kind, JobID: attempt.GetJobId(), Adopted: adopted}, nil
}

// recordAttempts bounds the item CAS retries after a concurrent writer
// moved the record without changing what the claim depends on.
const recordAttempts = 3

// recordClaimRetrying records the claim; when the CAS loses to a write that
// left the item in the same claimable state with the same owner and epoch
// (an unrelated field changed), it re-reads and retries. Any other change
// (the operator took the item, another pass claimed it) is a lost claim.
func (c *Controller) recordClaimRetrying(ctx context.Context, item *factoryv1.Item, gen int64, attempt *factoryv1.Attempt) error {
	state, epoch := item.GetState(), item.GetEpoch()
	for range recordAttempts {
		err := c.recordClaim(ctx, item, gen, attempt)
		if !errors.Is(err, store.ErrPreconditionFailed) {
			return err
		}
		current, currentGen, readErr := c.readItem(ctx, item.GetName())
		if readErr != nil {
			return errors.Join(err, readErr)
		}
		if !isClaimable(current) || current.GetState() != state || current.GetEpoch() != epoch {
			return err
		}
		item, gen = current, currentGen
	}
	return fmt.Errorf("%w: item %s", errPilotContended, item.GetName())
}

// recordRequest writes the durable `items/{item}/jobs/{epoch}` record,
// create-only: nextEpoch never renders an epoch twice, and the record is
// what marks the epoch used, so it exists before any job or credential of
// the epoch can.
func (c *Controller) recordRequest(ctx context.Context, req *factoryv1.JobRequest) error {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return fmt.Errorf("controller: marshal request: %w", err)
	}
	name := JobRequestName(req.GetItem(), req.GetEpoch())
	if _, err := c.State.Put(ctx, name, data, 0); err != nil {
		return fmt.Errorf("controller: write %s: %w", name, err)
	}
	return nil
}

// errNotAdoptable: a job under the attempt's ID exists but is not the job
// this claim submitted (another request digest, other labels, or a job
// already terminal or being deleted).
var errNotAdoptable = errors.New("controller: existing job is not this attempt's")

// createOrAdopt creates the job; when Create's outcome is unknown or a job
// with the ID already exists it reads the job back by its deterministic ID
// and adopts it only when it is this claim's own submission (F06): live
// (queued or running), labelled with this item and epoch, and carrying
// this request's digest. Quota and other errors are returned.
func (c *Controller) createOrAdopt(ctx context.Context, spec batch.JobSpec) (adopted bool, err error) {
	ref, err := c.Jobs.Create(ctx, spec)
	switch {
	case err == nil && !ref.Existed:
		return false, nil
	case errors.Is(err, batch.ErrQuota):
		return false, err
	}
	status, getErr := c.Jobs.Get(ctx, spec.JobID)
	if getErr != nil {
		if err != nil {
			return false, err
		}
		return false, fmt.Errorf("controller: get job %s: %w", spec.JobID, getErr)
	}
	if !adoptable(status, spec) {
		return false, errors.Join(err, fmt.Errorf("%w: %s is %s with request %q", errNotAdoptable, spec.JobID, status.State, status.RequestSHA256))
	}
	return true, nil
}

// adoptable reports whether the job status is the live job spec submits.
func adoptable(status batch.JobStatus, spec batch.JobSpec) bool {
	if status.State != batch.StateQueued && status.State != batch.StateRunning {
		return false
	}
	for k, v := range spec.Labels() {
		if status.Labels[k] != v {
			return false
		}
	}
	return status.RequestSHA256 != "" && status.RequestSHA256 == spec.Env[batch.EnvRequestSHA256]
}

// recordQuota records a QUOTA attempt (its reservation stands, settled 0),
// applies the quota cap and releases the slot (F09). The item keeps its
// state unless the cap parks it.
func (c *Controller) recordQuota(ctx context.Context, item *factoryv1.Item, gen int64, attempt *factoryv1.Attempt, cause error) (*Claim, error) {
	attempt.Outcome = factoryv1.Attempt_OUTCOME_QUOTA
	attempt.Reason = "quota: " + cause.Error()
	attempt.EndTime = timestamppb.New(c.Clock.Now())
	item.Epoch = attempt.GetEpoch()
	item.Attempts = append(item.GetAttempts(), attempt)
	if c.capReached(item) {
		next, err := protocol.Next(item.GetState(), protocol.EventCapReached)
		if err != nil {
			return nil, err
		}
		item.State, item.ParkedReason = next, factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP
	}
	if err := c.writeItem(ctx, item, gen); err != nil {
		return nil, err
	}
	if err := c.releaseSlot(ctx, item.GetName(), attempt.GetEpoch(), 0, 0); err != nil && !errors.Is(err, errSlotNotHeld) {
		return nil, err
	}
	if err := c.cleanup(ctx, item.GetName(), attempt.GetEpoch()); err != nil {
		return nil, err
	}
	return &Claim{Item: item.GetName(), Epoch: attempt.GetEpoch(), Kind: attempt.GetKind(), JobID: attempt.GetJobId(), Parked: item.GetState() == factoryv1.Item_STATE_PARKED}, nil
}

// recordClaim appends the attempt, bumps the epoch and moves the item with
// EventClaimed, all in one CAS on the generation the pass read.
func (c *Controller) recordClaim(ctx context.Context, item *factoryv1.Item, gen int64, attempt *factoryv1.Attempt) error {
	next, err := protocol.Next(item.GetState(), protocol.EventClaimed)
	if err != nil {
		return err
	}
	if item.GetState() == factoryv1.Item_STATE_REMEDIATING {
		item.RemediationRounds++
	}
	item.State = next
	item.Epoch = attempt.GetEpoch()
	item.Attempts = append(item.GetAttempts(), attempt)
	item.TraceParent = telemetry.Carrier(ctx)
	return c.writeItem(ctx, item, gen)
}
