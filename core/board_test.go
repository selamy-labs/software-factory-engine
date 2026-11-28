package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

type absentBoardAPI struct{}

func (absentBoardAPI) Get(context.Context, string, any) error { return errors.New("unavailable") }

func TestObserverOwnsIdentityWithoutRecoveringWorkerState(t *testing.T) {
	// Arrange
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := &factoryv1.BoardConfig{StateDirectory: root, WorkerSource: filepath.Join(root, "workers.json"), TimeZone: "UTC", Repositories: []*factoryv1.BoardRepository{{Repository: "fictional/project", MainBranch: "main", RequiredChecks: []string{"test"}}}}
	state := store.NewMemory()
	ctx := context.Background()
	// A malformed worker record would make executor recovery fail; observation never touches it.
	if _, err := state.Put(ctx, "local-jobs/synthetic", []byte("unchanged worker record"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(ctx, podmanAttemptPrefix+"synthetic", []byte("unresolved podman record"), 0); err != nil {
		t.Fatal(err)
	}
	service, err := OpenObserverService(ctx, root, state, cfg, absentBoardAPI{})
	if err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(root, authFile))
	if err != nil {
		t.Fatal(err)
	}
	// Act
	view, err := service.InspectBoard(ctx, &factoryv1.InspectBoardRequest{})
	data, generation, readErr := state.Get(ctx, "local-jobs/synthetic")
	// Assert
	if err != nil || len(view.GetView().GetColumns()) != 4 || readErr != nil || string(data) != "unchanged worker record" || generation != 1 {
		t.Fatalf("query=%v record changed=%v", err, readErr)
	}
	podmanData, podmanGeneration, podmanErr := state.Get(ctx, podmanAttemptPrefix+"synthetic")
	if podmanErr != nil || string(podmanData) != "unresolved podman record" || podmanGeneration != 1 || service.controller != nil || service.localJobs != nil || service.podmanJobs != nil {
		t.Fatal("observer mutated or configured execution")
	}
	if !service.AuthorizeOperator([]string{"Bearer " + string(token)}) || service.AuthorizeOperator([]string{"Bearer test:operator"}) {
		t.Fatal("operator boundary")
	}
	if _, err := OpenObserverService(ctx, root, state, cfg, absentBoardAPI{}); err == nil {
		t.Fatal("second owner accepted")
	}
	loopCtx, cancel := context.WithCancel(ctx)
	cancel()
	done := make(chan struct{})
	go func() { service.RunObservations(loopCtx); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("observation loop did not stop")
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := OpenObserverService(ctx, root, state, cfg, absentBoardAPI{})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if restarted.AuthorizeOperator([]string{"Bearer " + string(token)}) {
		t.Fatal("old identity survived restart")
	}
}

func TestObserverFailureReleasesRootAndFailsClosed(t *testing.T) {
	// Arrange
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	state := store.NewMemory()
	// Act / Assert
	if _, err := OpenObserverService(context.Background(), root, nil, nil, absentBoardAPI{}); err == nil {
		t.Fatal("missing store accepted")
	}
	if _, err := OpenObserverService(context.Background(), root, state, nil, absentBoardAPI{}); err == nil {
		t.Fatal("missing config accepted")
	}
	if err := os.WriteFile(filepath.Join(root, authFile), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, authFile), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenObserverService(context.Background(), root, state, nil, absentBoardAPI{}); err == nil {
		t.Fatal("public token accepted")
	}
	owner, err := OpenService(root, state, state, nil, nil, nil)
	if err != nil {
		t.Fatal("root lock leaked", err)
	}
	defer owner.Close()
	if owner.AuthorizeOperator([]string{"Bearer "}) {
		t.Fatal("missing identity accepted")
	}
}

func TestObserverRejectsCancelledQuery(t *testing.T) {
	// Arrange
	service := &Service{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Act
	_, err := service.InspectBoard(ctx, &factoryv1.InspectBoardRequest{})
	// Assert
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
