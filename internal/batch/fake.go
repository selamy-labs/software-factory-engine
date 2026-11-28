package batch

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Fake is the in-memory Jobs. Jobs start Queued; the test moves them with
// SetState, so every controller path (slow queue, run past the bound,
// crash, quota) is a scripted scenario rather than a timing accident. It is
// safe for concurrent use.
type Fake struct {
	mu   sync.Mutex
	now  func() time.Time
	jobs map[string]*fakeJob

	// CreateErr, when set, is returned by Create before anything is
	// created (ErrQuota scripts F09).
	CreateErr error
	// CreateTimesOut, when true, makes Create create the job and then
	// return ErrUnknownOutcome, the ambiguous outcome of F06.
	CreateTimesOut bool
	// CancelSettles, when true, moves a cancelled job to Cancelled on the
	// next Get; when false it stays Cancelling until SetState (F07's frozen
	// worker). NewFake sets it to true.
	CancelSettles bool
	// GetErr, CancelErr and DeleteErr, when set, are returned by every
	// Get, Cancel and Delete respectively.
	GetErr, CancelErr, DeleteErr error
}

type fakeJob struct {
	spec   JobSpec
	status JobStatus
}

// NewFake returns an empty Fake whose timestamps come from now.
func NewFake(now func() time.Time) *Fake {
	return &Fake{now: now, jobs: map[string]*fakeJob{}, CancelSettles: true}
}

// Create implements Jobs.
func (f *Fake) Create(_ context.Context, spec JobSpec) (JobRef, error) {
	if err := spec.Validate(); err != nil {
		return JobRef{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if j, ok := f.jobs[spec.JobID]; ok {
		existing := ref(j.spec.JobID)
		existing.Existed = true
		return existing, nil
	}
	if f.CreateErr != nil {
		return JobRef{}, f.CreateErr
	}
	f.jobs[spec.JobID] = &fakeJob{
		spec: spec,
		status: JobStatus{
			JobID:      spec.JobID,
			State:      StateQueued,
			Labels:     spec.Labels(),
			CreateTime: f.now(),
			// The fake keeps the request digest on the status as GCP reads
			// it back from the job's environment.
			RequestSHA256: spec.Env[EnvRequestSHA256],
		},
	}
	if f.CreateTimesOut {
		return JobRef{}, fmt.Errorf("%w: %s", ErrUnknownOutcome, spec.JobID)
	}
	return ref(spec.JobID), nil
}

func ref(id string) JobRef { return JobRef{JobID: id, Name: "fake/jobs/" + id} }

// Get implements Jobs.
func (f *Fake) Get(_ context.Context, jobID string) (JobStatus, error) {
	if f.GetErr != nil {
		return JobStatus{}, f.GetErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[jobID]
	if !ok {
		return JobStatus{}, fmt.Errorf("%w: %s", ErrNotFound, jobID)
	}
	if j.status.State == StateCancelling && f.CancelSettles {
		f.transition(j, StateCancelled, "cancelled")
	}
	return copyStatus(j.status), nil
}

// Cancel implements Jobs.
func (f *Fake) Cancel(_ context.Context, jobID string) error {
	if f.CancelErr != nil {
		return f.CancelErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[jobID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, jobID)
	}
	if !j.status.State.Terminal() {
		j.status.State = StateCancelling
	}
	return nil
}

// Delete implements Jobs.
func (f *Fake) Delete(_ context.Context, jobID string) error {
	if f.DeleteErr != nil {
		return f.DeleteErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[jobID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, jobID)
	}
	if !j.status.State.Terminal() {
		return fmt.Errorf("%w: %s is %s", ErrNotTerminal, jobID, j.status.State)
	}
	delete(f.jobs, jobID)
	return nil
}

// SetState scripts a transition. Running stamps StartTime; a terminal state
// stamps EndTime and the reason. It panics on an unknown job: a test that
// scripts a job it never created is wrong, not a scenario.
func (f *Fake) SetState(jobID string, state State, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[jobID]
	if !ok {
		panic("batch.Fake: SetState on unknown job " + jobID)
	}
	f.transition(j, state, reason)
}

func (f *Fake) transition(j *fakeJob, state State, reason string) {
	now := f.now()
	if state == StateRunning && j.status.StartTime.IsZero() {
		j.status.StartTime = now
	}
	if state.Terminal() {
		j.status.EndTime = now
		j.status.Reason = reason
	}
	j.status.State = state
}

// Spec returns the spec a job was created with, for assertions on labels
// and env (A6). ok is false when the job is absent.
func (f *Fake) Spec(jobID string) (JobSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[jobID]
	if !ok {
		return JobSpec{}, false
	}
	return j.spec, true
}

// Live returns the IDs of every non-terminal job, sorted (A5).
func (f *Fake) Live() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id, j := range f.jobs {
		if !j.status.State.Terminal() {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// All returns the IDs of every job the fake holds, sorted.
func (f *Fake) All() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]string, 0, len(f.jobs))
	for id := range f.jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func copyStatus(s JobStatus) JobStatus {
	labels := make(map[string]string, len(s.Labels))
	for k, v := range s.Labels {
		labels[k] = v
	}
	s.Labels = labels
	return s
}
