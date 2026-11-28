package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/board"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

var itemName = regexp.MustCompile(`^items/[a-z0-9-]{1,63}$`)
var artifactName = regexp.MustCompile(`^items/([a-z0-9-]{1,63})/attempts/([1-9][0-9]*)/artifacts/(manifest|launcher-log|worker-log|patch|test-result)$`)

// Service owns the local Core lock and exposes the Factory gRPC contract.
type Service struct {
	observer     *board.Board
	controllerMu sync.Mutex
	root         string
	authToken    string
	localJobs    *LocalJobs
	podmanJobs   *PodmanJobs
	lock         *os.File
	state        store.Store
	artifacts    store.Store
	config       *intake.Config
	intakeDeps   *intake.Deps
	controller   *controller.Controller
}

// OpenService acquires the store-root lock for the lifetime of the service.
func OpenService(root string, state, artifacts store.Store, config *intake.Config, deps *intake.Deps, ctrl *controller.Controller) (*Service, error) {
	if state == nil || artifacts == nil {
		return nil, errors.New("core: stores are required")
	}
	lock, err := LockStoreRoot(root)
	if err != nil {
		return nil, err
	}
	return &Service{root: root, lock: lock, state: state, artifacts: artifacts, config: config, intakeDeps: deps, controller: ctrl}, nil
}

// OpenLocalService constructs bounded persistent stores under an exclusively owned root.
func OpenLocalService(root string, limit int64, config *intake.Config, deps *intake.Deps, ctrl *controller.Controller) (*Service, error) {
	return openPersistentService(root, limit, config, deps, ctrl, false)
}

// OpenPodmanService refuses unresolved local attempts before Podman is enabled.
func OpenPodmanService(root string, limit int64, config *intake.Config, deps *intake.Deps, ctrl *controller.Controller) (*Service, error) {
	return openPersistentService(root, limit, config, deps, ctrl, true)
}

func openPersistentService(root string, limit int64, config *intake.Config, deps *intake.Deps, ctrl *controller.Controller, podman bool) (*Service, error) {
	lock, err := LockStoreRoot(root)
	if err != nil {
		return nil, err
	}
	state, err := store.NewFile(filepath.Join(root, "state"), limit)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	reconcile := func() error { return reconcileLocalAttempts(context.Background(), root, state) }
	if podman {
		reconcile = func() error { return rejectUnresolvedAttempts(context.Background(), state, localAttemptPrefix) }
	}
	if err := reconcile(); err != nil {
		_ = lock.Close()
		return nil, err
	}
	artifacts, err := store.NewFile(filepath.Join(root, "artifacts"), limit)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	token, err := createAuthToken(root)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	ctrl = bindControllerStores(ctrl, state, artifacts)
	return &Service{root: root, authToken: token, lock: lock, state: state, artifacts: artifacts, config: config, intakeDeps: deps, controller: ctrl}, nil
}

// Close releases the service's exclusive store-root lock.
func (s *Service) Close() error {
	if s.localJobs != nil {
		s.localJobs.Close()
	}
	if s.podmanJobs != nil {
		s.podmanJobs.Close()
	}
	return s.lock.Close()
}

// EnableLocalExecutor opts a local service into the launcher backend before serving.
func (s *Service) EnableLocalExecutor(launcher string, maxScratch int64) error {
	if s.controller == nil || s.localJobs != nil || s.podmanJobs != nil {
		return errors.New("core: local executor requires an unconfigured controller")
	}
	if err := rejectUnresolvedAttempts(context.Background(), s.state, podmanAttemptPrefix); err != nil {
		return err
	}
	jobs, err := NewLocalJobs(s.root, s.state, s.artifacts, launcher, maxScratch)
	if err != nil {
		return err
	}
	s.controller.Jobs, s.localJobs = jobs, jobs
	return nil
}

// EnablePodmanExecutor selects the rootless OCI backend before serving.
func (s *Service) EnablePodmanExecutor(ctx context.Context, objects *LocalObjects, cfg PodmanConfig) error {
	if s.controller == nil || s.localJobs != nil || s.podmanJobs != nil {
		return errors.New("core: Podman executor requires an unconfigured controller")
	}
	if err := rejectUnresolvedAttempts(ctx, s.state, localAttemptPrefix); err != nil {
		return err
	}
	jobs, err := NewPodmanJobs(ctx, s.root, s.state, objects, cfg)
	if err != nil {
		return err
	}
	s.controller.Jobs, s.podmanJobs = jobs, jobs
	return nil
}

func rejectUnresolvedAttempts(ctx context.Context, state store.Store, prefix string) error {
	if state == nil {
		return errors.New("core: state store is required")
	}
	names, err := state.List(ctx, prefix)
	if err != nil {
		return err
	}
	terminal := make(map[string]bool, len(names))
	for _, name := range names {
		data, _, err := state.Get(ctx, name)
		if err != nil {
			return err
		}
		var record struct {
			State string `json:"state"`
		}
		if json.Unmarshal(data, &record) != nil || !resolvedOtherAttempt(prefix, record.State) {
			return ErrWorkerQuarantined
		}
		terminal[strings.TrimPrefix(name, prefix)] = true
	}
	if len(terminal) == 0 {
		return nil
	}
	return rejectUnsettledForeignJobs(ctx, state, terminal)
}

// A crash can leave either a recorded live attempt or an unrecorded job
// holding the pilot slot. Both must remain visible to their original backend.
func rejectUnsettledForeignJobs(ctx context.Context, state store.Store, terminal map[string]bool) error {
	if err := rejectForeignSlot(ctx, state, terminal); err != nil {
		return err
	}
	return rejectForeignLiveAttempts(ctx, state, terminal)
}

func rejectForeignSlot(ctx context.Context, state store.Store, terminal map[string]bool) error {
	data, _, err := state.Get(ctx, controller.PilotStateName)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil {
		pilot := &factoryv1.PilotState{}
		if proto.Unmarshal(data, pilot) != nil {
			return ErrWorkerQuarantined
		}
		if slot := pilot.GetSlot(); slot != nil && terminal[controller.JobID(slot.GetItem(), slot.GetEpoch())] {
			return ErrWorkerQuarantined
		}
	}
	return nil
}

func rejectForeignLiveAttempts(ctx context.Context, state store.Store, terminal map[string]bool) error {
	names, err := state.List(ctx, "items/")
	if err != nil {
		return err
	}
	for _, name := range names {
		if !itemName.MatchString(name) {
			continue
		}
		if err := rejectForeignItem(ctx, state, name, terminal); err != nil {
			return err
		}
	}
	return nil
}

func rejectForeignItem(ctx context.Context, state store.Store, name string, terminal map[string]bool) error {
	data, _, err := state.Get(ctx, name)
	if err != nil {
		return err
	}
	item := &factoryv1.Item{}
	if proto.Unmarshal(data, item) != nil {
		return ErrWorkerQuarantined
	}
	for _, attempt := range item.GetAttempts() {
		if attempt.GetOutcome() == factoryv1.Attempt_OUTCOME_UNSPECIFIED && terminal[attempt.GetJobId()] {
			return ErrWorkerQuarantined
		}
	}
	return nil
}

func resolvedOtherAttempt(prefix, state string) bool {
	if prefix == podmanAttemptPrefix {
		return state == "terminal"
	}
	return state == "succeeded" || state == "failed" || state == "cancelled"
}

// SubmitJob admits a request and asks the controller to claim work.
func (s *Service) SubmitJob(ctx context.Context, req *factoryv1.SubmitJobRequest) (*factoryv1.SubmitJobResponse, error) {
	if s.config == nil || s.intakeDeps == nil || s.controller == nil {
		return nil, status.Error(codes.FailedPrecondition, "core admission is not configured")
	}
	s.controllerMu.Lock()
	defer s.controllerMu.Unlock()
	if err := s.requireReleased(ctx); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	deps := *s.intakeDeps
	deps.Store = s.state
	decision, item, err := intake.AdmitWithKey(ctx, req.GetRequestKey(), req.GetRequest(), *s.config, deps)
	if errors.Is(err, intake.ErrRequestKeyConflict) {
		return nil, status.Error(codes.AlreadyExists, err.Error())
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if item != nil && item.GetEpoch() == 0 {
		if _, err := s.controller.Claim(ctx); err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
	}
	return &factoryv1.SubmitJobResponse{Decision: decision, Item: item}, nil
}

// Run reconciles the active attempt until the caller cancels the service context.
// The owner must wait for Run to return before closing the service.
func (s *Service) Run(ctx context.Context, interval time.Duration) error {
	if s.controller == nil || interval <= 0 {
		return errors.New("core: controller and positive interval required")
	}
	if err := s.controller.Validate(); err != nil {
		return err
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := s.reconcile(ctx); err != nil && !errors.Is(err, ErrWorkerQuarantined) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Service) reconcile(ctx context.Context) error {
	s.controllerMu.Lock()
	defer s.controllerMu.Unlock()
	data, _, err := s.state.Get(ctx, controller.PilotStateName)
	if errors.Is(err, store.ErrNotFound) {
		if s.requireReleased(ctx) != nil {
			return nil
		}
		_, err = s.controller.Claim(ctx)
		return err
	}
	if err != nil {
		return err
	}
	pilot := &factoryv1.PilotState{}
	if err := proto.Unmarshal(data, pilot); err != nil {
		return err
	}
	if s.requireReleased(ctx) != nil {
		_, err = s.controller.Observe(ctx, pilot.GetActiveItem())
		return err
	}
	_, _, err = s.controller.Pass(ctx, pilot.GetActiveItem())
	return err
}

// InspectJob retrieves the durable item by name.
func (s *Service) InspectJob(ctx context.Context, req *factoryv1.InspectJobRequest) (*factoryv1.InspectJobResponse, error) {
	if !itemName.MatchString(req.GetName()) {
		return nil, status.Error(codes.InvalidArgument, "invalid item name")
	}
	data, _, err := s.state.Get(ctx, req.GetName())
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "item not found")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		return nil, status.Error(codes.Internal, "invalid item record")
	}
	return &factoryv1.InspectJobResponse{Item: item}, nil
}

// InspectJobArtifact returns an allowed attempt artifact.
func (s *Service) InspectJobArtifact(ctx context.Context, req *factoryv1.InspectJobArtifactRequest) (*factoryv1.InspectJobArtifactResponse, error) {
	parts := artifactName.FindStringSubmatch(req.GetName())
	if parts == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid artifact name")
	}
	epoch, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid epoch")
	}
	paths := map[string]string{"manifest": "manifest.json", "launcher-log": "logs/launcher.log", "worker-log": "logs/worker.log", "patch": "patch.diff", "test-result": "test-result.json"}
	name := credentials.AttemptPrefix(parts[1], epoch) + paths[parts[3]]
	data, _, err := s.artifacts.Get(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "artifact not found")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if len(data) > protocol.MaxArtifactBytes {
		return nil, status.Error(codes.ResourceExhausted, "artifact exceeds maximum size")
	}
	return &factoryv1.InspectJobArtifactResponse{Name: req.GetName(), Content: data}, nil
}

func bindControllerStores(ctrl *controller.Controller, state, artifacts store.Store) *controller.Controller {
	if ctrl != nil {
		copied := *ctrl
		copied.State, copied.Artifacts = state, artifacts
		if copied.Preparer != nil {
			preparer := *copied.Preparer
			preparer.Artifacts = artifacts
			if preparer.Task != nil {
				task := *preparer.Task
				task.Admitted = state
				preparer.Task = &task
			}
			copied.Preparer = &preparer
		}
		ctrl = &copied
	}
	return ctrl
}
