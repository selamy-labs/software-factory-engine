// Package publisher is the publisher pass of the factory: the one owner of
// every transition after a work attempt's artifact exists and before a
// human merges (specs/002-single-worker-batch-pilot/contracts/
// publication.md, FR-010 to FR-017; data-model.md I1, I2, I3, I9, I12,
// I13).
//
// One call to Pass runs one tick: P0 takes the lease; RECONCILE finishes
// or supersedes every pending publication; then, for the active item, the
// state decides the step: AWAITING_PUBLISH is verified (P1, P2), fenced by
// an intent (P3), pushed fast-forward (P4) and completed only after the
// head is re-read (P5); PUBLISHED waits for the protected check on the
// head; REVIEW_RUNNING applies the head's receipt; READY watches for
// feedback and for the operator's approval at ready_sha. On every tick the
// pull request's comments, reviews and check runs are ingested as
// untrusted feedback and readiness is revoked wherever the head and
// ready_sha disagree.
//
// The controller owns claims and attempt observation; this package never
// claims and never writes a job. Transitions go through internal/protocol;
// every durable write is a compare-and-swap through internal/store.
package publisher

import (
	"context"
	"errors"
	"fmt"
	"github.com/selamy-labs/software-factory-engine/internal/telemetry"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// PilotStateName is the object holding the PilotState (data-model.md,
// *Records*); the same name the controller uses.
const PilotStateName = "pilot/state"

// Defaults (D10, D12, D13).
const (
	DefaultLeaseTTL       = 5 * time.Minute
	DefaultSemanticCap    = 2
	DefaultInfraCap       = 2
	DefaultRemediationCap = 2
	DefaultCIBound        = 2 * time.Hour
	DefaultBaseBranch     = "main"
)

// Errors of the pass that are the operator's to resolve, never retried
// blindly.
var (
	// ErrInvalidConfig is returned by Pass for a Config that fails Validate.
	ErrInvalidConfig = errors.New("publisher: invalid config")
	// ErrInvalidDeps is returned by Pass when a dependency is nil.
	ErrInvalidDeps = errors.New("publisher: invalid dependencies")
	// ErrPolicyUndecided is returned by Pass when the active item's tenant
	// policy has an undecided field: the publisher refuses to publish and
	// does nothing (infra/profiles/tenants/README.md). The entry point
	// logs it; no state changes.
	ErrPolicyUndecided = errors.New("publisher: tenant policy undecided")
	// ErrProtocol wraps a transition the protocol does not allow; a
	// caller treats it as a bug, never as retryable.
	ErrProtocol = errors.New("publisher: protocol violation")
)

// Config is the pass's tunable behaviour.
type Config struct {
	// LeaseTTL is how long the publisher lease lasts without renewal.
	LeaseTTL time.Duration
	// SemanticCap is the semantic-failure cap (D10); a P2 rejection or a CI
	// failure that reaches it parks the item.
	SemanticCap int32
	// InfraCap is the infra-failure cap (D10, the controller's); a review
	// manifest the publisher rejects is an infra failure (F25) and parks
	// the item when it reaches the cap.
	InfraCap int32
	// RemediationCap is the remediation-round cap (D12).
	RemediationCap int32
	// CIBound is how long PUBLISHED waits for the check to conclude before
	// parking with CI_TIMEOUT (D13).
	CIBound time.Duration
	// BaseBranch is the branch pull requests target.
	BaseBranch string
	// Rubric is the review rubric critic manifests are validated against;
	// it must be the pin the controller renders into review job requests
	// (PinRubric, LoadRubric). DefaultConfig leaves it empty: it is
	// release binding, not a default.
	Rubric Rubric
}

// DefaultConfig returns the pilot defaults.
func DefaultConfig() Config {
	return Config{
		LeaseTTL: DefaultLeaseTTL, SemanticCap: DefaultSemanticCap, InfraCap: DefaultInfraCap, RemediationCap: DefaultRemediationCap,
		CIBound: DefaultCIBound, BaseBranch: DefaultBaseBranch,
	}
}

// Validate reports the first invalid field.
func (c Config) Validate() error {
	switch {
	case c.LeaseTTL <= 0:
		return fmt.Errorf("%w: LeaseTTL %s", ErrInvalidConfig, c.LeaseTTL)
	case c.SemanticCap < 1 || c.InfraCap < 1 || c.RemediationCap < 1:
		return fmt.Errorf("%w: caps must be at least 1", ErrInvalidConfig)
	case c.CIBound <= 0:
		return fmt.Errorf("%w: CIBound %s", ErrInvalidConfig, c.CIBound)
	case c.BaseBranch == "":
		return fmt.Errorf("%w: BaseBranch is empty", ErrInvalidConfig)
	}
	return c.Rubric.validate()
}

// IssueFacts yields what the publisher needs from the item's issue: the
// pull request title and the allowed path prefixes of its Scope section.
// IssueSource reads them from GitHub and checks the body against the
// digest pinned at admission.
type IssueFacts interface {
	IssueFacts(ctx context.Context, item *factoryv1.Item) (title string, scope []string, err error)
}

// Publisher holds the dependencies of a pass. Every field is required.
type Publisher struct {
	// State is the state bucket; Artifacts the artifacts bucket.
	State     store.Store
	Artifacts store.Store
	// GitHub is the writing port.
	GitHub github.Publisher
	// Issues yields the title and scope of the item's issue.
	Issues IssueFacts
	// Policies yields the tenant policy per repository owner.
	Policies Policies
	// Now is the clock.
	Now func() time.Time
	// PassID identifies this pass as the lease holder (structured logs
	// carry it too).
	PassID string
	// Config is the tunable behaviour.
	Config Config
	// Log receives one line per decision; nil discards.
	Log func(format string, args ...any)
}

func (p *Publisher) validate() error {
	switch {
	case p.State == nil || p.Artifacts == nil:
		return fmt.Errorf("%w: State and Artifacts are required", ErrInvalidDeps)
	case p.GitHub == nil:
		return fmt.Errorf("%w: GitHub is nil", ErrInvalidDeps)
	case p.Issues == nil:
		return fmt.Errorf("%w: Issues is nil", ErrInvalidDeps)
	case p.Policies == nil:
		return fmt.Errorf("%w: Policies is nil", ErrInvalidDeps)
	case p.Now == nil:
		return fmt.Errorf("%w: Now is nil", ErrInvalidDeps)
	case p.PassID == "":
		return fmt.Errorf("%w: PassID is empty", ErrInvalidDeps)
	}
	return p.Config.Validate()
}

func (p *Publisher) logf(format string, args ...any) {
	if p.Log != nil {
		p.Log(format, args...)
	}
}

// Report says what a pass did, for the entry point's log line.
type Report struct {
	// Held is false when another live pass holds the lease; nothing ran.
	Held bool
	// Item is the active item the pass acted on, if any.
	Item string
	// State is the item's state after the pass.
	State factoryv1.Item_State
	// Actions lists the decisions taken, in order.
	Actions []string
}

func (r *Report) act(format string, args ...any) {
	r.Actions = append(r.Actions, fmt.Sprintf(format, args...))
}

// Pass runs one publisher tick. It returns a nil error and Held false when
// another live holder has the lease (F29, F38). ErrPolicyUndecided is
// returned, after RECONCILE, when the active item's tenant cannot be
// published for; nothing else changes.
func (p *Publisher) Pass(ctx context.Context) (*Report, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	report := &Report{}
	held, err := p.acquireLease(ctx)
	if err != nil || !held {
		return report, err
	}
	report.Held = true
	defer p.releaseLease(ctx)
	if err := p.reconcile(ctx, report); err != nil {
		return report, err
	}
	pilot, _, err := p.readPilot(ctx)
	if err != nil {
		return report, err
	}
	if pilot.GetActiveItem() == "" {
		return report, nil
	}
	return report, p.active(ctx, pilot.GetActiveItem(), report)
}

// active runs the state-specific step on the active item.
func (p *Publisher) active(ctx context.Context, name string, report *Report) (err error) {
	item, gen, err := p.readItem(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx, operation := telemetry.Start(ctx, "publish", item.GetTraceParent())
	defer func() { operation.End(err) }()
	report.Item = name
	report.State = item.GetState()
	pol, err := p.policyFor(ctx, item)
	if err != nil {
		return err
	}
	t := &tick{p: p, item: item, gen: gen, pol: pol, report: report}
	if err := t.maintain(ctx); err != nil {
		return err
	}
	step, ok := steps[t.item.GetState()]
	if !ok {
		return nil
	}
	err = step(t, ctx)
	report.State = t.item.GetState()
	return err
}

// steps maps each state the publisher owns a transition out of to its
// step. States absent here only get maintain.
var steps = map[factoryv1.Item_State]func(*tick, context.Context) error{
	factoryv1.Item_STATE_AWAITING_PUBLISH: (*tick).publish,
	factoryv1.Item_STATE_PUBLISHED:        (*tick).convergeCI,
	factoryv1.Item_STATE_REVIEW_RUNNING:   (*tick).applyReceipt,
	factoryv1.Item_STATE_REMEDIATING:      (*tick).remediating,
	factoryv1.Item_STATE_READY:            (*tick).ready,
}

// tick is one pass's view of the active item.
type tick struct {
	p      *Publisher
	item   *factoryv1.Item
	gen    int64
	pol    TenantPolicy
	report *Report
	// events are the pull request's events this pass ingested.
	events []feedbackEvent
}

func (p *Publisher) policyFor(ctx context.Context, item *factoryv1.Item) (TenantPolicy, error) {
	owner, _, err := SplitRepository(item.GetRequest().GetRepository())
	if err != nil {
		return TenantPolicy{}, err
	}
	pol, err := p.Policies.Policy(ctx, owner)
	if err != nil {
		return TenantPolicy{}, err
	}
	if pol.Undecided() {
		return TenantPolicy{}, fmt.Errorf("%w: owner %s", ErrPolicyUndecided, owner)
	}
	return pol, nil
}

// SplitRepository splits `owner/name`.
func SplitRepository(repository string) (owner, repo string, err error) {
	owner, repo, ok := strings.Cut(repository, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", fmt.Errorf("%w: repository %q is not owner/name", ErrInvalidConfig, repository)
	}
	return owner, repo, nil
}

// --- durable records ----------------------------------------------------------

func (p *Publisher) readItem(ctx context.Context, name string) (*factoryv1.Item, int64, error) {
	data, gen, err := p.State.Get(ctx, name)
	if err != nil {
		return nil, 0, fmt.Errorf("publisher: read %s: %w", name, err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		return nil, 0, fmt.Errorf("publisher: decode %s: %w", name, err)
	}
	return item, gen, nil
}

// writeItem stores the item by compare-and-swap on gen and returns the new
// generation. A lost CAS is returned as is (wrapping
// store.ErrPreconditionFailed): the caller's view was stale (F15).
func (p *Publisher) writeItem(ctx context.Context, item *factoryv1.Item, gen int64) (int64, error) {
	item.UpdateTime = timestamppb.New(p.Now())
	data, err := proto.Marshal(item)
	if err != nil {
		return 0, fmt.Errorf("publisher: marshal item: %w", err)
	}
	newGen, err := p.State.Put(ctx, item.GetName(), data, gen)
	if err != nil {
		return 0, fmt.Errorf("publisher: write %s: %w", item.GetName(), err)
	}
	return newGen, nil
}

// transition applies event to the tick's item through the protocol and
// writes it. reason is the parked reason when the event parks.
func (t *tick) transition(ctx context.Context, event protocol.Event, reason factoryv1.ParkedReason) error {
	next, err := protocol.Next(t.item.GetState(), event)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrProtocol, err)
	}
	t.item.State = next
	if next == factoryv1.Item_STATE_PARKED {
		t.item.ParkedReason = reason
	}
	gen, err := t.p.writeItem(ctx, t.item, t.gen)
	if err != nil {
		return err
	}
	t.gen = gen
	t.report.act("%s: %s -> %s", t.item.GetName(), event, next)
	t.p.logf("item=%s epoch=%d pass=%s event=%s state=%s", t.item.GetName(), t.item.GetEpoch(), t.p.PassID, event, next)
	return nil
}

func (p *Publisher) readPilot(ctx context.Context) (*factoryv1.PilotState, int64, error) {
	state := &factoryv1.PilotState{}
	data, gen, err := p.State.Get(ctx, PilotStateName)
	if errors.Is(err, store.ErrNotFound) {
		return state, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("publisher: read pilot state: %w", err)
	}
	if err := proto.Unmarshal(data, state); err != nil {
		return nil, 0, fmt.Errorf("publisher: decode pilot state: %w", err)
	}
	return state, gen, nil
}

// errSkip is returned by a casPilot mutation that wants no write.
var errSkip = errors.New("skip")

const pilotAttempts = 5

// casPilot reads, mutates and writes the pilot state, retrying a lost
// generation race up to pilotAttempts times. A mutation returning errSkip
// ends the loop without a write and without error.
func (p *Publisher) casPilot(ctx context.Context, mutate func(*factoryv1.PilotState) error) error {
	var lost error
	for range pilotAttempts {
		state, gen, err := p.readPilot(ctx)
		if err != nil {
			return err
		}
		if err := mutate(state); errors.Is(err, errSkip) {
			return nil
		} else if err != nil {
			return err
		}
		data, err := proto.Marshal(state)
		if err != nil {
			return fmt.Errorf("publisher: marshal pilot state: %w", err)
		}
		if _, err = p.State.Put(ctx, PilotStateName, data, gen); err == nil {
			return nil
		} else if !errors.Is(err, store.ErrPreconditionFailed) {
			return fmt.Errorf("publisher: write pilot state: %w", err)
		}
		lost = err
	}
	return fmt.Errorf("publisher: pilot state contended: %w", lost)
}

// lastAttempt returns the item's most recent attempt, nil without one.
func lastAttempt(item *factoryv1.Item) *factoryv1.Attempt {
	attempts := item.GetAttempts()
	if len(attempts) == 0 {
		return nil
	}
	return attempts[len(attempts)-1]
}

// attemptAt returns the attempt claimed in epoch, nil without one.
func attemptAt(item *factoryv1.Item, epoch int64) *factoryv1.Attempt {
	for _, a := range item.GetAttempts() {
		if a.GetEpoch() == epoch {
			return a
		}
	}
	return nil
}

// semanticFailures counts the attempts that failed semantically.
func semanticFailures(item *factoryv1.Item) int32 {
	var n int32
	for _, a := range item.GetAttempts() {
		if a.GetOutcome() == factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE {
			n++
		}
	}
	return n
}

// failSemantic records a semantic failure on attempt with reason and moves
// the item by EventAttemptFailed, or by EventCapReached when the semantic
// cap is now reached (data-model.md, *Attempt outcomes and caps*).
func (t *tick) failSemantic(ctx context.Context, attempt *factoryv1.Attempt, reason string) error {
	attempt.Outcome = factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE
	attempt.Reason = reason
	t.report.act("%s: epoch %d semantic failure: %s", t.item.GetName(), attempt.GetEpoch(), reason)
	if semanticFailures(t.item) >= t.p.Config.SemanticCap {
		return t.transition(ctx, protocol.EventCapReached, factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP)
	}
	return t.transition(ctx, protocol.EventAttemptFailed, factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED)
}
