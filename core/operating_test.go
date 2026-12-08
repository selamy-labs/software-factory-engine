package core

import (
	"context"
	"errors"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func seedReleasedControl(t *testing.T, state store.Store) {
	t.Helper()
	data, err := proto.Marshal(&factoryv1.OperatingControl{Mode: factoryv1.OperatingControl_MODE_RELEASED, Reason: "synthetic test authorization"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), OperatingControlName, data, 0); err != nil {
		t.Fatal(err)
	}
}

func TestPauseRejectsNewAdmissionAndPreservesInspection(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	ctx := context.Background()
	if err := w.service.Pause(ctx, "test hold"); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := w.service.SubmitJob(ctx, w.request)
	inspection, inspectErr := w.service.InspectJob(ctx, &factoryv1.InspectJobRequest{Name: "items/job-1"})
	// Assert
	if status.Code(err) != codes.FailedPrecondition || status.Code(inspectErr) != codes.NotFound || inspection != nil {
		t.Fatalf("submit=%v inspect=%v", err, inspectErr)
	}
	names, listErr := w.service.state.List(ctx, "items/")
	if listErr != nil || len(names) != 0 {
		t.Fatalf("admission mutated while paused: %v %v", names, listErr)
	}
}

func TestMissingMalformedAndUnknownControlFailClosed(t *testing.T) {
	// Arrange
	cases := []struct {
		name string
		data []byte
	}{{"missing", nil}, {"malformed", []byte{0xff}}, {"unspecified", []byte{}}, {"unknown", []byte{8, 99}}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := store.NewMemory()
			s := &Service{state: state}
			if tc.data != nil {
				if _, err := state.Put(context.Background(), OperatingControlName, tc.data, 0); err != nil {
					t.Fatal(err)
				}
			}
			// Act
			err := s.requireReleased(context.Background())
			// Assert
			if !errors.Is(err, ErrPaused) {
				t.Fatalf("control accepted: %v", err)
			}
		})
	}
}

func TestPausePersistsAcrossCoreRestart(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	s, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Pause(context.Background(), "hold"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Act
	restarted, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	held := restarted.requireReleased(context.Background())
	// Assert
	if !errors.Is(held, ErrPaused) {
		t.Fatalf("restart released pause: %v", held)
	}
}

func TestPausedReconcileDoesNotClaim(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	ctx := context.Background()
	if err := w.service.Pause(ctx, "hold"); err != nil {
		t.Fatal(err)
	}
	// Act
	err := w.service.reconcile(ctx)
	names, listErr := w.service.state.List(ctx, "items/")
	// Assert
	if err != nil || listErr != nil || len(names) != 0 {
		t.Fatalf("paused claim changed state: %v %v %v", err, listErr, names)
	}
}

func TestPauseStillObservesAnExistingAttempt(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	ctx := context.Background()
	response, err := w.service.SubmitJob(ctx, w.request)
	if err != nil {
		t.Fatal(err)
	}
	jobs := w.jobs.All()
	if len(jobs) != 1 {
		t.Fatal("expected one started fixture")
	}
	if err := w.service.Pause(ctx, "hold new work"); err != nil {
		t.Fatal(err)
	}
	w.jobs.SetState(jobs[0], batch.StateFailed, "fixture stopped")
	// Act
	if err := w.service.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	item, err := w.service.InspectJob(ctx, &factoryv1.InspectJobRequest{Name: response.GetItem().GetName()})
	// Assert
	if err != nil || len(item.GetItem().GetAttempts()) != 1 || item.GetItem().GetAttempts()[0].GetOutcome() != factoryv1.Attempt_OUTCOME_INFRA_FAILURE {
		t.Fatalf("observation lost under pause: %v %v", item, err)
	}
}

func seedInvalidControlForTest(t *testing.T, ctx context.Context, state store.Store, control []byte) {
	t.Helper()
	if err := state.Delete(ctx, OperatingControlName, 0); err != nil {
		t.Fatal(err)
	}
	if control != nil {
		if _, err := state.Put(ctx, OperatingControlName, control, 0); err != nil {
			t.Fatal(err)
		}
	}
}

func seedQueuedItemForControlTest(t *testing.T, ctx context.Context, w *integrationWorld) *factoryv1.Item {
	t.Helper()
	deps := *w.service.intakeDeps
	deps.Store = w.service.state
	decision, queued, err := intake.AdmitWithKey(ctx, w.request.GetRequestKey(), w.request.GetRequest(), *w.service.config, deps)
	if err != nil {
		t.Fatalf("seed queued item err=%v", err)
	}
	if decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || queued.GetEpoch() != 0 {
		t.Fatalf("seed queued item decision=%v item=%v", decision, queued)
	}
	return queued
}

func assertReconcileBlockedForControl(t *testing.T, ctx context.Context, w *integrationWorld, name string, queued *factoryv1.Item) {
	t.Helper()
	if err := w.service.reconcile(ctx); err != nil {
		t.Fatalf("reconcile error=%v", err)
	}
	pilotData, _, pilotErr := w.service.state.Get(ctx, controller.PilotStateName)
	pilot := &factoryv1.PilotState{}
	if pilotErr != nil || proto.Unmarshal(pilotData, pilot) != nil {
		t.Fatalf("read pilot state err=%v", pilotErr)
	}
	if pilot.GetSlot() != nil || len(w.jobs.All()) != 0 {
		t.Fatalf("reconcile claimed queued item while control %s: slot=%v jobs=%v", name, pilot.GetSlot(), w.jobs.All())
	}
	inspected, err := w.service.InspectJob(ctx, &factoryv1.InspectJobRequest{Name: queued.GetName()})
	if err != nil || inspected.GetItem().GetEpoch() != 0 || len(inspected.GetItem().GetAttempts()) != 0 {
		t.Fatalf("queued item mutated while control %s: item=%v err=%v", name, inspected, err)
	}
}

func assertReleasedControlRecovers(t *testing.T, ctx context.Context, w *integrationWorld, hasOldControl bool, queued *factoryv1.Item) {
	t.Helper()
	if hasOldControl {
		if err := w.service.state.Delete(ctx, OperatingControlName, 0); err != nil {
			t.Fatal(err)
		}
	}
	seedReleasedControl(t, w.service.state)
	if err := w.service.reconcile(ctx); err != nil || len(w.jobs.All()) != 1 {
		t.Fatalf("positive control reconcile err=%v jobs=%v", err, w.jobs.All())
	}
	claimed, err := w.service.InspectJob(ctx, &factoryv1.InspectJobRequest{Name: queued.GetName()})
	if err != nil || claimed.GetItem().GetEpoch() != 1 || len(claimed.GetItem().GetAttempts()) != 1 {
		t.Fatalf("positive control item not claimed: item=%v err=%v", claimed, err)
	}
	resp, err := w.service.SubmitJob(ctx, w.request)
	if err != nil || resp.GetDecision().GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED {
		t.Fatalf("positive control submit resp=%v err=%v", resp, err)
	}
}

func TestSubmitJobAndReconcileFailClosedWhenControlMissingOrMalformed(t *testing.T) {
	cases := []struct {
		name    string
		control []byte
	}{
		{name: "missing"},
		{name: "malformed", control: []byte{0xff}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newIntegrationWorld(t)
			ctx := context.Background()
			seedInvalidControlForTest(t, ctx, w.service.state, tc.control)
			if _, err := w.service.SubmitJob(ctx, w.request); status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("expected FailedPrecondition submit failure, got %v", err)
			}
			if names, err := w.service.state.List(ctx, "items/"); err != nil || len(names) != 0 {
				t.Fatalf("expected zero admitted items, got names=%v err=%v", names, err)
			}
			// Seed a queued item directly so reconcile has real queued work it must refuse to claim.
			queued := seedQueuedItemForControlTest(t, ctx, w)
			assertReconcileBlockedForControl(t, ctx, w, tc.name, queued)
			// Positive control: replacing missing/malformed with MODE_RELEASED lets reconcile claim and SubmitJob succeed.
			assertReleasedControlRecovers(t, ctx, w, tc.control != nil, queued)
		})
	}
}
