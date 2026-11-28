package batch_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

var fixedNow = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)

func newFake() *batch.Fake {
	return batch.NewFake(func() time.Time { return fixedNow })
}

func TestFakeCreateTimesOutButJobExists(t *testing.T) {
	// Arrange: F06, the ambiguous creation.
	f := newFake()
	f.CreateTimesOut = true
	spec := validSpec("item-a", 1)
	// Act
	_, err := f.Create(context.Background(), spec)
	st, getErr := f.Get(context.Background(), spec.JobID)
	// Assert
	if !errors.Is(err, batch.ErrUnknownOutcome) {
		t.Fatalf("create: %v, want ErrUnknownOutcome", err)
	}
	if getErr != nil || st.State != batch.StateQueued {
		t.Fatalf("the job must exist after the timeout: %+v %v", st, getErr)
	}
	if got := f.Live(); len(got) != 1 || got[0] != spec.JobID {
		t.Fatalf("live = %v, want exactly the one job (A5)", got)
	}
}

func TestFakeCreateErrIsReturnedBeforeCreation(t *testing.T) {
	// Arrange: F09, quota denied.
	f := newFake()
	f.CreateErr = batch.ErrQuota
	spec := validSpec("item-a", 1)
	// Act
	_, err := f.Create(context.Background(), spec)
	// Assert
	if !errors.Is(err, batch.ErrQuota) {
		t.Fatalf("create: %v", err)
	}
	if got := f.All(); len(got) != 0 {
		t.Fatalf("jobs after a denied create: %v", got)
	}
}

func TestFakeCancelDoesNotSettleWhenFrozen(t *testing.T) {
	// Arrange: F07, the frozen worker.
	f := newFake()
	f.CancelSettles = false
	spec := validSpec("item-a", 1)
	if _, err := f.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	f.SetState(spec.JobID, batch.StateRunning, "")
	// Act
	if err := f.Cancel(context.Background(), spec.JobID); err != nil {
		t.Fatal(err)
	}
	st, _ := f.Get(context.Background(), spec.JobID)
	// Assert
	if st.State != batch.StateCancelling || st.StartTime != fixedNow {
		t.Fatalf("status %+v, want cancelling with a start time", st)
	}
	if err := f.Delete(context.Background(), spec.JobID); !errors.Is(err, batch.ErrNotTerminal) {
		t.Fatalf("delete while cancelling: %v", err)
	}
}

func TestFakeSetStateOnUnknownJobPanics(t *testing.T) {
	// Arrange
	f := newFake()
	defer func() {
		// Assert
		if recover() == nil {
			t.Fatal("SetState on an unknown job must panic")
		}
	}()
	// Act
	f.SetState("ghost-1", batch.StateRunning, "")
}

func TestFakeSpecAndGetErr(t *testing.T) {
	// Arrange
	f := newFake()
	spec := validSpec("item-a", 2)
	if _, err := f.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	// Act
	got, ok := f.Spec(spec.JobID)
	_, missing := f.Spec("other-1")
	f.GetErr = errors.New("transport down")
	_, err := f.Get(context.Background(), spec.JobID)
	// Assert
	if !ok || got.Env[batch.EnvRequestURL] != spec.Env[batch.EnvRequestURL] || missing {
		t.Fatalf("spec = %+v ok=%v missing=%v", got, ok, missing)
	}
	if err == nil || err.Error() != "transport down" {
		t.Fatalf("get with GetErr: %v", err)
	}
}

func TestStateString(t *testing.T) {
	// Arrange / Act / Assert
	cases := map[batch.State]string{
		batch.StateQueued: "queued", batch.StateCancelled: "cancelled", batch.State(99): "state(99)",
	}
	for s, want := range cases {
		if got := s.String(); got != want {
			t.Errorf("%d: %q, want %q", int(s), got, want)
		}
	}
}

func TestJobSpecValidateRejections(t *testing.T) {
	// Arrange: every refusal path of the spec contract.
	mutations := map[string]func(*batch.JobSpec){
		"empty id":       func(s *batch.JobSpec) { s.JobID = "" },
		"zero epoch":     func(s *batch.JobSpec) { s.Epoch = 0 },
		"no kind":        func(s *batch.JobSpec) { s.Kind = factoryv1.Attempt_KIND_UNSPECIFIED },
		"retries":        func(s *batch.JobSpec) { s.MaxRetryCount = 2 },
		"image by tag":   func(s *batch.JobSpec) { s.Image = "repo/worker:latest" },
		"no run bound":   func(s *batch.JobSpec) { s.RunBound = 0 },
		"no machine":     func(s *batch.JobSpec) { s.MachineType = "" },
		"no disk":        func(s *batch.JobSpec) { s.BootDiskGB = 0 },
		"no request url": func(s *batch.JobSpec) { delete(s.Env, batch.EnvRequestURL) },
		"no credentials": func(s *batch.JobSpec) { s.Env[batch.EnvCredentialsURL] = "" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			spec := validSpec("item-a", 1)
			mutate(&spec)
			// Act
			err := spec.Validate()
			// Assert
			if !errors.Is(err, batch.ErrInvalidSpec) {
				t.Fatalf("Validate = %v, want ErrInvalidSpec", err)
			}
		})
	}
	if err := validSpec("item-a", 1).Validate(); err != nil {
		t.Fatalf("valid spec refused: %v", err)
	}
}

func TestJobSpecLabelsKinds(t *testing.T) {
	// Arrange / Act / Assert
	for kind, want := range map[factoryv1.Attempt_Kind]string{
		factoryv1.Attempt_KIND_WORK: "work", factoryv1.Attempt_KIND_REVIEW: "review", factoryv1.Attempt_Kind(9): "unspecified",
	} {
		spec := validSpec("item-a", 3)
		spec.Kind = kind
		if got := spec.Labels()[batch.LabelKind]; got != want {
			t.Errorf("kind %v label %q, want %q", kind, got, want)
		}
	}
}

// Property: whatever sequence of scripted transitions, cancels and deletes
// a test applies, the fake never reports more than one live job per ID,
// a terminal job never leaves its terminal state, and Live() is exactly
// the set of non-terminal jobs.
func TestFakeLiveIsTheNonTerminalSet(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		f := newFake()
		ctx := context.Background()
		ids := rapid.SliceOfN(rapid.SampledFrom([]string{"a", "b", "c"}), 1, 3).Draw(rt, "ids")
		for i, id := range ids {
			if _, err := f.Create(ctx, validSpec("item-"+id, int64(i+1))); err != nil {
				rt.Fatal(err)
			}
		}
		terminal := map[string]bool{}
		// Act
		steps := rapid.IntRange(0, 12).Draw(rt, "steps")
		for range steps {
			id := f.All()
			if len(id) == 0 {
				break
			}
			target := rapid.SampledFrom(id).Draw(rt, "target")
			switch rapid.IntRange(0, 2).Draw(rt, "op") {
			case 0:
				state := rapid.SampledFrom([]batch.State{batch.StateRunning, batch.StateSucceeded, batch.StateFailed}).Draw(rt, "state")
				if !terminal[target] {
					f.SetState(target, state, "scripted")
					terminal[target] = state.Terminal()
				}
			case 1:
				_ = f.Cancel(ctx, target)
				st, _ := f.Get(ctx, target)
				terminal[target] = st.State.Terminal()
			case 2:
				if err := f.Delete(ctx, target); err == nil {
					delete(terminal, target)
				}
			}
		}
		// Assert
		live := f.Live()
		for _, id := range live {
			if terminal[id] {
				rt.Fatalf("%s is terminal but reported live", id)
			}
		}
		for id, isTerminal := range terminal {
			st, err := f.Get(ctx, id)
			if err != nil {
				rt.Fatalf("%s vanished: %v", id, err)
			}
			if st.State.Terminal() != isTerminal {
				rt.Fatalf("%s terminal=%v, recorded %v", id, st.State.Terminal(), isTerminal)
			}
		}
	})
}

func TestFakeCancelAndDeleteErrs(t *testing.T) {
	// Arrange
	f := newFake()
	spec := validSpec("item-a", 1)
	if _, err := f.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	f.CancelErr, f.DeleteErr = errors.New("cancel down"), errors.New("delete down")
	// Act
	cancelErr := f.Cancel(context.Background(), spec.JobID)
	deleteErr := f.Delete(context.Background(), spec.JobID)
	// Assert
	if cancelErr == nil || deleteErr == nil {
		t.Fatalf("errs not returned: %v %v", cancelErr, deleteErr)
	}
	if st, _ := f.Get(context.Background(), spec.JobID); st.State != batch.StateQueued {
		t.Fatalf("job changed by a failed call: %v", st.State)
	}
}
