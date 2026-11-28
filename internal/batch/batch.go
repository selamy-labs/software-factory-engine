// Package batch is the Cloud Batch port of the controller: create, observe,
// cancel and delete one job per attempt.
//
// The port is the executable form of specs/002-single-worker-batch-pilot/
// contracts/job.md (*Retries*, *Observation*) and FR-008/FR-025. Create is
// idempotent by JobID, mirroring Batch's deterministic job-ID semantics: a
// second Create of the same ID returns the existing job, and a Create that
// timed out after the job was created is resolved by Get, never by a second
// submission. Two implementations exist: Fake (in-memory, every unit test)
// and GCP (the adapter over cloud.google.com/go/batch/apiv1). Both pass
// RunContractTests.
package batch

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Errors of the port. Every adapter maps its transport's failures onto
// exactly these so the controller classifies outcomes without knowing the
// transport.
var (
	// ErrNotFound: no job has the ID.
	ErrNotFound = errors.New("batch: job not found")
	// ErrQuota: creation was denied by quota or resource exhaustion; the
	// controller records Attempt.OUTCOME_QUOTA (F09).
	ErrQuota = errors.New("batch: quota denied")
	// ErrNotTerminal: Delete was asked for a job that is still live.
	ErrNotTerminal = errors.New("batch: job is not terminal")
	// ErrInvalidSpec: the JobSpec violates the contract (a retry count other
	// than zero, a missing label, an image not pinned by digest).
	ErrInvalidSpec = errors.New("batch: invalid job spec")
	// ErrUnknownOutcome: the call did not learn its outcome (a timeout or an
	// unavailable transport). After Create the
	// caller resolves it with Get (contracts/job.md, *Retries*).
	ErrUnknownOutcome = errors.New("batch: outcome unknown")
)

// Label keys every job carries (I6, A6).
const (
	LabelItem  = "item"
	LabelEpoch = "epoch"
	LabelKind  = "kind"
)

// Env variable names the job hands to the launcher (contracts/job.md,
// *Rendering*).
const (
	EnvRequestURL     = "FACTORY_REQUEST_URL"
	EnvRequestSHA256  = "FACTORY_REQUEST_SHA256"
	EnvCredentialsURL = "FACTORY_CREDENTIALS_URL"
	EnvTargetPolicy   = "FACTORY_TARGET_POLICY"
)

// State is the observed state of a job.
type State int

// States, in lifecycle order. Succeeded, Failed and Cancelled are terminal;
// Deleting is what Batch reports for a job being removed after it ended.
const (
	StateUnspecified State = iota
	StateQueued
	StateRunning
	StateSucceeded
	StateFailed
	StateCancelling
	StateCancelled
	StateDeleting
)

var stateNames = [...]string{
	"unspecified", "queued", "running", "succeeded", "failed", "cancelling", "cancelled", "deleting",
}

// String names the state.
func (s State) String() string {
	if s < 0 || int(s) >= len(stateNames) {
		return fmt.Sprintf("state(%d)", int(s))
	}
	return stateNames[s]
}

// Terminal reports whether no further transition is possible.
func (s State) Terminal() bool {
	switch s {
	case StateSucceeded, StateFailed, StateCancelled, StateDeleting:
		return true
	}
	return false
}

// JobSpec is everything the controller renders into a Batch job. It carries
// references only (an image digest, signed URLs in Env); never a secret.
type JobSpec struct {
	// JobID is `{item}-{epoch}` (FR-005).
	JobID string
	// Item is the item ID (not the resource name); Epoch the attempt's
	// fencing epoch; Kind the attempt kind. They become the job labels.
	Item  string
	Epoch int64
	Kind  factoryv1.Attempt_Kind
	// MachineType and BootDiskGB come from the versioned profile.
	MachineType string
	BootDiskGB  int
	// RunBound becomes `maxRunDuration`.
	RunBound time.Duration
	// MaxRetryCount is always 0: the controller is the only retry owner.
	MaxRetryCount int
	// Image is the worker image reference pinned by digest,
	// `<registry>/<repo>@sha256:<hex>`.
	Image string
	// Network and Subnet are the worker VPC and subnet names.
	Network, Subnet string
	// ServiceAccount is the worker service account email.
	ServiceAccount string
	// Env carries the signed URLs, request digest and selected target policy.
	Env map[string]string
}

var imageDigestPattern = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// specChecks are the contract's refusals, in order.
var specChecks = []struct {
	bad func(JobSpec) bool
	msg string
}{
	{func(s JobSpec) bool { return s.JobID == "" }, "JobID is empty"},
	{func(s JobSpec) bool { return s.Item == "" || s.Epoch <= 0 }, "item and a positive epoch are required"},
	{func(s JobSpec) bool { return s.Kind == factoryv1.Attempt_KIND_UNSPECIFIED }, "kind unspecified"},
	{func(s JobSpec) bool { return s.MaxRetryCount != 0 }, "max_retry_count must be 0; the controller owns retries"},
	{func(s JobSpec) bool { return !imageDigestPattern.MatchString(s.Image) }, "image is not pinned by digest"},
	{func(s JobSpec) bool { return s.RunBound <= 0 }, "run bound must be positive"},
	{func(s JobSpec) bool { return s.MachineType == "" || s.BootDiskGB <= 0 }, "machine type and a positive boot disk are required"},
	{func(s JobSpec) bool { return s.Env[EnvRequestURL] == "" }, EnvRequestURL + " is empty"},
	{func(s JobSpec) bool { return s.Env[EnvRequestSHA256] == "" }, EnvRequestSHA256 + " is empty"},
	{func(s JobSpec) bool { return s.Env[EnvCredentialsURL] == "" }, EnvCredentialsURL + " is empty"},
}

// Validate reports the first contract violation in the spec.
func (s JobSpec) Validate() error {
	for _, check := range specChecks {
		if check.bad(s) {
			return fmt.Errorf("%w: %s", ErrInvalidSpec, check.msg)
		}
	}
	return nil
}

// Labels returns the labels the job must carry (I6).
func (s JobSpec) Labels() map[string]string {
	return map[string]string{
		LabelItem:  s.Item,
		LabelEpoch: fmt.Sprint(s.Epoch),
		LabelKind:  kindLabel(s.Kind),
	}
}

func kindLabel(k factoryv1.Attempt_Kind) string {
	switch k {
	case factoryv1.Attempt_KIND_WORK:
		return "work"
	case factoryv1.Attempt_KIND_REVIEW:
		return "review"
	}
	return "unspecified"
}

// JobRef identifies a created or adopted job.
type JobRef struct {
	// JobID is the deterministic ID the caller chose.
	JobID string
	// Name is the adapter's full resource name (for GCP,
	// `projects/{p}/locations/{r}/jobs/{id}`).
	Name string
	// Existed is true when Create submitted nothing because a job with the
	// ID already existed (in any state, a deleting one included). The
	// caller decides by Get whether that job is one it may adopt.
	Existed bool
}

// JobStatus is one observation of a job.
type JobStatus struct {
	JobID  string
	State  State
	Labels map[string]string
	// CreateTime is when the job was created; StartTime when its task
	// started running (zero until then); EndTime when it reached a terminal
	// state (zero until then).
	CreateTime, StartTime, EndTime time.Time
	// Reason is the adapter's free-form description of the terminal state.
	Reason string
	// RequestSHA256 is the job's FACTORY_REQUEST_SHA256, so a caller can
	// tell its own submission from another job under the same ID.
	RequestSHA256 string
}

// Jobs is the Cloud Batch port.
type Jobs interface {
	// Create submits the job. It is idempotent by spec.JobID: when a job
	// with that ID exists the existing job's ref is returned with Existed
	// set and nothing is submitted. ErrQuota when creation is denied by quota;
	// ErrUnknownOutcome when the outcome is unknown (resolve with Get).
	Create(ctx context.Context, spec JobSpec) (JobRef, error)
	// Get observes the job, or ErrNotFound.
	Get(ctx context.Context, jobID string) (JobStatus, error)
	// Cancel asks for cancellation; the job reaches a terminal state later
	// and the caller polls Get. Cancelling a terminal job is a no-op.
	// ErrNotFound when absent.
	Cancel(ctx context.Context, jobID string) error
	// Delete removes a terminal job. ErrNotTerminal while live; ErrNotFound
	// when absent.
	Delete(ctx context.Context, jobID string) error
}
