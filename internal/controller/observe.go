package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/selamy-labs/software-factory-engine/internal/telemetry"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Manifest outcomes the launcher reports (contracts/job.md, *Launcher*
// step 6). Anything else in `outcome` is read as succeeded only when the
// job itself succeeded.
const (
	ManifestOutcomeSucceeded       = "succeeded"
	ManifestOutcomeSemanticFailure = "semantic_failure"
)

// Manifest is the JSON the launcher uploads as `manifest.json`: the
// attempt's epoch (I2), its outcome, a reason, and the AttemptMetrics in
// protojson. The publisher reads the artifact fields it needs from the
// same object; the controller reads only these.
type Manifest struct {
	Epoch              int64                       `json:"epoch"`
	Outcome            string                      `json:"outcome"`
	Reason             string                      `json:"reason,omitempty"`
	Metrics            json.RawMessage             `json:"metrics,omitempty"`
	Artifact           *ManifestArtifact           `json:"artifact,omitempty"`
	AdvisoryGateReport *runner.GateExecutionReport `json:"advisory_gate_report,omitempty"`
	GateReport         *runner.GateExecutionReport `json:"gate_report,omitempty"`
}

// GetGateReport returns AdvisoryGateReport if set, falling back to GateReport.
func (m *Manifest) GetGateReport() *runner.GateExecutionReport {
	if m == nil {
		return nil
	}
	if m.AdvisoryGateReport != nil {
		return m.AdvisoryGateReport
	}
	return m.GateReport
}

// ManifestArtifact captures the minimal artifact fields needed by controller observation.
type ManifestArtifact struct {
	CommitSHA string `json:"commit_sha"`
}

// Observation is the result of an observe pass that reached a terminal
// state. Observe returns nil, nil when there is no live attempt or the job
// is still within its bounds.
type Observation struct {
	Item    string
	Epoch   int64
	Outcome factoryv1.Attempt_Outcome
	Reason  string
	// State is the item's state after the pass.
	State factoryv1.Item_State
	// Settled is the settlement in micro-USD (≤ the reservation).
	SettledMicros int64
	// JobDeleted is true when the job's labels matched and it was deleted.
	JobDeleted bool
}

// Bound reasons.
const (
	reasonQueueBound = "timeout: queue-bound"
	reasonRunBound   = "timeout: run-bound"
)

// Observe performs one observe pass for item. With a live attempt it reads
// the job; a job past its queue or run bound is cancelled and waited for
// (bounded by Config.CancelWait; ErrStuckJob when still live, the item and
// slot untouched, I7). A terminal job is classified, settled, recorded on
// the attempt, the caps applied, the item moved through the protocol, the
// slot released, the job deleted when its labels match (I6) and the
// credentials withdrawn.
func (c *Controller) Observe(ctx context.Context, itemName string) (observation *Observation, err error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	item, gen, err := c.readItem(ctx, "items/"+credentials.ItemID(itemName))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ctx, operation := telemetry.Start(ctx, "observe", item.GetTraceParent())
	defer func() { operation.End(err) }()
	attempt := liveAttempt(item)
	if attempt == nil || !protocol.HoldsSlot(item.GetState()) {
		return nil, c.reconcileSlot(ctx, item)
	}
	status, err := c.terminalStatus(ctx, attempt)
	if err != nil {
		return nil, err
	}
	if status == nil {
		return nil, nil
	}
	return c.settle(ctx, item, gen, attempt, status)
}

// reconcileSlot frees a slot still held by an item with no live attempt.
// When the slot's epoch is recorded on the item (a pass that recorded the
// outcome and crashed before releasing), the slot is freed and that
// attempt's settlement carried into the pilot ledger. When it is not (a
// pass that crashed between takeSlot and recordClaim, or whose abandon
// failed), the epoch is retired: its job cancelled and waited for, its
// spend settled, its credentials withdrawn, the rest of its reservation
// returned (retireUnrecorded). A slot taken less than Config.PassTimeout
// ago is left alone: the pass that took it may still be claiming (an
// overlapping manual execution, say), and every pass ends by its timeout.
func (c *Controller) reconcileSlot(ctx context.Context, item *factoryv1.Item) error {
	pilot, _, err := c.readPilot(ctx)
	if err != nil {
		return err
	}
	slot := pilot.GetSlot()
	if slot.GetItem() != item.GetName() {
		return nil
	}
	epoch := slot.GetEpoch()
	recorded := attemptAt(item, epoch)
	if recorded == nil {
		if c.claimMayBeRunning(slot) {
			return nil
		}
		return c.retireUnrecorded(ctx, item, epoch, c.unrecordedReservation(ctx, item, epoch))
	}
	err = c.releaseSlot(ctx, item.GetName(), epoch, recorded.GetSettledMicros(), 0)
	if errors.Is(err, errSlotNotHeld) {
		return nil
	}
	return err
}

// claimMayBeRunning reports whether the pass that took slot may still be
// running: its take time is less than Config.PassTimeout ago. A slot with
// no take time predates the stamp and is treated as old.
func (c *Controller) claimMayBeRunning(slot *factoryv1.PilotState_Slot) bool {
	if slot.GetTakeTime() == nil {
		return false
	}
	return c.Clock.Now().Sub(slot.GetTakeTime().AsTime()) < c.Config.PassTimeout
}

// unrecordedReservation is what takeSlot reserved for an unrecorded epoch:
// the rendered request's reserved_micros when the pass got as far as
// recording it, else the same reservationFor the claim computed.
func (c *Controller) unrecordedReservation(ctx context.Context, item *factoryv1.Item, epoch int64) int64 {
	req := &factoryv1.JobRequest{}
	err := c.readMessage(ctx, JobRequestName(item.GetName(), epoch), req)
	if err == nil && req.GetEpoch() == epoch && req.GetReservedMicros() > 0 {
		return req.GetReservedMicros()
	}
	return c.reservationFor(item)
}

// observed is a terminal job status plus the controller's own bound
// verdict (empty when the job ended by itself).
type observed struct {
	batch.JobStatus
	missing bool
	bound   string
}

// terminalStatus returns the job's terminal status, cancelling and waiting
// at a bound; nil when the job is live and within bounds.
func (c *Controller) terminalStatus(ctx context.Context, attempt *factoryv1.Attempt) (*observed, error) {
	status, err := c.Jobs.Get(ctx, attempt.GetJobId())
	if errors.Is(err, batch.ErrNotFound) {
		return &observed{missing: true}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("controller: get job %s: %w", attempt.GetJobId(), err)
	}
	if status.State.Terminal() {
		return &observed{JobStatus: status}, nil
	}
	bound := c.exceededBound(status)
	if bound == "" {
		return nil, nil
	}
	final, err := c.cancelAndWait(ctx, attempt.GetJobId())
	if err != nil {
		return nil, err
	}
	return &observed{JobStatus: final, bound: bound}, nil
}

// exceededBound names the bound a live job has passed: the queue bound
// while queued, the run bound while running (F10). A terminal job is
// judged by boundOf at classification.
func (c *Controller) exceededBound(status batch.JobStatus) string {
	if status.State != batch.StateQueued && status.State != batch.StateRunning {
		return ""
	}
	return c.boundOf(status, c.Clock.Now())
}

// boundOf names the bound the job's own timeline exceeded, measured to its
// end time when it has one and to now otherwise: queue residence until the
// task started, run time after. Empty when within both bounds.
func (c *Controller) boundOf(status batch.JobStatus, now time.Time) string {
	queue, run := c.bounds()
	ref := now
	if !status.EndTime.IsZero() {
		ref = status.EndTime
	}
	switch {
	case status.CreateTime.IsZero():
		return ""
	case status.StartTime.IsZero() && ref.Sub(status.CreateTime) >= queue:
		return reasonQueueBound
	case !status.StartTime.IsZero() && status.StartTime.Sub(status.CreateTime) >= queue:
		return reasonQueueBound
	case !status.StartTime.IsZero() && ref.Sub(status.StartTime) >= run:
		return reasonRunBound
	}
	return ""
}

func (c *Controller) bounds() (queue, run time.Duration) {
	queue, _ = time.ParseDuration(c.Config.Profile.QueueBound)
	run, _ = time.ParseDuration(c.Config.Profile.RunBound)
	return queue, run
}

// cancelAndWait cancels the job and polls until terminal or CancelWait
// elapses (ErrStuckJob).
func (c *Controller) cancelAndWait(ctx context.Context, jobID string) (batch.JobStatus, error) {
	if err := c.Jobs.Cancel(ctx, jobID); err != nil {
		return batch.JobStatus{}, fmt.Errorf("controller: cancel %s: %w", jobID, err)
	}
	deadline := c.Clock.Now().Add(c.Config.CancelWait)
	for {
		status, err := c.Jobs.Get(ctx, jobID)
		if err != nil {
			return batch.JobStatus{}, fmt.Errorf("controller: get job %s: %w", jobID, err)
		}
		if status.State.Terminal() {
			return status, nil
		}
		if !c.Clock.Now().Before(deadline) {
			return batch.JobStatus{}, fmt.Errorf("%w: %s is %s", ErrStuckJob, jobID, status.State)
		}
		if err := c.Clock.Sleep(ctx, c.Config.CancelPoll); err != nil {
			return batch.JobStatus{}, err
		}
	}
}

// settle records the terminal attempt and moves the item.
func (c *Controller) settle(ctx context.Context, item *factoryv1.Item, gen int64, attempt *factoryv1.Attempt, status *observed) (*Observation, error) {
	manifest, ref, err := c.readManifest(ctx, item.GetName(), attempt.GetEpoch())
	if err != nil {
		return nil, err
	}
	outcome, reason := c.classify(attempt.GetKind(), status, manifest)
	reason = retainDiagnosticFailure(reason, status.Reason)
	model, known := c.modelSpend(ctx, item, attempt)
	if !known {
		reason = joinReason(reason, reasonModelUsageUnknown)
	}
	c.recordOutcome(attempt, status, manifest, outcome, reason, model)
	attempt.Manifest = ref
	if err := c.applyOutcome(item, attempt); err != nil {
		return nil, err
	}
	if err := c.writeItem(ctx, item, gen); err != nil {
		return nil, err
	}
	if err := c.releaseSlot(ctx, item.GetName(), attempt.GetEpoch(), attempt.GetSettledMicros(), 0); err != nil && !errors.Is(err, errSlotNotHeld) {
		return nil, err
	}
	deleted, err := c.deleteJob(ctx, item.GetName(), attempt, status)
	if err != nil {
		return nil, err
	}
	if err := c.cleanup(ctx, item.GetName(), attempt.GetEpoch()); err != nil {
		return nil, err
	}
	return &Observation{
		Item: item.GetName(), Epoch: attempt.GetEpoch(), Outcome: outcome, Reason: reason,
		State: item.GetState(), SettledMicros: attempt.GetSettledMicros(), JobDeleted: deleted,
	}, nil
}

// readManifest reads the attempt's manifest; nil when absent or stamped
// with another epoch (I2: a late upload from an older attempt is ignored).
// With the manifest it returns the reference that pins the bytes it read:
// the object name, its generation and their digest, which the attempt
// records so the publisher reads exactly those bytes (P1).
func (c *Controller) readManifest(ctx context.Context, itemName string, epoch int64) (*Manifest, *factoryv1.ObjectRef, error) {
	name := credentials.ManifestObject(credentials.ItemID(itemName), epoch)
	data, gen, err := c.Artifacts.Get(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("controller: read manifest: %w", err)
	}
	m := &Manifest{}
	if err := json.Unmarshal(data, m); err != nil || m.Epoch != epoch {
		return nil, nil, nil
	}
	sum := sha256.Sum256(data)
	return m, &factoryv1.ObjectRef{Object: name, Generation: gen, Sha256: hex.EncodeToString(sum[:])}, nil
}

// classify maps the terminal observation onto Attempt.outcome and reason
// (data-model.md, *Attempt outcomes and caps*): a bound beats everything,
// a missing job and a manifest-reported semantic failure come next, then
// the job's own terminal state.
func (c *Controller) classify(kind factoryv1.Attempt_Kind, status *observed, manifest *Manifest) (factoryv1.Attempt_Outcome, string) {
	if bound := c.terminalBound(status); bound != "" {
		return factoryv1.Attempt_OUTCOME_TIMEOUT, bound
	}
	if status.missing {
		return factoryv1.Attempt_OUTCOME_INFRA_FAILURE, "job-missing"
	}
	if manifest != nil && manifest.Outcome == ManifestOutcomeSemanticFailure {
		// A critic has no semantic failure of its own: a review attempt that
		// reports one produced no usable receipt, an infrastructure fault
		// (it counts toward the infra cap, not the semantic cap).
		if kind == factoryv1.Attempt_KIND_REVIEW {
			return factoryv1.Attempt_OUTCOME_INFRA_FAILURE, "review-semantic-failure: " + manifest.Reason
		}
		return factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE, "semantic: " + manifest.Reason
	}
	switch status.State {
	case batch.StateSucceeded:
		return classifySuccess(kind, manifest)
	case batch.StateCancelled:
		return factoryv1.Attempt_OUTCOME_CANCELLED, "cancelled: " + status.Reason
	case batch.StateFailed:
		return factoryv1.Attempt_OUTCOME_INFRA_FAILURE, "job-failed: " + status.Reason
	}
	return factoryv1.Attempt_OUTCOME_INFRA_FAILURE, "job-" + status.State.String()
}

// terminalBound is the bound the controller cancelled at, or the bound a
// job that failed or was cancelled had already passed by its own timeline
// (Batch's maxRunDuration, or a cancel from an earlier pass).
func (c *Controller) terminalBound(status *observed) string {
	if status.bound != "" {
		return status.bound
	}
	if status.State == batch.StateFailed || status.State == batch.StateCancelled {
		return c.boundOf(status.JobStatus, c.Clock.Now())
	}
	return ""
}

func validateWorkGateReport(manifest *Manifest) (factoryv1.Attempt_Outcome, string) {
	report := manifest.GetGateReport()
	if report == nil {
		return factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE, "gate-report-missing"
	}
	if !report.Advisory {
		return factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE, "gate-report-not-advisory"
	}
	if manifest.Artifact == nil || manifest.Artifact.CommitSHA == "" {
		return factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE, "no-artifact"
	}
	if report.CommitSha != manifest.Artifact.CommitSHA {
		return factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE, "gate-commit-mismatch"
	}
	return factoryv1.Attempt_OUTCOME_SUCCEEDED, ""
}

// classifySuccess: a succeeded job counts only with a manifest of the
// attempt's own epoch; a work attempt without one produced no artifact, a
// review attempt no manifest.
func classifySuccess(kind factoryv1.Attempt_Kind, manifest *Manifest) (factoryv1.Attempt_Outcome, string) {
	if manifest == nil {
		if kind == factoryv1.Attempt_KIND_REVIEW {
			return factoryv1.Attempt_OUTCOME_INFRA_FAILURE, "no-manifest"
		}
		return factoryv1.Attempt_OUTCOME_INFRA_FAILURE, "no-artifact"
	}
	if kind == factoryv1.Attempt_KIND_WORK {
		if outcome, reason := validateWorkGateReport(manifest); outcome != factoryv1.Attempt_OUTCOME_SUCCEEDED {
			return outcome, reason
		}
	}
	return factoryv1.Attempt_OUTCOME_SUCCEEDED, ""
}

func runTime(s batch.JobStatus) time.Duration {
	if s.StartTime.IsZero() || s.EndTime.IsZero() {
		return 0
	}
	return s.EndTime.Sub(s.StartTime)
}

// recordOutcome stamps outcome, settlement, end time and metrics on the
// attempt. Compute is the profile's hourly estimate over the run time;
// model spend is modelMicros, read from the provider (modelSpend), never
// the worker-reported model cost in the manifest, which is untrusted and
// overwritten; settled never exceeds the reservation (I4). Queue time comes
// from the job status; the other metrics from the manifest when present
// (FR-018).
func (c *Controller) recordOutcome(attempt *factoryv1.Attempt, status *observed, manifest *Manifest, outcome factoryv1.Attempt_Outcome, reason string, modelMicros int64) {
	metrics := manifestMetrics(manifest)
	compute := int64(float64(c.Config.ComputeHourlyMicros) * runTime(status.JobStatus).Hours())
	metrics.ComputeCostMicros = compute
	metrics.ModelCostMicros = modelMicros
	if !status.CreateTime.IsZero() && !status.StartTime.IsZero() {
		metrics.QueueDuration = durationpb.New(status.StartTime.Sub(status.CreateTime))
	}
	attempt.Outcome = outcome
	attempt.Reason = reason
	attempt.SettledMicros = min(attempt.GetReservedMicros(), compute+modelMicros)
	attempt.EndTime = timestamppb.New(c.Clock.Now())
	attempt.Metrics = metrics
}

// reasonModelUsageUnknown is appended to an attempt's reason when its model
// spend could not be read from the provider and was settled at the full
// model credit.
const reasonModelUsageUnknown = "model-usage-unknown"

const reasonDiagnosticPersistenceFailed = "diagnostic persistence failed"

func retainDiagnosticFailure(reason, statusReason string) string {
	if strings.Contains(statusReason, reasonDiagnosticPersistenceFailed) && !strings.Contains(reason, reasonDiagnosticPersistenceFailed) {
		return joinReason(reason, reasonDiagnosticPersistenceFailed)
	}
	return reason
}

func joinReason(reason, extra string) string {
	if reason == "" {
		return extra
	}
	return reason + "; " + extra
}

// modelSpend is the attempt's model spend in micro-USD, settled from the
// provider (B6): zero for `model_route: none`; otherwise the usage the
// provider reports for the attempt's child key, read before Cleanup revokes
// it. When the key ID or the usage cannot be read (no UsageReader, no
// credentials.json, a provider error), known is false and the spend is the
// item's full model credit, the worst case the key's limit allows, never 0.
func (c *Controller) modelSpend(ctx context.Context, item *factoryv1.Item, attempt *factoryv1.Attempt) (micros int64, known bool) {
	if modelRoute(item) == ModelRouteNone {
		return 0, true
	}
	credit := item.GetRequest().GetLimits().GetModelCreditMicros()
	if c.Usage == nil {
		return credit, false
	}
	id := c.modelKeyID(ctx, item.GetName(), attempt.GetEpoch())
	if id == "" {
		return credit, false
	}
	usage, err := c.Usage.KeyUsage(ctx, id)
	if err != nil || usage < 0 {
		return credit, false
	}
	return usage, true
}

// modelKeyID reads the child key's revocation ID from the attempt's
// credentials.json; empty when it cannot be read.
func (c *Controller) modelKeyID(ctx context.Context, item string, epoch int64) string {
	data, _, err := c.Artifacts.Get(ctx, credentials.CredentialsObject(credentials.ItemID(item), epoch))
	if err != nil {
		return ""
	}
	var b credentials.Bundle
	if err := json.Unmarshal(data, &b); err != nil {
		return ""
	}
	return b.ModelKeyID
}

func manifestMetrics(m *Manifest) *factoryv1.AttemptMetrics {
	metrics := &factoryv1.AttemptMetrics{}
	if m == nil || len(m.Metrics) == 0 {
		return metrics
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(m.Metrics, metrics); err != nil {
		return &factoryv1.AttemptMetrics{}
	}
	return metrics
}

// isTerminalRefusal reports whether an attempt reason represents a non-retryable terminal refusal.
func isTerminalRefusal(reason string) bool {
	return strings.Contains(reason, "terminal-refusal") || strings.Contains(reason, "preflight-blocked")
}

// applyOutcome moves the item for the recorded outcome: a work success is
// EventArtifactVerified; a review success stays in REVIEW_RUNNING for the
// receipt step (internal/review); any failure is EventCapReached when a
// cap is reached, EventAttemptFailed otherwise.
func (c *Controller) applyOutcome(item *factoryv1.Item, attempt *factoryv1.Attempt) error {
	var event protocol.Event
	switch {
	case attempt.GetOutcome() == factoryv1.Attempt_OUTCOME_SUCCEEDED && attempt.GetKind() == factoryv1.Attempt_KIND_REVIEW:
		return nil
	case attempt.GetOutcome() == factoryv1.Attempt_OUTCOME_SUCCEEDED:
		event = protocol.EventArtifactVerified
	case isTerminalRefusal(attempt.GetReason()) || c.capReached(item) || (c.Config.SingleAttempt && len(item.GetAttempts()) >= 1):
		event = protocol.EventCapReached
	default:
		event = protocol.EventAttemptFailed
	}
	next, err := protocol.Next(item.GetState(), event)
	if err != nil {
		return err
	}
	item.State = next
	if event == protocol.EventCapReached {
		if isTerminalRefusal(attempt.GetReason()) {
			item.ParkedReason = factoryv1.ParkedReason_PARKED_REASON_INVALID_INPUT
		} else {
			item.ParkedReason = factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP
		}
	}
	return nil
}

// capTable maps each outcome to the cap it counts toward.
var capTable = map[factoryv1.Attempt_Outcome]func(Config) int32{
	factoryv1.Attempt_OUTCOME_INFRA_FAILURE:    func(c Config) int32 { return c.InfraCap },
	factoryv1.Attempt_OUTCOME_TIMEOUT:          func(c Config) int32 { return c.InfraCap },
	factoryv1.Attempt_OUTCOME_CANCELLED:        func(c Config) int32 { return c.InfraCap },
	factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE: func(c Config) int32 { return c.SemanticCap },
	factoryv1.Attempt_OUTCOME_QUOTA:            func(c Config) int32 { return c.QuotaCap },
}

// capReached reports whether any cap is reached by the item's attempts.
// TIMEOUT and CANCELLED share the infra cap (data-model.md).
func (c *Controller) capReached(item *factoryv1.Item) bool {
	if c.Config.SingleAttempt && len(item.GetAttempts()) >= 1 {
		return true
	}
	counts := map[int32]int32{}
	for _, a := range item.GetAttempts() {
		limit, counted := capTable[a.GetOutcome()]
		if !counted {
			continue
		}
		key := capKey(a.GetOutcome())
		counts[key]++
		if counts[key] >= limit(c.Config) {
			return true
		}
	}
	return false
}

// capKey groups outcomes that share a cap.
func capKey(o factoryv1.Attempt_Outcome) int32 {
	switch o {
	case factoryv1.Attempt_OUTCOME_TIMEOUT, factoryv1.Attempt_OUTCOME_CANCELLED:
		return int32(factoryv1.Attempt_OUTCOME_INFRA_FAILURE)
	}
	return int32(o)
}

// deleteJob deletes the terminal job only when its labels name this item
// and epoch (I6). A missing job is nothing to delete.
func (c *Controller) deleteJob(ctx context.Context, itemName string, attempt *factoryv1.Attempt, status *observed) (bool, error) {
	if status.missing {
		return false, nil
	}
	labels := status.Labels
	if labels[batch.LabelItem] != credentials.ItemID(itemName) || labels[batch.LabelEpoch] != fmt.Sprint(attempt.GetEpoch()) {
		return false, nil
	}
	err := c.Jobs.Delete(ctx, attempt.GetJobId())
	if errors.Is(err, batch.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("controller: delete job %s: %w", attempt.GetJobId(), err)
	}
	return true, nil
}
