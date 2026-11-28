package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func TestPodmanArgsContainRequiredIsolation(t *testing.T) {
	for _, required := range []string{
		"--network=none", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--read-only", "--read-only-tmpfs=false", "--image-volume=ignore", "--pull=never",
		"--pids-limit=64", "--memory=1073741824", "--shm-size=348160",
		"--tmpfs=/tmp:rw,nosuid,nodev,mode=1777,size=348160",
		"--tmpfs=/home/nonroot:rw,nosuid,nodev,uid=65532,gid=65532,size=352256",
		"--mount=type=bind,src=/tmp/private/objects.sock,dst=/run/factory/objects.sock,ro=true",
	} {
		t.Run(required, func(t *testing.T) {
			// Arrange
			spec := localJobSpec()
			cfg := PodmanConfig{MaxScratchBytes: 1 << 20, MemoryBytes: 1 << 30, PidsLimit: 64}

			// Act
			args, err := podmanRunArgs(cfg, spec, "/tmp/private/objects.sock")
			if err != nil {
				t.Fatal(err)
			}

			// Assert
			if !slices.Contains(args, required) {
				t.Fatalf("missing %q", required)
			}
		})
	}
}

func TestPodmanArgsRejectUnpinnedImage(t *testing.T) {
	// Arrange
	spec := localJobSpec()
	spec.Image = "example/worker:latest"
	cfg := PodmanConfig{MaxScratchBytes: 1 << 20, MemoryBytes: 1 << 30, PidsLimit: 64}

	// Act
	_, err := podmanRunArgs(cfg, spec, "/tmp/private/objects.sock")

	// Assert
	if !errors.Is(err, batch.ErrInvalidSpec) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanArgsRejectUnboundedScratch(t *testing.T) {
	// Arrange
	spec := localJobSpec()
	cfg := PodmanConfig{MemoryBytes: 1 << 30, PidsLimit: 64}

	// Act
	_, err := podmanRunArgs(cfg, spec, "/tmp/private/objects.sock")

	// Assert
	if err == nil {
		t.Fatal("unbounded scratch accepted")
	}
}

type fakePodmanRunner struct {
	rootless        string
	infoErr         error
	started         chan struct{}
	exit            chan error
	mu              sync.Mutex
	owner           string
	wrongOwner      bool
	rmErr           error
	keepExists      bool
	exists          bool
	existsError     bool
	rmCalled        bool
	rmTarget        string
	lastExists      string
	lastIDExists    string
	rebindName      bool
	failRun         bool
	diagnostic      string
	existsOnFailure bool
}

func (f *fakePodmanRunner) Run(ctx context.Context, args, _ []string) (string, int, error) {
	switch args[0] {
	case "info":
		return f.rootless, 0, f.infoErr
	case "run":
		f.mu.Lock()
		if f.failRun {
			if f.existsOnFailure {
				f.exists = true
				for _, arg := range args {
					if strings.HasPrefix(arg, "--label=factory-owner=") {
						f.owner = strings.TrimPrefix(arg, "--label=factory-owner=")
					}
				}
			}
			f.mu.Unlock()
			close(f.started)
			return f.diagnostic, 125, errors.New("run failed")
		}
		f.exists = true
		for _, arg := range args {
			if strings.HasPrefix(arg, "--label=factory-owner=") {
				f.owner = strings.TrimPrefix(arg, "--label=factory-owner=")
			}
		}
		f.mu.Unlock()
		close(f.started)
		select {
		case <-ctx.Done():
			return "", 1, ctx.Err()
		case err := <-f.exit:
			return "", 0, err
		}
	case "container":
		f.mu.Lock()
		defer f.mu.Unlock()
		f.lastExists = args[2]
		if args[2] == strings.Repeat("a", 64) {
			f.lastIDExists = args[2]
		}
		if f.rebindName && f.rmCalled && strings.HasPrefix(args[2], "factory-") {
			return "", 0, nil
		}
		if f.existsError {
			return "", 125, errors.New("runtime error")
		}
		if f.exists {
			return "", 0, nil
		}
		return "", 1, errors.New("not found")
	case "rm":
		f.mu.Lock()
		defer f.mu.Unlock()
		f.rmCalled = true
		f.rmTarget = args[len(args)-1]
		if !f.keepExists && f.rmErr == nil {
			f.exists = false
		}
		return "", 0, f.rmErr
	case "inspect":
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.wrongOwner {
			return strings.Repeat("a", 64) + " different-owner", 0, nil
		}
		return strings.Repeat("a", 64) + " " + f.owner, 0, nil
	default:
		return "", 125, errors.New("unexpected command")
	}
}

func podmanTestFixture(t *testing.T, runner *fakePodmanRunner) *PodmanJobs {
	t.Helper()
	root := t.TempDir()
	objects, _, _ := localObjectsFixture(t)
	cfg := PodmanConfig{MaxScratchBytes: 1 << 20, MemoryBytes: 1 << 30, PidsLimit: 64}
	jobs, err := newPodmanJobs(context.Background(), root, store.NewMemory(), objects, cfg, runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)
	return jobs
}

func TestPodmanRejectsRootfulRuntime(t *testing.T) {
	// Arrange
	objects, _, _ := localObjectsFixture(t)
	cfg := PodmanConfig{MaxScratchBytes: 1 << 20, MemoryBytes: 1 << 30, PidsLimit: 64}
	runner := &fakePodmanRunner{rootless: "false"}

	// Act
	_, err := newPodmanJobs(context.Background(), t.TempDir(), store.NewMemory(), objects, cfg, runner)

	// Assert
	if err == nil {
		t.Fatal("rootful runtime was accepted")
	}
}

func TestPodmanRejectsUnavailableRuntime(t *testing.T) {
	// Arrange
	objects, _, _ := localObjectsFixture(t)
	cfg := PodmanConfig{MaxScratchBytes: 1 << 20, MemoryBytes: 1 << 30, PidsLimit: 64}
	runner := &fakePodmanRunner{infoErr: errors.New("executable not found")}

	// Act
	_, err := newPodmanJobs(context.Background(), t.TempDir(), store.NewMemory(), objects, cfg, runner)

	// Assert
	if err == nil {
		t.Fatal("missing runtime was accepted")
	}
}

func TestPodmanCreateReplaysExistingJob(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{})}
	jobs := podmanTestFixture(t, runner)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	<-runner.started

	// Act
	ref, err := jobs.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if !ref.Existed {
		t.Fatal("duplicate created another job")
	}
}

func TestPodmanCancellationEventuallyCancelsAttempt(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{})}
	jobs := podmanTestFixture(t, runner)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if err := jobs.Cancel(context.Background(), spec.JobID); err != nil {
		t.Fatal(err)
	}
	jobs.Close()

	// Act
	status, err := jobs.Get(context.Background(), spec.JobID)
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if status.State != batch.StateCancelled {
		t.Fatalf("state = %v", status.State)
	}
}

func TestPodmanCancellationRemovesAttemptDirectory(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{})}
	jobs := podmanTestFixture(t, runner)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if err := jobs.Cancel(context.Background(), spec.JobID); err != nil {
		t.Fatal(err)
	}
	jobs.Close()

	// Act
	_, err := os.Stat(filepath.Join(jobs.root, "podman", spec.JobID))

	// Assert
	if !os.IsNotExist(err) {
		t.Fatalf("attempt directory remains: %v", err)
	}
}

func TestPodmanCompletedJobCanBeDeleted(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{}), exit: make(chan error, 1)}
	jobs := podmanTestFixture(t, runner)
	spec := localJobSpec()
	for name, data := range map[string]string{
		"attempts/job-1/1/manifest.json":    `{"epoch":1,"outcome":"succeeded"}`,
		"attempts/job-1/1/patch.diff":       "patch",
		"attempts/job-1/1/test-result.json": "result",
	} {
		if _, err := jobs.objects.store.Put(context.Background(), name, []byte(data), 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	runner.exit <- nil
	deadline := time.Now().Add(time.Second)
	for {
		status, err := jobs.Get(context.Background(), spec.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if status.State.Terminal() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("attempt did not finish")
		}
		time.Sleep(time.Millisecond)
	}

	// Act
	err := jobs.Delete(context.Background(), spec.JobID)

	// Assert
	if err != nil {
		t.Fatalf("delete terminal attempt: %v", err)
	}
}

func TestPodmanQuarantinesMismatchedContainerOwnership(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{}), wrongOwner: true}
	jobs := podmanTestFixture(t, runner)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if err := jobs.Cancel(context.Background(), spec.JobID); err != nil {
		t.Fatal(err)
	}
	jobs.Close()

	// Act
	record, _, err := jobs.readRecord(context.Background(), spec.JobID)
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if record.State != "quarantined" {
		t.Fatalf("state = %q", record.State)
	}
}

func TestPodmanTimeoutRetainsFailureReason(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{})}
	jobs := podmanTestFixture(t, runner)
	spec := localJobSpec()
	spec.RunBound = 20 * time.Millisecond
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	deadline := time.Now().Add(time.Second)
	var status batch.JobStatus
	for {
		var err error
		status, err = jobs.Get(context.Background(), spec.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if status.State.Terminal() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("attempt did not time out")
		}
		time.Sleep(time.Millisecond)
	}

	// Act
	reason := status.Reason

	// Assert
	if reason != "worker exceeded its time limit" {
		t.Fatalf("reason = %q", reason)
	}
}

func savedPodmanAttempt(t *testing.T, stateName string) (string, *store.Memory, *LocalObjects, podmanRecord) {
	t.Helper()
	root := t.TempDir()
	state := store.NewMemory()
	objects, _, _ := localObjectsFixture(t)
	dir := filepath.Join(root, "podman", "job-1-1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "objects.sock"), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	record := podmanRecord{State: stateName, SocketDir: dir, Owner: "owned-token", Status: batch.JobStatus{JobID: "job-1-1", State: batch.StateRunning}}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), podmanAttemptPrefix+record.Status.JobID, data, 0); err != nil {
		t.Fatal(err)
	}
	return root, state, objects, record
}

func podmanTestConfig() PodmanConfig {
	return PodmanConfig{MaxScratchBytes: 1 << 20, MemoryBytes: 1 << 30, PidsLimit: 64}
}

func TestPodmanRestartRemovesOwnedContainer(t *testing.T) {
	// Arrange
	root, state, objects, _ := savedPodmanAttempt(t, "running")
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owned-token"}

	// Act
	jobs, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)

	// Assert
	if !runner.rmCalled {
		t.Fatal("owned container was not removed")
	}
}

func TestPodmanRestartPersistsFailedTerminalState(t *testing.T) {
	// Arrange
	root, state, objects, _ := savedPodmanAttempt(t, "running")
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owned-token"}
	jobs, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)

	// Act
	record, _, err := jobs.readRecord(context.Background(), "job-1-1")
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if record.State != "terminal" {
		t.Fatalf("record = %+v", record)
	}
}

func TestPodmanRestartRemovesSocketDirectory(t *testing.T) {
	// Arrange
	root, state, objects, record := savedPodmanAttempt(t, "running")
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owned-token"}
	jobs, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)

	// Act
	_, err = os.Stat(record.SocketDir)

	// Assert
	if !os.IsNotExist(err) {
		t.Fatalf("attempt directory remains: %v", err)
	}
}

func TestPodmanRestartDuplicateReturnsExisting(t *testing.T) {
	// Arrange
	root, state, objects, _ := savedPodmanAttempt(t, "running")
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owned-token"}
	jobs, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)

	// Act
	ref, err := jobs.Create(context.Background(), localJobSpec())
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if !ref.Existed {
		t.Fatal("recovered attempt was not replayed")
	}
}

func TestPodmanRestartRejectsWrongOwnerWithoutRemoval(t *testing.T) {
	// Arrange
	root, state, objects, _ := savedPodmanAttempt(t, "running")
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "foreign"}

	// Act
	_, _ = newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)

	// Assert
	if runner.rmCalled {
		t.Fatal("foreign container was removed")
	}
}

func TestPodmanRestartWrongOwnerReturnsQuarantined(t *testing.T) {
	// Arrange
	root, state, objects, _ := savedPodmanAttempt(t, "running")
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "foreign"}

	// Act
	_, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)

	// Assert
	if !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanRestartRejectsInvalidSocketDirectory(t *testing.T) {
	// Arrange
	root, state, objects, record := savedPodmanAttempt(t, "running")
	record.SocketDir = filepath.Join(root, "unexpected")
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	_, gen, err := state.Get(context.Background(), podmanAttemptPrefix+record.Status.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), podmanAttemptPrefix+record.Status.JobID, data, gen); err != nil {
		t.Fatal(err)
	}
	runner := &fakePodmanRunner{rootless: "true"}

	// Act
	_, err = newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)

	// Assert
	if !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanRestartRejectsQuarantinedAttempt(t *testing.T) {
	// Arrange
	root, state, objects, _ := savedPodmanAttempt(t, "quarantined")
	runner := &fakePodmanRunner{rootless: "true"}

	// Act
	_, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)

	// Assert
	if !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanSetupCollisionRollsBackReservation(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{})}
	jobs := podmanTestFixture(t, runner)
	spec := localJobSpec()
	collision := filepath.Join(jobs.root, "podman", spec.JobID)
	if err := os.MkdirAll(collision, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Create(context.Background(), spec); err == nil {
		t.Fatal("expected setup failure")
	}

	// Act
	record, _, err := jobs.readRecord(context.Background(), spec.JobID)
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if record.State != "terminal" {
		t.Fatalf("state = %q", record.State)
	}
}

func TestPodmanSetupRollbackAllowsNextJob(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{})}
	jobs := podmanTestFixture(t, runner)
	first := localJobSpec()
	collision := filepath.Join(jobs.root, "podman", first.JobID)
	if err := os.MkdirAll(collision, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Create(context.Background(), first); err == nil {
		t.Fatal("expected setup failure")
	}
	if err := os.Remove(collision); err != nil {
		t.Fatal(err)
	}
	next := localJobSpec()
	next.JobID, next.Item = "job-2-1", "job-2"

	// Act
	_, err := jobs.Create(context.Background(), next)

	// Assert
	if err != nil {
		t.Fatalf("next job: %v", err)
	}
}

func TestPodmanRunFailureBeforeCreationIsTerminal(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{}), failRun: true}
	jobs := podmanTestFixture(t, runner)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	jobs.wait.Wait()

	// Act
	record, _, err := jobs.readRecord(context.Background(), spec.JobID)
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if record.State != "terminal" {
		t.Fatalf("state = %q", record.State)
	}
}

func TestPodmanRestartSetsFailedStatus(t *testing.T) {
	// Arrange
	root, state, objects, _ := savedPodmanAttempt(t, "running")
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owned-token"}
	jobs, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)

	// Act
	status, err := jobs.Get(context.Background(), "job-1-1")
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if status.State != batch.StateFailed {
		t.Fatalf("state = %v", status.State)
	}
}

func TestPodmanRunFailureBeforeCreationRemovesSocketDirectory(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{}), failRun: true}
	jobs := podmanTestFixture(t, runner)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	jobs.wait.Wait()

	// Act
	_, err := os.Stat(filepath.Join(jobs.root, "podman", spec.JobID))

	// Assert
	if !os.IsNotExist(err) {
		t.Fatalf("attempt directory remains: %v", err)
	}
}

func TestPodmanRunFailureBeforeCreationAllowsNextJob(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{}), failRun: true}
	jobs := podmanTestFixture(t, runner)
	first := localJobSpec()
	if _, err := jobs.Create(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	jobs.wait.Wait()
	runner.failRun = false
	runner.started = make(chan struct{})
	next := localJobSpec()
	next.JobID, next.Item = "job-2-1", "job-2"

	// Act
	_, err := jobs.Create(context.Background(), next)

	// Assert
	if err != nil {
		t.Fatalf("next job: %v", err)
	}
}

func TestPodmanArgumentsRejectInvalidBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*PodmanConfig, *batch.JobSpec, *string)
	}{
		{"job identity", func(_ *PodmanConfig, s *batch.JobSpec, _ *string) { s.JobID = "../bad" }},
		{"item identity", func(_ *PodmanConfig, s *batch.JobSpec, _ *string) { s.Item = "../bad" }},
		{"relative socket", func(_ *PodmanConfig, _ *batch.JobSpec, p *string) { *p = "relative" }},
		{"socket mount injection", func(_ *PodmanConfig, _ *batch.JobSpec, p *string) { *p = "/tmp/a,b" }},
		{"zero memory", func(c *PodmanConfig, _ *batch.JobSpec, _ *string) { c.MemoryBytes = 0 }},
		{"zero pids", func(c *PodmanConfig, _ *batch.JobSpec, _ *string) { c.PidsLimit = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			cfg, spec, socket := podmanTestConfig(), localJobSpec(), "/tmp/private/objects.sock"
			tc.change(&cfg, &spec, &socket)

			// Act
			_, err := podmanRunArgs(cfg, spec, socket)

			// Assert
			if !errors.Is(err, batch.ErrInvalidSpec) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestPodmanCleanupRejectsRuntimeFailure(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", existsError: true}
	jobs := podmanTestFixture(t, runner)

	// Act
	err := jobs.removeOwnedContainer(context.Background(), "job-1-1", "owner")

	// Assert
	if err == nil {
		t.Fatal("runtime error accepted as absence")
	}
}

func TestPodmanCleanupRejectsInvalidIdentity(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})

	// Act
	err := jobs.removeOwnedContainer(context.Background(), "../unsafe", "owner")

	// Assert
	if err == nil {
		t.Fatal("invalid identity accepted")
	}
}

func TestPodmanCleanupRejectsCancelledContext(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// Act
	err := jobs.removeOwnedContainer(ctx, "job-1-1", "owner")

	// Assert
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanCleanupRejectsDirectorySymlink(t *testing.T) {
	// Arrange
	root := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}

	// Act
	err := removePodmanSocketDir(link)

	// Assert
	if err == nil {
		t.Fatal("symlink directory accepted")
	}
}

func TestPodmanCleanupRejectsSocketSymlink(t *testing.T) {
	// Arrange
	dir := t.TempDir()
	if err := os.Symlink("target", filepath.Join(dir, "objects.sock")); err != nil {
		t.Fatal(err)
	}

	// Act
	err := removePodmanSocketDir(dir)

	// Assert
	if err == nil {
		t.Fatal("symlink socket accepted")
	}
}

func TestPodmanCleanupRejectsUnexpectedDirectoryEntries(t *testing.T) {
	// Arrange
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "unexpected"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}

	// Act
	err := removePodmanSocketDir(dir)

	// Assert
	if err == nil {
		t.Fatal("nonempty attempt directory removed")
	}
}

func TestPodmanCleanupAcceptsMissingDirectory(t *testing.T) {
	// Arrange
	dir := filepath.Join(t.TempDir(), "missing")

	// Act
	err := removePodmanSocketDir(dir)

	// Assert
	if err != nil {
		t.Fatalf("missing directory: %v", err)
	}
}

func TestPodmanDeleteRejectsRunningAttempt(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{})}
	jobs := podmanTestFixture(t, runner)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	<-runner.started

	// Act
	err := jobs.Delete(context.Background(), spec.JobID)

	// Assert
	if !errors.Is(err, batch.ErrNotTerminal) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanGetRejectsMissingAttempt(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})

	// Act
	_, err := jobs.Get(context.Background(), "missing")

	// Assert
	if !errors.Is(err, batch.ErrNotFound) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanRealRunnerRejectsMissingExecutable(t *testing.T) {
	// Arrange
	objects, _, _ := localObjectsFixture(t)
	cfg := podmanTestConfig()
	cfg.PodmanBin = "/nonexistent/podman"

	// Act
	_, err := NewPodmanJobs(context.Background(), t.TempDir(), store.NewMemory(), objects, cfg)

	// Assert
	if err == nil {
		t.Fatal("missing Podman accepted")
	}
}

func TestPodmanConstructorRejectsInvalidConfig(t *testing.T) {
	// Arrange
	objects, _, _ := localObjectsFixture(t)
	cfg := podmanTestConfig()
	cfg.MemoryBytes = 0

	// Act
	_, err := newPodmanJobs(context.Background(), t.TempDir(), store.NewMemory(), objects, cfg, &fakePodmanRunner{rootless: "true"})

	// Assert
	if err == nil {
		t.Fatal("unbounded memory accepted")
	}
}

type failingPodmanList struct{ store.Store }

func (s failingPodmanList) List(context.Context, string) ([]string, error) {
	return nil, errors.New("list failed")
}

func TestPodmanConstructorPropagatesListError(t *testing.T) {
	// Arrange
	objects, _, _ := localObjectsFixture(t)
	state := failingPodmanList{Store: store.NewMemory()}

	// Act
	_, err := newPodmanJobs(context.Background(), t.TempDir(), state, objects, podmanTestConfig(), &fakePodmanRunner{rootless: "true"})

	// Assert
	if err == nil {
		t.Fatal("list failure ignored")
	}
}

func TestPodmanReconcileRejectsCorruptRecord(t *testing.T) {
	// Arrange
	objects, _, _ := localObjectsFixture(t)
	state := store.NewMemory()
	if _, err := state.Put(context.Background(), podmanAttemptPrefix+"job-1-1", []byte("not-json"), 0); err != nil {
		t.Fatal(err)
	}

	// Act
	_, err := newPodmanJobs(context.Background(), t.TempDir(), state, objects, podmanTestConfig(), &fakePodmanRunner{rootless: "true"})

	// Assert
	if !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanReconcilePreservesTerminalRecord(t *testing.T) {
	// Arrange
	root, state, objects, _ := savedPodmanAttempt(t, "terminal")
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owned-token"}

	// Act
	jobs, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)

	// Assert
	if runner.rmCalled {
		t.Fatal("terminal container was touched")
	}
}

func TestPodmanReconcileRetainsReservationReason(t *testing.T) {
	// Arrange
	root, state, objects, _ := savedPodmanAttempt(t, "reserving")
	jobs, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), &fakePodmanRunner{rootless: "true"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)

	// Act
	status, err := jobs.Get(context.Background(), "job-1-1")
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if status.Reason != "daemon restarted before container start" {
		t.Fatalf("reason = %q", status.Reason)
	}
}

func TestPodmanReconcileQuarantinesRuntimeFailure(t *testing.T) {
	// Arrange
	root, state, objects, _ := savedPodmanAttempt(t, "running")
	runner := &fakePodmanRunner{rootless: "true", existsError: true}

	// Act
	_, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)

	// Assert
	if !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanCreateRejectsClosedExecutor(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})
	jobs.Close()

	// Act
	_, err := jobs.Create(context.Background(), localJobSpec())

	// Assert
	if !errors.Is(err, batch.ErrQuota) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanCreatePropagatesStoreReadError(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})
	jobs.state = failingLocalStore{Store: jobs.state, failGet: true}

	// Act
	_, err := jobs.Create(context.Background(), localJobSpec())

	// Assert
	if err == nil {
		t.Fatal("store failure ignored")
	}
}

func TestPodmanCreatePropagatesStoreWriteError(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})
	jobs.state = failingLocalStore{Store: jobs.state, failPut: true}

	// Act
	_, err := jobs.Create(context.Background(), localJobSpec())

	// Assert
	if err == nil {
		t.Fatal("store failure ignored")
	}
}

func TestPodmanCancelRejectsMissingAttempt(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})

	// Act
	err := jobs.Cancel(context.Background(), "missing")

	// Assert
	if !errors.Is(err, batch.ErrNotFound) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanDeleteRejectsMissingAttempt(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})

	// Act
	err := jobs.Delete(context.Background(), "missing")

	// Assert
	if !errors.Is(err, batch.ErrNotFound) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanCleanupRejectsNonDirectory(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}

	// Act
	err := removePodmanSocketDir(path)

	// Assert
	if err == nil {
		t.Fatal("ordinary file accepted as directory")
	}
}

func TestPodmanCleanupPropagatesRemoveFailure(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owner", rmErr: errors.New("refused")}
	jobs := podmanTestFixture(t, runner)

	// Act
	err := jobs.removeOwnedContainer(context.Background(), "job-1-1", "owner")

	// Assert
	if err == nil {
		t.Fatal("remove failure ignored")
	}
}

func TestPodmanCleanupRequiresRemovalReadback(t *testing.T) {
	// Arrange
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owner", keepExists: true}
	jobs := podmanTestFixture(t, runner)

	// Act
	err := jobs.removeOwnedContainer(context.Background(), "job-1-1", "owner")

	// Assert
	if err == nil {
		t.Fatal("surviving container accepted")
	}
}

func TestPodmanDeleteRejectsQuarantinedAttempt(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})
	record := podmanRecord{State: "quarantined", Status: batch.JobStatus{JobID: "job-1-1"}}
	if err := jobs.writeRecord(context.Background(), record, 0); err != nil {
		t.Fatal(err)
	}

	// Act
	err := jobs.Delete(context.Background(), "job-1-1")

	// Assert
	if !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanCancelRejectsUnownedLiveAttempt(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})
	record := podmanRecord{State: "running", Status: batch.JobStatus{JobID: "job-1-1", State: batch.StateRunning}}
	if err := jobs.writeRecord(context.Background(), record, 0); err != nil {
		t.Fatal(err)
	}

	// Act
	err := jobs.Cancel(context.Background(), "job-1-1")

	// Assert
	if !errors.Is(err, ErrWorkerQuarantined) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanCancelTerminalAttemptIsNoOp(t *testing.T) {
	// Arrange
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})
	record := podmanRecord{State: "terminal", Status: batch.JobStatus{JobID: "job-1-1", State: batch.StateFailed}}
	if err := jobs.writeRecord(context.Background(), record, 0); err != nil {
		t.Fatal(err)
	}

	// Act
	err := jobs.Cancel(context.Background(), "job-1-1")

	// Assert
	if err != nil {
		t.Fatalf("error = %v", err)
	}
}

func TestPodmanCleanupRemovesImmutableContainerID(t *testing.T) {
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owner"}
	jobs := podmanTestFixture(t, runner)
	err := jobs.removeOwnedContainer(context.Background(), "job-1-1", "owner")
	if err != nil || runner.rmTarget != strings.Repeat("a", 64) {
		t.Fatalf("err=%v target=%q", err, runner.rmTarget)
	}
}

func TestPodmanCleanupChecksImmutableContainerIDAfterRemoval(t *testing.T) {
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owner"}
	jobs := podmanTestFixture(t, runner)
	err := jobs.removeOwnedContainer(context.Background(), "job-1-1", "owner")
	if err != nil || runner.lastIDExists != strings.Repeat("a", 64) {
		t.Fatalf("err=%v target=%q", err, runner.lastIDExists)
	}
}

func TestPodmanCleanupQuarantinesReboundName(t *testing.T) {
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "owner", rebindName: true}
	jobs := podmanTestFixture(t, runner)
	err := jobs.removeOwnedContainer(context.Background(), "job-1-1", "owner")
	if err == nil || !strings.Contains(err.Error(), "name conflict") || runner.rmTarget != strings.Repeat("a", 64) {
		t.Fatalf("err=%v target=%q", err, runner.rmTarget)
	}
}

func TestPodmanFailureRecordsDiagnosticPersistenceFailure(t *testing.T) {
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{}), failRun: true, existsOnFailure: true}
	jobs := podmanTestFixture(t, runner)
	jobs.objects.store = failedReadStore{jobs.objects.store}
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	jobs.wait.Wait()
	status, err := jobs.Get(context.Background(), spec.JobID)
	if err != nil || !strings.Contains(status.Reason, "diagnostic persistence failed") {
		t.Fatalf("status=%+v err=%v", status, err)
	}
}

func TestPodmanCleanupNeverRemovesReboundName(t *testing.T) {
	runner := &fakePodmanRunner{rootless: "true", exists: true, owner: "foreign"}
	jobs := podmanTestFixture(t, runner)
	err := jobs.removeOwnedContainer(context.Background(), "job-1-1", "owner")
	if err == nil || runner.rmCalled {
		t.Fatalf("err=%v removed=%v", err, runner.rmCalled)
	}
}

func podmanFailedEvidenceFixture(t *testing.T, authoritative []byte) (*Service, *PodmanJobs) {
	t.Helper()
	root := t.TempDir()
	statePath, artifactPath := filepath.Join(root, "state"), filepath.Join(root, "artifacts")
	state, err := store.NewFile(statePath, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	artifacts, err := store.NewFile(artifactPath, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if authoritative != nil {
		if _, err := artifacts.Put(context.Background(), credentials.AttemptPrefix("job-1", 1)+"logs/launcher.log", authoritative, 0); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	objects, err := NewLocalObjects(listener, artifacts, 16)
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakePodmanRunner{rootless: "true", started: make(chan struct{}), failRun: true, existsOnFailure: true, diagnostic: "Bearer sensitive-value token=secret-value password=hunter2 https://user:pass@example.com " + strings.Repeat("x", 40000)}
	jobs, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Create(context.Background(), localJobSpec()); err != nil {
		t.Fatal(err)
	}
	jobs.wait.Wait()
	jobs.Close()
	state, err = store.NewFile(statePath, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	artifacts, err = store.NewFile(artifactPath, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := newPodmanJobs(context.Background(), root, state, objects, podmanTestConfig(), &fakePodmanRunner{rootless: "true"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	return &Service{artifacts: artifacts}, reopened
}

func TestPodmanFailureRetainsRedactedBoundedEvidenceAcrossRestart(t *testing.T) {
	service, _ := podmanFailedEvidenceFixture(t, nil)
	result, err := service.InspectJobArtifact(context.Background(), &factoryv1.InspectJobArtifactRequest{Name: "items/job-1/attempts/1/artifacts/launcher-log"})
	if err != nil || len(result.GetContent()) > 32<<10 || !bytes.Contains(result.GetContent(), []byte("exit 125")) || bytes.Contains(result.GetContent(), []byte("sensitive-value")) || bytes.Contains(result.GetContent(), []byte("secret-value")) || bytes.Contains(result.GetContent(), []byte("hunter2")) || bytes.Contains(result.GetContent(), []byte("user:pass")) {
		t.Fatalf("invalid retained evidence: %v", err)
	}
}

func TestPodmanFailureRetainsExitReasonAcrossRestart(t *testing.T) {
	_, jobs := podmanFailedEvidenceFixture(t, nil)
	status, err := jobs.Get(context.Background(), localJobSpec().JobID)
	if err != nil || status.Reason != "container execution failed (exit 125)" {
		t.Fatalf("status=%+v err=%v", status, err)
	}
}

func TestPodmanFailurePreservesLauncherUpload(t *testing.T) {
	expected := []byte("authoritative launcher log")
	service, _ := podmanFailedEvidenceFixture(t, expected)
	result, err := service.InspectJobArtifact(context.Background(), &factoryv1.InspectJobArtifactRequest{Name: "items/job-1/attempts/1/artifacts/launcher-log"})
	if err != nil || !bytes.Equal(result.GetContent(), expected) {
		t.Fatalf("content=%q err=%v", result.GetContent(), err)
	}
}

func TestPodmanDiagnosticTruncatesOversizedOutput(t *testing.T) {
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})
	spec := localJobSpec()
	err := jobs.retainPodmanDiagnostic(spec, strings.Repeat("x ", 20000), 125)
	if err != nil {
		t.Fatal(err)
	}
	data, _, err := jobs.objects.store.Get(context.Background(), credentials.AttemptPrefix(spec.Item, spec.Epoch)+"logs/launcher.log")
	if err != nil || len(data) > 32<<10 {
		t.Fatalf("size=%d err=%v", len(data), err)
	}
}

func TestPodmanDiagnosticPropagatesArtifactReadFailure(t *testing.T) {
	jobs := podmanTestFixture(t, &fakePodmanRunner{rootless: "true"})
	jobs.objects.store = failedReadStore{jobs.objects.store}
	err := jobs.retainPodmanDiagnostic(localJobSpec(), "failure", 125)
	if err == nil {
		t.Fatal("read failure ignored")
	}
}
