package batch_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const testImage = "us-central1-docker.pkg.dev/p/r/worker@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// validSpec is a spec every adapter accepts; the test varies the ID.
func validSpec(item string, epoch int64) batch.JobSpec {
	return batch.JobSpec{
		JobID:          fmt.Sprintf("%s-%d", item, epoch),
		Item:           item,
		Epoch:          epoch,
		Kind:           factoryv1.Attempt_KIND_WORK,
		MachineType:    "e2-standard-4",
		BootDiskGB:     50,
		RunBound:       time.Hour,
		Image:          testImage,
		Network:        "software-factory-workers",
		Subnet:         "software-factory-workers-us-central1",
		ServiceAccount: "worker@example.iam.gserviceaccount.com",
		Env: map[string]string{
			batch.EnvRequestURL:     "https://signed.example/request",
			batch.EnvRequestSHA256:  "abc",
			batch.EnvCredentialsURL: "https://signed.example/credentials",
		},
	}
}

// RunContractTests is the executable contract of the Jobs port. newJobs
// returns a fresh, empty implementation; settle is how the test makes a
// live job terminal (the fake scripts it; a real adapter cancels and
// waits). It is exported through the external test package so an adapter
// in another package can reuse it with `go test`'s -run on this one.
func RunContractTests(t *testing.T, newJobs func(t *testing.T) batch.Jobs, settle func(ctx context.Context, jobs batch.Jobs, id string)) {
	t.Helper()
	ctx := context.Background()

	t.Run("create is idempotent by ID", func(t *testing.T) {
		// Arrange
		jobs := newJobs(t)
		spec := validSpec("item-a", 1)
		// Act
		first, err1 := jobs.Create(ctx, spec)
		second, err2 := jobs.Create(ctx, spec)
		// Assert
		if err1 != nil || err2 != nil {
			t.Fatalf("create: %v, %v", err1, err2)
		}
		if first.Existed || !second.Existed || first.JobID != second.JobID || first.Name != second.Name {
			t.Fatalf("second create returned %+v, want the existing %+v marked Existed", second, first)
		}
		st, err := jobs.Get(ctx, spec.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if st.State.Terminal() || st.CreateTime.IsZero() {
			t.Fatalf("new job status %+v, want live with a create time", st)
		}
		if st.RequestSHA256 != spec.Env[batch.EnvRequestSHA256] {
			t.Fatalf("request digest %q, want the spec's %q", st.RequestSHA256, spec.Env[batch.EnvRequestSHA256])
		}
		settle(ctx, jobs, spec.JobID)
	})

	t.Run("labels prove item and epoch", func(t *testing.T) {
		// Arrange
		jobs := newJobs(t)
		spec := validSpec("item-b", 7)
		// Act
		if _, err := jobs.Create(ctx, spec); err != nil {
			t.Fatal(err)
		}
		st, err := jobs.Get(ctx, spec.JobID)
		// Assert
		if err != nil {
			t.Fatal(err)
		}
		if st.Labels[batch.LabelItem] != "item-b" || st.Labels[batch.LabelEpoch] != "7" || st.Labels[batch.LabelKind] != "work" {
			t.Fatalf("labels %v (A6)", st.Labels)
		}
		settle(ctx, jobs, spec.JobID)
	})

	t.Run("invalid spec is refused before submission", func(t *testing.T) {
		// Arrange
		jobs := newJobs(t)
		spec := validSpec("item-c", 1)
		spec.MaxRetryCount = 1
		// Act
		_, err := jobs.Create(ctx, spec)
		// Assert
		if !errors.Is(err, batch.ErrInvalidSpec) {
			t.Fatalf("err = %v, want ErrInvalidSpec", err)
		}
		if _, err := jobs.Get(ctx, spec.JobID); !errors.Is(err, batch.ErrNotFound) {
			t.Fatalf("job exists after a refused create: %v", err)
		}
	})

	t.Run("absent job", func(t *testing.T) {
		// Arrange
		jobs := newJobs(t)
		// Act / Assert
		if _, err := jobs.Get(ctx, "nope-1"); !errors.Is(err, batch.ErrNotFound) {
			t.Fatalf("get: %v", err)
		}
		if err := jobs.Cancel(ctx, "nope-1"); !errors.Is(err, batch.ErrNotFound) {
			t.Fatalf("cancel: %v", err)
		}
		if err := jobs.Delete(ctx, "nope-1"); !errors.Is(err, batch.ErrNotFound) {
			t.Fatalf("delete: %v", err)
		}
	})

	t.Run("delete only when terminal", func(t *testing.T) {
		// Arrange
		jobs := newJobs(t)
		spec := validSpec("item-d", 1)
		if _, err := jobs.Create(ctx, spec); err != nil {
			t.Fatal(err)
		}
		// Act
		live := jobs.Delete(ctx, spec.JobID)
		settle(ctx, jobs, spec.JobID)
		done := jobs.Delete(ctx, spec.JobID)
		_, after := jobs.Get(ctx, spec.JobID)
		// Assert
		if !errors.Is(live, batch.ErrNotTerminal) {
			t.Fatalf("delete of a live job: %v, want ErrNotTerminal", live)
		}
		if done != nil {
			t.Fatalf("delete of a terminal job: %v", done)
		}
		if after != nil && !errors.Is(after, batch.ErrNotFound) {
			t.Fatalf("get after delete: %v", after)
		}
	})

	t.Run("cancel reaches a terminal state", func(t *testing.T) {
		// Arrange
		jobs := newJobs(t)
		spec := validSpec("item-e", 1)
		if _, err := jobs.Create(ctx, spec); err != nil {
			t.Fatal(err)
		}
		// Act
		if err := jobs.Cancel(ctx, spec.JobID); err != nil {
			t.Fatal(err)
		}
		st := waitTerminal(t, ctx, jobs, spec.JobID)
		again := jobs.Cancel(ctx, spec.JobID)
		// Assert
		if st.State != batch.StateCancelled || st.EndTime.IsZero() {
			t.Fatalf("after cancel: %+v, want cancelled with an end time", st)
		}
		if again != nil {
			t.Fatalf("cancel of a terminal job: %v, want no-op", again)
		}
		settle(ctx, jobs, spec.JobID)
	})
}

func waitTerminal(t *testing.T, ctx context.Context, jobs batch.Jobs, id string) batch.JobStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		st, err := jobs.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if st.State.Terminal() {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s still %s after 5 minutes", id, st.State)
		}
		time.Sleep(pollInterval(jobs))
	}
}

// pollInterval is zero for the fake (it settles on the next Get) and a few
// seconds for a real adapter.
func pollInterval(jobs batch.Jobs) time.Duration {
	if _, ok := jobs.(*batch.Fake); ok {
		return 0
	}
	return 5 * time.Second
}

func TestFakeContract(t *testing.T) {
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	RunContractTests(t,
		func(*testing.T) batch.Jobs { return batch.NewFake(func() time.Time { return now }) },
		func(_ context.Context, jobs batch.Jobs, id string) {
			f := jobs.(*batch.Fake)
			if st, _ := f.Get(context.Background(), id); !st.State.Terminal() {
				f.SetState(id, batch.StateSucceeded, "scripted")
			}
		})
}
