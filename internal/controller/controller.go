// Package controller is the factory's controller pass: one bounded claim
// and one bounded observation per invocation over the store, Batch and
// credentials ports (specs/002-single-worker-batch-pilot/plan.md *Passes*,
// FR-005 to FR-008, FR-018, FR-025, FR-026).
//
// Claim takes the single worker slot by compare-and-swap on PilotState,
// increments the item's epoch, reserves spend, renders the JobRequest from
// the versioned profile, prepares the per-attempt credentials, creates the
// Batch job `{item}-{epoch}` (adopting it when it already exists) and moves
// the item with protocol.EventClaimed. Observe reads the live attempt's
// job, cancels and waits at the bounds (I7), classifies the terminal state
// into Attempt.outcome, settles spend (settled ≤ reserved, I4), applies the
// attempt caps, moves the item through protocol.Next, releases the slot
// and withdraws the credentials. Every state change goes through
// internal/protocol; nothing here hand-writes a transition.
package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

// PilotStateName is the object holding the PilotState record.
const PilotStateName = "pilot/state"

// Defaults (D10 and contracts/job.md). ComputeHourlyMicros is the
// on-demand list price of e2-standard-4 in us-central1 (USD 0.134012/h),
// the profile's machine type; it is a settlement estimate, not a bill.
const (
	DefaultInfraCap            = 2
	DefaultSemanticCap         = 2
	DefaultQuotaCap            = 3
	DefaultPilotTotalMicros    = 25_000_000
	DefaultComputeHourlyMicros = 134_012
	DefaultCancelWait          = 90 * time.Second
	DefaultCancelPoll          = 5 * time.Second
	// DefaultPassTimeout bounds one pass (contracts/infrastructure.md,
	// *Invocation*: 4 min); cmd/controller bounds its context by it.
	DefaultPassTimeout = 4 * time.Minute
)

// Errors.
var (
	// ErrInvalidConfig: the Config fails Validate.
	ErrInvalidConfig = errors.New("controller: invalid config")
	// ErrInvalidDeps: a dependency is missing.
	ErrInvalidDeps = errors.New("controller: invalid dependencies")
	// ErrStuckJob: the job did not reach a terminal state within
	// Config.CancelWait after the controller cancelled it. The item stays
	// in its slot state and the slot stays held; the next pass retries.
	ErrStuckJob = errors.New("controller: job not terminal after cancel")
	// ErrCacheConfigured: the rendered request carries a CacheConfig; the
	// pilot renders no cache (I11, FR-021, constitution IV).
	ErrCacheConfigured = errors.New("controller: cache config present; the pilot renders none")
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Config is the controller's policy and release binding.
type Config struct {
	// Attempt caps (data-model.md, *Attempt outcomes and caps*).
	InfraCap, SemanticCap, QuotaCap int32
	// PilotTotalMicros bounds Σ reserved across the pilot (I4).
	PilotTotalMicros int64
	// ComputeHourlyMicros is the settlement estimate per hour of run time.
	ComputeHourlyMicros int64
	// CancelWait bounds the cancel-and-wait at a bound; CancelPoll is the
	// Get interval while waiting.
	CancelWait, CancelPoll time.Duration
	// PassTimeout is the bound on one pass. A slot whose epoch is not
	// recorded is retired only once this long has passed since it was
	// taken, so an overlapping pass never undoes a claim in progress.
	PassTimeout time.Duration
	// WorkerImage is the image path without digest; WorkerImageDigest the
	// `sha256:` digest from the release (env WORKER_IMAGE_DIGEST).
	WorkerImage, WorkerImageDigest string
	// WorkerServiceAccount is the worker SA email.
	WorkerServiceAccount string
	// Profile is the parsed job profile; ProfileBytes its exact bytes, whose
	// digest is rendered into every request.
	Profile      deploy.Profile
	ProfileBytes []byte
	// Rubric is the review rubric pinned for critic attempts.
	Rubric *factoryv1.PinnedFile
	// TargetAllowlist is the factory-owned allowlist of target repositories (must not be nil or empty).
	TargetAllowlist map[string]runner.TargetRepoPolicy
	// TargetEvidence provides ancestry and configuration evidence when admitting descendant commits.
	TargetEvidence runner.TargetRepoEvidence
	// SingleAttempt enforces single-attempt execution (K=1, no second attempt
	// on any path: a second claim for an item with an existing attempt or
	// prior rendered epoch is refused).
	SingleAttempt bool
}

// DefaultCapConfig returns policy defaults for attempt caps.
func DefaultCapConfig() Config {
	return DefaultConfig()
}

// DefaultConfig returns the policy defaults. The release binding (image,
// digest, service account, profile, rubric) has no default.
func DefaultConfig() Config {
	return Config{
		InfraCap: DefaultInfraCap, SemanticCap: DefaultSemanticCap, QuotaCap: DefaultQuotaCap,
		PilotTotalMicros:    DefaultPilotTotalMicros,
		ComputeHourlyMicros: DefaultComputeHourlyMicros,
		CancelWait:          DefaultCancelWait,
		CancelPoll:          DefaultCancelPoll,
		PassTimeout:         DefaultPassTimeout,
	}
}

// Validate reports the first thing wrong with the config.
func (c Config) Validate() error {
	switch {
	case c.InfraCap < 1 || c.SemanticCap < 1 || c.QuotaCap < 1:
		return fmt.Errorf("%w: caps must be at least 1", ErrInvalidConfig)
	case c.PilotTotalMicros <= 0 || c.ComputeHourlyMicros < 0:
		return fmt.Errorf("%w: pilot total %d, compute hourly %d", ErrInvalidConfig, c.PilotTotalMicros, c.ComputeHourlyMicros)
	case c.CancelWait <= 0 || c.CancelPoll <= 0 || c.PassTimeout <= 0:
		return fmt.Errorf("%w: cancel wait %s poll %s pass timeout %s", ErrInvalidConfig, c.CancelWait, c.CancelPoll, c.PassTimeout)
	case c.WorkerImage == "" || !digestPattern.MatchString(c.WorkerImageDigest):
		return fmt.Errorf("%w: worker image %q digest %q", ErrInvalidConfig, c.WorkerImage, c.WorkerImageDigest)
	case c.WorkerServiceAccount == "":
		return fmt.Errorf("%w: WorkerServiceAccount is empty", ErrInvalidConfig)
	case len(c.ProfileBytes) == 0:
		return fmt.Errorf("%w: ProfileBytes is empty", ErrInvalidConfig)
	case c.Rubric.GetPath() == "" || c.Rubric.GetSha256() == "":
		return fmt.Errorf("%w: Rubric is not pinned", ErrInvalidConfig)
	}
	if _, err := deploy.ParseProfile(c.ProfileBytes); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	return nil
}

// ProfileDigest is the digest rendered into every request.
func (c Config) ProfileDigest() string { return deploy.Digest(c.ProfileBytes) }

// Clock is the controller's view of time; Sleep is how cancel-and-wait
// waits, so tests advance a fake instead of waiting.
type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

// RealClock is the wall clock.
type RealClock struct{}

// Now implements Clock.
func (RealClock) Now() time.Time { return time.Now() }

// Sleep implements Clock.
func (RealClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// UsageReader reads what the model provider charged an attempt's child
// key, in micro-USD, by the key's revocation ID (credentials.json
// `model_key_id`). internal/gcp.ModelKeys implements it over OpenRouter
// (KeyUsage). Settlement reads it before the credentials are withdrawn,
// because the key is revoked then.
type UsageReader interface {
	KeyUsage(ctx context.Context, id string) (micros int64, err error)
}

// Controller holds the ports. State is the state bucket, Artifacts the
// artifacts bucket (the worker's manifest is read from it). Usage is the
// settlement source of model spend; nil means model usage is unknown, and
// every model-backed attempt then settles at its full model credit
// (reason `model-usage-unknown`).
type Controller struct {
	State     store.Store
	Artifacts store.Store
	Jobs      batch.Jobs
	Preparer  *credentials.Preparer
	Usage     UsageReader
	Clock     Clock
	Config    Config
}

func (c *Controller) validate() error {
	switch {
	case c.State == nil || c.Artifacts == nil:
		return fmt.Errorf("%w: State and Artifacts are required", ErrInvalidDeps)
	case c.Jobs == nil:
		return fmt.Errorf("%w: Jobs is nil", ErrInvalidDeps)
	case c.Preparer == nil:
		return fmt.Errorf("%w: Preparer is nil", ErrInvalidDeps)
	case c.Clock == nil:
		return fmt.Errorf("%w: Clock is nil", ErrInvalidDeps)
	}
	return c.Config.Validate()
}

// Release is what the --print-release dry pass prints (P04).
type Release struct {
	WorkerDigest  string
	ProfileDigest string
}

// PrintRelease returns the worker and profile digests the controller would
// render, from the environment the runtime root sets
// (contracts/infrastructure.md, layer 10). A missing or malformed digest is
// an error: the dry pass must fail rather than print a placeholder.
func PrintRelease(getenv func(credentials.Key) string) (Release, error) {
	r := Release{WorkerDigest: getenv(credentials.KeyWorkerImageDigest), ProfileDigest: getenv(credentials.KeyProfileDigest)}
	for name, v := range map[string]string{"WORKER_IMAGE_DIGEST": r.WorkerDigest, "PROFILE_DIGEST": r.ProfileDigest} {
		if !digestPattern.MatchString(v) {
			return Release{}, fmt.Errorf("%w: %s %q is not a sha256 digest", ErrInvalidConfig, name, v)
		}
	}
	return r, nil
}

// String renders the release as the dry pass prints it.
func (r Release) String() string {
	return fmt.Sprintf("worker=%s profile=%s", r.WorkerDigest, r.ProfileDigest)
}

// Durable record access.

func (c *Controller) readItem(ctx context.Context, name string) (*factoryv1.Item, int64, error) {
	data, gen, err := c.State.Get(ctx, name)
	if err != nil {
		return nil, 0, fmt.Errorf("controller: read %s: %w", name, err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		return nil, 0, fmt.Errorf("controller: decode %s: %w", name, err)
	}
	return item, gen, nil
}

// writeItem is the item CAS. update_time is stamped here so every
// transition carries the pass's time.
func (c *Controller) writeItem(ctx context.Context, item *factoryv1.Item, gen int64) error {
	item.UpdateTime = timestamppb.New(c.Clock.Now())
	data, err := proto.Marshal(item)
	if err != nil {
		return fmt.Errorf("controller: marshal item: %w", err)
	}
	if _, err := c.State.Put(ctx, item.GetName(), data, gen); err != nil {
		return fmt.Errorf("controller: write %s: %w", item.GetName(), err)
	}
	return nil
}

func (c *Controller) readPilot(ctx context.Context) (*factoryv1.PilotState, int64, error) {
	state := &factoryv1.PilotState{}
	data, gen, err := c.State.Get(ctx, PilotStateName)
	if errors.Is(err, store.ErrNotFound) {
		return state, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("controller: read pilot state: %w", err)
	}
	if err := proto.Unmarshal(data, state); err != nil {
		return nil, 0, fmt.Errorf("controller: decode pilot state: %w", err)
	}
	return state, gen, nil
}

// errPilotContended: every CAS attempt on a record saw its generation move.
var errPilotContended = errors.New("controller: pilot state changed under every CAS attempt")

// casPilot applies mutate to a fresh read of PilotState and writes it
// conditioned on that read, up to attempts times. mutate returning an
// error aborts without writing (the error is returned as is). When every
// attempt lost, the returned error wraps both errPilotContended and the
// last store.ErrPreconditionFailed.
func (c *Controller) casPilotAttempt(ctx context.Context, gen int64, state *factoryv1.PilotState, mutate func(*factoryv1.PilotState) error) (bool, error) {
	if err := mutate(state); err != nil {
		return false, err
	}
	data, err := proto.Marshal(state)
	if err != nil {
		return false, fmt.Errorf("controller: marshal pilot state: %w", err)
	}
	_, err = c.State.Put(ctx, PilotStateName, data, gen)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, store.ErrPreconditionFailed) {
		return false, fmt.Errorf("controller: write pilot state: %w", err)
	}
	return false, err
}

func (c *Controller) casPilot(ctx context.Context, attempts int, mutate func(*factoryv1.PilotState) error) error {
	var lost error
	for range attempts {
		state, gen, err := c.readPilot(ctx)
		if err != nil {
			return err
		}
		ok, err := c.casPilotAttempt(ctx, gen, state, mutate)
		if ok {
			return nil
		}
		if !errors.Is(err, store.ErrPreconditionFailed) {
			return err
		}
		lost = err
	}
	return fmt.Errorf("%w: %w", errPilotContended, lost)
}

// releaseAttempts bounds how often a release re-reads PilotState after
// another writer (the publisher's lease) moved it.
const releaseAttempts = 5

// releaseSlot frees the slot when it is held by (item, epoch), adds the
// settlement and, when the attempt was never recorded, subtracts its
// reservation. It is idempotent: a slot already free is left alone.
func (c *Controller) releaseSlot(ctx context.Context, item string, epoch, settledMicros, unreserveMicros int64) error {
	return c.casPilot(ctx, releaseAttempts, func(s *factoryv1.PilotState) error {
		if s.GetSlot().GetItem() != item || s.GetSlot().GetEpoch() != epoch {
			return errSlotNotHeld
		}
		s.Slot = nil
		s.SettledMicros += settledMicros
		s.ReservedMicros -= unreserveMicros
		return nil
	})
}

// errSlotNotHeld: the slot is not held by the attempt being released. The
// callers treat it as already released.
var errSlotNotHeld = errors.New("controller: slot not held by this attempt")

func liveAttempt(item *factoryv1.Item) *factoryv1.Attempt {
	attempts := item.GetAttempts()
	if len(attempts) == 0 {
		return nil
	}
	last := attempts[len(attempts)-1]
	if last.GetOutcome() != factoryv1.Attempt_OUTCOME_UNSPECIFIED {
		return nil
	}
	return last
}

// CleanedName is the state-bucket marker `attempts/{item}/{epoch}/cleaned`,
// written once the attempt's credentials were withdrawn (Should-fix 3). A
// terminal attempt without it is swept by the next claim pass.
func CleanedName(item string, epoch int64) string {
	return credentials.AttemptPrefix(credentials.ItemID(item), epoch) + "cleaned"
}

// cleanup withdraws the attempt's credentials and records that it did.
// Both steps are idempotent, so a retry after a crash between them is
// harmless.
func (c *Controller) cleanup(ctx context.Context, item string, epoch int64) error {
	if err := c.Preparer.Cleanup(ctx, item, epoch); err != nil {
		return err
	}
	_, err := c.State.Put(ctx, CleanedName(item, epoch), []byte{}, 0)
	if err != nil && !errors.Is(err, store.ErrPreconditionFailed) {
		return fmt.Errorf("controller: mark %s cleaned: %w", CleanedName(item, epoch), err)
	}
	return nil
}

func (c *Controller) sweepAttemptCleanup(ctx context.Context, itemName string, a *factoryv1.Attempt) error {
	if a.GetOutcome() == factoryv1.Attempt_OUTCOME_UNSPECIFIED {
		return nil
	}
	cleanedKey := CleanedName(itemName, a.GetEpoch())
	_, _, err := c.State.Get(ctx, cleanedKey)
	if err == nil {
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("controller: read %s: %w", cleanedKey, err)
	}
	return c.cleanup(ctx, itemName, a.GetEpoch())
}

// sweepCleanup makes credential withdrawal a reconciled step: every
// terminal (recorded outcome) attempt without its cleaned marker, whose
// earlier Cleanup failed or never ran after the slot was released, is
// cleaned now. The first failure is returned and stops the pass, so no new
// credentials are minted while an old key may still be live.
func (c *Controller) sweepCleanup(ctx context.Context, items []itemRecord) error {
	for _, r := range items {
		for _, a := range r.item.GetAttempts() {
			if err := c.sweepAttemptCleanup(ctx, r.item.GetName(), a); err != nil {
				return err
			}
		}
	}
	return nil
}

// Pass is one controller pass over the active item: Observe it, then
// Claim, except that a pass whose Observe settled an attempt ends there
// and claims nothing (round-4 review, S2). The publisher's pass, offset
// from the controller's on the schedule (contracts/infrastructure.md,
// layer 10), then acts on the settled item before the next claim: a work
// attempt that failed while its pull request was closed returns the item
// to ADMITTED, and without the pause the same pass would claim it again,
// paying for an attempt the publisher would park PR_CLOSED, until the
// caps. The cost is one tick of latency before a retry. An empty active
// item is not observed.
func (c *Controller) Pass(ctx context.Context, active string) (*Observation, *Claim, error) {
	if active != "" {
		obs, err := c.Observe(ctx, active)
		if err != nil || obs != nil {
			return obs, nil, err
		}
	}
	claim, err := c.Claim(ctx)
	return nil, claim, err
}

// Validate checks controller configuration and dependencies without starting work.
func (c *Controller) Validate() error { return c.validate() }
