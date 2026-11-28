package core

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

type failedReadStore struct{ store.Store }

func (s failedReadStore) Get(context.Context, string) ([]byte, int64, error) {
	return nil, 0, errors.New("unavailable")
}

func TestGetJobOverGRPC(t *testing.T) {
	// Arrange
	state := store.NewMemory()
	item := &factoryv1.Item{Name: "items/job-1", State: factoryv1.Item_STATE_ADMITTED}
	data, err := proto.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), item.GetName(), data, 0); err != nil {
		t.Fatal(err)
	}
	service, err := OpenService(privateTestDir(t), state, state, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	factoryv1.RegisterFactoryServiceServer(server, service)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Act
	response, err := factoryv1.NewFactoryServiceClient(conn).InspectJob(context.Background(), &factoryv1.InspectJobRequest{Name: item.GetName()})

	// Assert
	if err != nil || !proto.Equal(response.GetItem(), item) {
		t.Fatalf("GetJob: response=%v err=%v", response, err)
	}
}

func TestInspectJobRejectsInvalidOrMissingItem(t *testing.T) {
	// Arrange
	s, err := OpenService(privateTestDir(t), store.NewMemory(), store.NewMemory(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Act
	_, invalid := s.InspectJob(context.Background(), &factoryv1.InspectJobRequest{Name: "../bad"})
	_, missing := s.InspectJob(context.Background(), &factoryv1.InspectJobRequest{Name: "items/missing"})
	// Assert
	if status.Code(invalid) != codes.InvalidArgument || status.Code(missing) != codes.NotFound {
		t.Fatalf("invalid=%v missing=%v", invalid, missing)
	}
}

func TestInspectArtifactRejectsInvalidOrMissingArtifact(t *testing.T) {
	// Arrange
	s, err := OpenService(privateTestDir(t), store.NewMemory(), store.NewMemory(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Act
	_, invalid := s.InspectJobArtifact(context.Background(), &factoryv1.InspectJobArtifactRequest{Name: "items/a/attempts/1/artifacts/credentials"})
	_, missing := s.InspectJobArtifact(context.Background(), &factoryv1.InspectJobArtifactRequest{Name: "items/a/attempts/1/artifacts/patch"})
	// Assert
	if status.Code(invalid) != codes.InvalidArgument || status.Code(missing) != codes.NotFound {
		t.Fatalf("invalid=%v missing=%v", invalid, missing)
	}
}

func TestSubmitRequiresConfiguredAdmission(t *testing.T) {
	// Arrange
	s, err := OpenService(privateTestDir(t), store.NewMemory(), store.NewMemory(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Act
	_, err = s.SubmitJob(context.Background(), &factoryv1.SubmitJobRequest{})
	// Assert
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("error=%v", err)
	}
}

func TestInspectReportsStoreAndEncodingFailures(t *testing.T) {
	// Arrange
	state := store.NewMemory()
	if _, err := state.Put(context.Background(), "items/bad", []byte{0xff}, 0); err != nil {
		t.Fatal(err)
	}
	s, err := OpenService(privateTestDir(t), state, failedReadStore{Store: state}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Act
	_, bad := s.InspectJob(context.Background(), &factoryv1.InspectJobRequest{Name: "items/bad"})
	_, failed := s.InspectJobArtifact(context.Background(), &factoryv1.InspectJobArtifactRequest{Name: "items/a/attempts/1/artifacts/patch"})
	_, overflow := s.InspectJobArtifact(context.Background(), &factoryv1.InspectJobArtifactRequest{Name: "items/a/attempts/" + strings.Repeat("9", 30) + "/artifacts/patch"})
	// Assert
	if status.Code(bad) != codes.Internal || status.Code(failed) != codes.Internal || status.Code(overflow) != codes.InvalidArgument {
		t.Fatalf("bad=%v failed=%v overflow=%v", bad, failed, overflow)
	}
}

func TestServiceRejectsMissingStoreAndInvalidExecutionSetup(t *testing.T) {
	// Arrange
	_, missing := OpenService(privateTestDir(t), nil, store.NewMemory(), nil, nil, nil)
	s, err := OpenService(privateTestDir(t), store.NewMemory(), store.NewMemory(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Act
	executorErr := s.EnableLocalExecutor("/tmp/launcher", 1024)
	runErr := s.Run(context.Background(), 0)
	// Assert
	if missing == nil || executorErr == nil || runErr == nil {
		t.Fatalf("missing=%v executor=%v run=%v", missing, executorErr, runErr)
	}
}

func TestLocalServiceReleasesLockAfterInvalidStore(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	// Act
	_, invalid := OpenLocalService(root, 0, nil, nil, nil)
	s, retry := OpenLocalService(root, 1024, nil, nil, nil)
	if retry == nil {
		defer s.Close()
	}
	// Assert
	if invalid == nil || retry != nil {
		t.Fatalf("invalid=%v retry=%v", invalid, retry)
	}
}

func TestLocalServiceRejectsConcurrentOwner(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	s, err := OpenLocalService(root, 1024, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Act
	_, err = OpenLocalService(root, 1024, nil, nil, nil)
	// Assert
	if !errors.Is(err, ErrStoreOwned) {
		t.Fatalf("error=%v", err)
	}
}

func TestOpenServiceRejectsConcurrentOwner(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	state := store.NewMemory()
	first, err := OpenService(root, state, state, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	// Act
	_, err = OpenService(root, state, state, nil, nil, nil)
	// Assert
	if !errors.Is(err, ErrStoreOwned) {
		t.Fatalf("error=%v", err)
	}
}

func TestLocalServiceRejectsInvalidArtifactDirectory(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	if err := os.WriteFile(filepath.Join(root, "artifacts"), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := OpenLocalService(root, 1024, nil, nil, nil)
	// Assert
	if err == nil {
		t.Fatal("artifact file accepted")
	}
}

func TestInspectReportsStateReadFailure(t *testing.T) {
	// Arrange
	state := failedReadStore{Store: store.NewMemory()}
	s, err := OpenService(privateTestDir(t), state, state, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Act
	_, err = s.InspectJob(context.Background(), &factoryv1.InspectJobRequest{Name: "items/a"})
	// Assert
	if status.Code(err) != codes.Internal {
		t.Fatalf("error=%v", err)
	}
}

func TestServiceReportsCorruptPilotState(t *testing.T) {
	// Arrange
	state := store.NewMemory()
	if _, err := state.Put(context.Background(), controller.PilotStateName, []byte{0xff}, 0); err != nil {
		t.Fatal(err)
	}
	s, err := OpenService(privateTestDir(t), state, store.NewMemory(), nil, nil, &controller.Controller{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Act
	err = s.reconcile(context.Background())
	// Assert
	if err == nil {
		t.Fatal("corrupt pilot state accepted")
	}
}

func TestServeRefusesPublicListenerAndMissingController(t *testing.T) {
	// Arrange
	s, err := OpenService(privateTestDir(t), store.NewMemory(), store.NewMemory(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	public, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer public.Close()
	loopback, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer loopback.Close()
	// Act
	publicErr := s.Serve(context.Background(), public, time.Second)
	controllerErr := s.Serve(context.Background(), loopback, time.Second)
	// Assert
	if publicErr == nil || controllerErr == nil {
		t.Fatalf("public=%v controller=%v", publicErr, controllerErr)
	}
}

func TestLocalServiceRetainsItemAfterRestart(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	first, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	item := &factoryv1.Item{Name: "items/job-1", State: factoryv1.Item_STATE_ADMITTED}
	data, err := proto.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.state.Put(context.Background(), item.GetName(), data, 0); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	// Act
	response, err := second.InspectJob(context.Background(), &factoryv1.InspectJobRequest{Name: item.GetName()})

	// Assert
	if err != nil || !proto.Equal(response.GetItem(), item) {
		t.Fatalf("response=%v err=%v", response, err)
	}
}

func TestRetainedPatchAfterServiceRestartOverGRPC(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	first, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.artifacts.Put(context.Background(), "attempts/job-1/1/patch.diff", []byte("fixture patch"), 0); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	factoryv1.RegisterFactoryServiceServer(server, second)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Act
	response, err := factoryv1.NewFactoryServiceClient(conn).InspectJobArtifact(context.Background(), &factoryv1.InspectJobArtifactRequest{Name: "items/job-1/attempts/1/artifacts/patch"})

	// Assert
	if err != nil || string(response.GetContent()) != "fixture patch" {
		t.Fatalf("patch=%v error=%v", response, err)
	}
}

func TestEnablePodmanRequiresController(t *testing.T) {
	// Arrange
	service := &Service{}

	// Act
	err := service.EnablePodmanExecutor(context.Background(), nil, PodmanConfig{})

	// Assert
	if err == nil {
		t.Fatal("missing controller accepted")
	}
}

func TestEnablePodmanRequiresObjectStore(t *testing.T) {
	// Arrange
	service := &Service{root: t.TempDir(), state: store.NewMemory(), controller: &controller.Controller{}}

	// Act
	err := service.EnablePodmanExecutor(context.Background(), nil, PodmanConfig{MaxScratchBytes: 1 << 20, MemoryBytes: 1 << 30, PidsLimit: 64})

	// Assert
	if err == nil {
		t.Fatal("missing object service accepted")
	}
}

func TestLocalExecutorRefusesUnresolvedPodmanAttempts(t *testing.T) {
	for _, attemptState := range []string{"running", "quarantined"} {
		t.Run(attemptState, func(t *testing.T) {
			state := store.NewMemory()
			if _, err := state.Put(context.Background(), podmanAttemptPrefix+"job-1", []byte(`{"state":"`+attemptState+`"}`), 0); err != nil {
				t.Fatal(err)
			}
			service := &Service{state: state, controller: &controller.Controller{}}
			err := service.EnableLocalExecutor("", 1)
			if !errors.Is(err, ErrWorkerQuarantined) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestLocalExecutorAllowsTerminalPodmanAttempts(t *testing.T) {
	root := privateTestDir(t)
	state := store.NewMemory()
	if _, err := state.Put(context.Background(), podmanAttemptPrefix+"job-1", []byte(`{"state":"terminal"}`), 0); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(root, "launcher")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	service := &Service{root: root, state: state, artifacts: state, controller: &controller.Controller{}}
	err := service.EnableLocalExecutor(launcher, 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.localJobs.Close)
}

func TestPodmanExecutorRefusesUnresolvedLocalAttempt(t *testing.T) {
	state := store.NewMemory()
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1", []byte(`{"state":"running"}`), 0); err != nil {
		t.Fatal(err)
	}
	service := &Service{state: state, controller: &controller.Controller{}}
	err := service.EnablePodmanExecutor(context.Background(), nil, PodmanConfig{})
	if !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("err=%v", err)
	}
}

func TestOtherAttemptCheckRequiresStore(t *testing.T) {
	err := rejectUnresolvedAttempts(context.Background(), nil, localAttemptPrefix)
	if err == nil {
		t.Fatal("missing store accepted")
	}
}

func TestOtherAttemptCheckPropagatesListError(t *testing.T) {
	err := rejectUnresolvedAttempts(context.Background(), failingPodmanList{store.NewMemory()}, localAttemptPrefix)
	if err == nil {
		t.Fatal("list failure ignored")
	}
}

func TestOtherAttemptCheckPropagatesReadError(t *testing.T) {
	state := store.NewMemory()
	if _, err := state.Put(context.Background(), localAttemptPrefix+"attempt", []byte(`{"state":"running"}`), 0); err != nil {
		t.Fatal(err)
	}
	err := rejectUnresolvedAttempts(context.Background(), failedReadStore{state}, localAttemptPrefix)
	if err == nil {
		t.Fatal("read failure ignored")
	}
}

func foreignAttemptState(t *testing.T, prefix string, outcome factoryv1.Attempt_Outcome) store.Store {
	t.Helper()
	state := store.NewMemory()
	jobID := controller.JobID("items/job-1", 1)
	terminalState := "terminal"
	if prefix == localAttemptPrefix {
		terminalState = "succeeded"
	}
	if _, err := state.Put(context.Background(), prefix+jobID, []byte(`{"state":"`+terminalState+`"}`), 0); err != nil {
		t.Fatal(err)
	}
	item := &factoryv1.Item{Name: "items/job-1", State: factoryv1.Item_STATE_RUNNING, Attempts: []*factoryv1.Attempt{{Epoch: 1, JobId: jobID, Outcome: outcome}}}
	data, err := proto.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), item.GetName(), data, 0); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestExecutorSwitchRejectsUnsettledForeignTerminalAttempt(t *testing.T) {
	for _, prefix := range []string{localAttemptPrefix, podmanAttemptPrefix} {
		t.Run(prefix, func(t *testing.T) {
			state := foreignAttemptState(t, prefix, factoryv1.Attempt_OUTCOME_UNSPECIFIED)
			err := rejectUnresolvedAttempts(context.Background(), state, prefix)
			if !errors.Is(err, ErrWorkerQuarantined) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestExecutorSwitchAllowsSettledForeignTerminalAttempt(t *testing.T) {
	for _, prefix := range []string{localAttemptPrefix, podmanAttemptPrefix} {
		t.Run(prefix, func(t *testing.T) {
			state := foreignAttemptState(t, prefix, factoryv1.Attempt_OUTCOME_SUCCEEDED)
			err := rejectUnresolvedAttempts(context.Background(), state, prefix)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExecutorSwitchRejectsForeignJobInReservedSlot(t *testing.T) {
	state := foreignAttemptState(t, podmanAttemptPrefix, factoryv1.Attempt_OUTCOME_SUCCEEDED)
	pilot := &factoryv1.PilotState{Slot: &factoryv1.PilotState_Slot{Item: "items/job-1", Epoch: 1}}
	data, err := proto.Marshal(pilot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), controller.PilotStateName, data, 0); err != nil {
		t.Fatal(err)
	}
	err = rejectUnresolvedAttempts(context.Background(), state, podmanAttemptPrefix)
	if !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("err=%v", err)
	}
}
