package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func TestRestartQuarantinesWorkerWithoutContainment(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	scratch := filepath.Join(root, "jobs", "job-1-1")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	start, err := processStartTicks(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.NewFile(filepath.Join(root, "state"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	record := localAttemptRecord{State: "running", WorkerPID: cmd.Process.Pid, WorkerPGID: cmd.Process.Pid, StartTicks: start, BinaryMarker: "/bin/sleep", ScratchDir: scratch}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}

	// Act
	service, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	data, _, err = state.Get(context.Background(), localAttemptPrefix+"job-1-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	_, scratchErr := os.Stat(scratch)

	// Assert
	if record.State != "quarantined" || !strings.Contains(record.Reason, "daemon restarted") || scratchErr != nil {
		t.Fatalf("record=%+v scratch=%v", record, scratchErr)
	}
}

func TestRestartQuarantinesNestedWorkerGroup(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	scratch := filepath.Join(root, "jobs", "job-1-1")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", "setsid /bin/sleep 30 & echo $!; wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("missing descendant PID")
	}
	child, err := strconv.Atoi(scanner.Text())
	if err != nil || child <= 1 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("descendant PID: %q", scanner.Text())
	}
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	start, err := processStartTicks(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.NewFile(filepath.Join(root, "state"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	record := localAttemptRecord{State: "running", WorkerPID: cmd.Process.Pid, WorkerPGID: cmd.Process.Pid, StartTicks: start, BinaryMarker: "/bin/sh", ScratchDir: scratch}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	service, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err == nil {
		defer service.Close()
	}
	_, childErr := processStartTicks(child)
	_, scratchErr := os.Stat(scratch)
	// Assert
	if err != nil || childErr != nil || scratchErr != nil {
		t.Fatalf("service=%v child=%v scratch=%v", err, childErr, scratchErr)
	}
}

func TestRestartQuarantinesUnverifiedWorkerIdentity(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	scratch := filepath.Join(root, "jobs", "job-1-1")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	state, err := store.NewFile(filepath.Join(root, "state"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(localAttemptRecord{State: "running", ScratchDir: scratch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}

	// Act
	service, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err == nil {
		defer service.Close()
	}

	// Assert
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRestartDoesNotSignalReusedPID(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	scratch := filepath.Join(root, "jobs", "job-1-1")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	start, err := processStartTicks(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.NewFile(filepath.Join(root, "state"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	record := localAttemptRecord{State: "running", WorkerPID: cmd.Process.Pid, WorkerPGID: cmd.Process.Pid, StartTicks: start + 1, BinaryMarker: "/bin/sleep", ScratchDir: scratch}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}

	// Act
	service, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err == nil {
		defer service.Close()
	}

	// Assert
	_, aliveErr := processStartTicks(cmd.Process.Pid)
	if err != nil || aliveErr != nil {
		t.Fatalf("reconcile error=%v process error=%v", err, aliveErr)
	}
}

func localJobSpec() batch.JobSpec {
	return batch.JobSpec{
		JobID: "job-1-1", Item: "job-1", Epoch: 1, Kind: factoryv1.Attempt_KIND_WORK,
		MachineType: "local", BootDiskGB: 1, RunBound: time.Second * 10,
		Image: "example/worker@sha256:" + strings.Repeat("a", 64),
		Env:   map[string]string{batch.EnvRequestURL: "http://127.0.0.1/request", batch.EnvRequestSHA256: "digest", batch.EnvCredentialsURL: "http://127.0.0.1/credentials"},
	}
}

func localJobFixture(t *testing.T, script string, limit int64) (*LocalJobs, string) {
	t.Helper()
	root := privateTestDir(t)
	launcher := filepath.Join(privateTestDir(t), "launcher")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	jobs, err := NewLocalJobs(root, store.NewMemory(), store.NewMemory(), launcher, limit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)
	return jobs, root
}

type reservationCapture struct {
	store.Store
	first chan localAttemptRecord
}

func (s *reservationCapture) Put(ctx context.Context, name string, data []byte, generation int64) (int64, error) {
	if strings.HasPrefix(name, localAttemptPrefix) && generation == 0 {
		var record localAttemptRecord
		if err := json.Unmarshal(data, &record); err != nil {
			return 0, err
		}
		s.first <- record
	}
	return s.Store.Put(ctx, name, data, generation)
}

func TestLocalJobsPersistsLaunchingRecordBeforeWorkerStarts(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, `exit 1`, 1<<20)
	state := &reservationCapture{Store: jobs.state, first: make(chan localAttemptRecord, 1)}
	jobs.state = state
	spec := localJobSpec()

	// Act
	_, err := jobs.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	record := <-state.first

	// Assert
	if record.AttemptID != spec.JobID || record.State != "reserving" || record.StartedAt.IsZero() || record.WorkerPID != 0 || record.ScratchDir != filepath.Join(root, "jobs", spec.JobID) {
		t.Fatalf("invalid pre-spawn record: %+v", record)
	}
}

func waitLocalTerminal(t *testing.T, jobs *LocalJobs, id string) batch.JobStatus {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status, err := jobs.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if status.State.Terminal() {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("worker did not finish")
	return batch.JobStatus{}
}

func TestLocalJobsRunsAndCleansScratch(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, `echo executed > "$HOME/output"`, 1<<20)
	spec := localJobSpec()
	if _, err := jobs.artifacts.Put(context.Background(), "attempts/job-1/1/manifest.json", []byte(`{"epoch":1,"outcome":"succeeded"}`), 0); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"patch.diff", "test-result.json"} {
		if _, err := jobs.artifacts.Put(context.Background(), "attempts/job-1/1/"+name, []byte("fixture"), 0); err != nil {
			t.Fatal(err)
		}
	}

	// Act
	_, err := jobs.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	status := waitLocalTerminal(t, jobs, spec.JobID)
	_, scratchErr := os.Stat(filepath.Join(root, "jobs", spec.JobID))

	// Assert
	if status.State != batch.StateSucceeded || !os.IsNotExist(scratchErr) {
		t.Fatalf("status=%+v scratch=%v", status, scratchErr)
	}
}

func TestLocalJobsReportsWorkerFailure(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 7", 1<<20)
	spec := localJobSpec()

	// Act
	_, err := jobs.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	status := waitLocalTerminal(t, jobs, spec.JobID)

	// Assert
	if status.State != batch.StateFailed || !strings.Contains(status.Reason, "7") {
		t.Fatalf("status=%+v", status)
	}
}

func TestLocalJobsRejectsFullScratch(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 4)
	if err := os.MkdirAll(filepath.Join(root, "jobs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "jobs", "existing"), []byte("12345"), 0600); err != nil {
		t.Fatal(err)
	}

	// Act
	_, err := jobs.Create(context.Background(), localJobSpec())

	// Assert
	if !errors.Is(err, batch.ErrQuota) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLocalJobsStopsWorkerOverScratchBudget(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, `printf 12345 > "$HOME/output"; sleep 1; printf survived > "$HOME/../worker-survived"`, 4)
	spec := localJobSpec()

	// Act
	_, err := jobs.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	status := waitLocalTerminal(t, jobs, spec.JobID)
	_, scratchErr := os.Stat(filepath.Join(root, "jobs", spec.JobID))
	time.Sleep(1200 * time.Millisecond)
	_, survivorErr := os.Stat(filepath.Join(root, "jobs", "worker-survived"))

	// Assert
	if status.State != batch.StateFailed || !strings.Contains(status.Reason, "scratch budget exceeded") || !os.IsNotExist(scratchErr) || !os.IsNotExist(survivorErr) {
		t.Fatalf("status=%+v scratch=%v surviving worker=%v", status, scratchErr, survivorErr)
	}
}

func TestLocalJobsRejectsMissingWorkerManifest(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	spec := localJobSpec()

	// Act
	_, err := jobs.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	status := waitLocalTerminal(t, jobs, spec.JobID)

	// Assert
	if status.State != batch.StateFailed || !strings.Contains(status.Reason, "worker manifest") {
		t.Fatalf("status=%+v", status)
	}
}

func TestLocalJobsCancelsOwnedWorkerAndDeletesTerminalRecord(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "sleep 10", 1<<20)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	// Act
	cancelErr := jobs.Cancel(context.Background(), spec.JobID)
	terminal := waitLocalTerminal(t, jobs, spec.JobID)
	deleteErr := jobs.Delete(context.Background(), spec.JobID)
	_, getErr := jobs.Get(context.Background(), spec.JobID)
	// Assert
	if cancelErr != nil || !terminal.State.Terminal() || deleteErr != nil || !errors.Is(getErr, batch.ErrNotFound) {
		t.Fatalf("cancel=%v status=%v delete=%v get=%v", cancelErr, terminal, deleteErr, getErr)
	}
}

func TestLocalJobsRefusesDeleteOfLiveWorker(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "sleep 10", 1<<20)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	// Act
	err := jobs.Delete(context.Background(), spec.JobID)
	// Assert
	if !errors.Is(err, batch.ErrNotTerminal) {
		t.Fatalf("error=%v", err)
	}
}

func TestLocalJobsRefusesInvalidConfiguration(t *testing.T) {
	// Arrange
	state := store.NewMemory()
	// Act
	_, relative := NewLocalJobs("relative", state, state, "/tmp/launcher", 1)
	_, missing := NewLocalJobs(privateTestDir(t), state, state, "/tmp/missing", 1)
	// Assert
	if relative == nil || missing == nil {
		t.Fatalf("relative=%v missing=%v", relative, missing)
	}
}

func TestScratchBudgetRefusesSymlinks(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	if err := os.Symlink("/tmp", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	// Act
	err := checkScratchBudget(root, 100)
	// Assert
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("error=%v", err)
	}
}

func TestLocalJobsRejectsInvalidManifestOutcomes(t *testing.T) {
	cases := []struct{ name, manifest string }{
		{"bad json", "{"},
		{"wrong epoch", `{"epoch":2,"outcome":"succeeded"}`},
		{"unknown outcome", `{"epoch":1,"outcome":"unknown"}`},
		{"infrastructure failure", `{"epoch":1,"outcome":"infra_failure","reason":"fixture"}`},
		{"missing test result", `{"epoch":1,"outcome":"semantic_failure"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			jobs, _ := localJobFixture(t, "exit 0", 1<<20)
			if _, err := jobs.artifacts.Put(context.Background(), "attempts/job-1/1/manifest.json", []byte(tc.manifest), 0); err != nil {
				t.Fatal(err)
			}
			// Act
			err := jobs.verifyWorkerManifest(localJobSpec())
			// Assert
			if err == nil {
				t.Fatal("invalid result accepted")
			}
		})
	}
}

func TestLocalJobsRequiresPatchForSuccessfulWork(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	if _, err := jobs.artifacts.Put(context.Background(), "attempts/job-1/1/test-result.json", []byte("{}"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err := jobs.verifyResultArtifacts(localJobSpec(), "succeeded")
	// Assert
	if err == nil || !strings.Contains(err.Error(), "worker patch") {
		t.Fatalf("error=%v", err)
	}
}

func TestLocalJobsRefusesUnownedLiveWorker(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	if err := jobs.createRecord(context.Background(), "job-1-1", localAttemptRecord{Status: batch.JobStatus{State: batch.StateRunning}}); err != nil {
		t.Fatal(err)
	}
	// Act
	err := jobs.Cancel(context.Background(), "job-1-1")
	// Assert
	if err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Fatalf("error=%v", err)
	}
}

func TestLocalJobsRejectsCorruptWorkerRecord(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	if _, err := jobs.state.Put(context.Background(), localAttemptPrefix+"job-1-1", []byte("{"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := jobs.Get(context.Background(), "job-1-1")
	// Assert
	if err == nil {
		t.Fatal("corrupt record accepted")
	}
}

func TestLocalJobsPreservesExistingAttemptOnReplay(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "sleep 10", 1<<20)
	spec := localJobSpec()
	first, err := jobs.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	// Act
	replay, err := jobs.Create(context.Background(), spec)
	// Assert
	if err != nil || !replay.Existed || first.JobID != replay.JobID {
		t.Fatalf("first=%+v replay=%+v error=%v", first, replay, err)
	}
}

func TestLocalJobsRejectsConcurrentAttempt(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "sleep 10", 1<<20)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	spec.JobID = "job-1-2"
	// Act
	_, err := jobs.Create(context.Background(), spec)
	// Assert
	if !errors.Is(err, batch.ErrQuota) {
		t.Fatalf("error=%v", err)
	}
}

func TestLocalJobsRefusesCreationAfterClose(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	jobs.Close()
	// Act
	_, err := jobs.Create(context.Background(), localJobSpec())
	// Assert
	if err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("error=%v", err)
	}
}

func TestLocalJobsRejectsInvalidJobSpec(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	spec := localJobSpec()
	spec.Image = "not-pinned"
	// Act
	_, err := jobs.Create(context.Background(), spec)
	// Assert
	if !errors.Is(err, batch.ErrInvalidSpec) {
		t.Fatalf("error=%v", err)
	}
}

func TestWorkerFailureBeforeStartIsRetained(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	scratch := filepath.Join(root, "jobs", "job-1-1")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	if err := jobs.createRecord(context.Background(), "job-1-1", localAttemptRecord{}); err != nil {
		t.Fatal(err)
	}
	// Act
	jobs.failBeforeStart("job-1-1", localAttemptRecord{ScratchDir: scratch}, errors.New("start failed"))
	status, err := jobs.Get(context.Background(), "job-1-1")
	// Assert
	if err != nil || status.State != batch.StateFailed || !strings.Contains(status.Reason, "start failed") {
		t.Fatalf("status=%+v error=%v", status, err)
	}
}

func TestRestartRejectsSymlinkScratchRoot(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	if err := os.Symlink(privateTestDir(t), filepath.Join(root, "jobs")); err != nil {
		t.Fatal(err)
	}
	// Act
	err := removeAttemptScratch(root, filepath.Join(root, "jobs", "item"))
	// Assert
	if err == nil || !strings.Contains(err.Error(), "unsafe scratch") {
		t.Fatalf("error=%v", err)
	}
}

func TestRestartRejectsChangedWorkerExecutable(t *testing.T) {
	// Arrange
	record := localAttemptRecord{WorkerPID: os.Getpid(), WorkerPGID: syscall.Getpgrp(), BinaryMarker: "/missing/executable"}
	// Act
	err := verifyWorkerBinaryAndGroup(record)
	// Assert
	if err == nil || !strings.Contains(err.Error(), "executable changed") {
		t.Fatalf("error=%v", err)
	}
}

func TestWaitForWorkerGroupHonorsCancellation(t *testing.T) {
	// Arrange
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Act
	err := waitGroupGone(ctx, syscall.Getpgrp())
	// Assert
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v", err)
	}
}

func TestRestartRefusesCorruptAttemptRecord(t *testing.T) {
	// Arrange
	s := store.NewMemory()
	if _, err := s.Put(context.Background(), localAttemptPrefix+"job-1-1", []byte("{"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err := reconcileLocalAttempts(context.Background(), privateTestDir(t), s)
	// Assert
	if err == nil {
		t.Fatal("corrupt attempt accepted")
	}
}

func TestLocalJobsReportsPersistenceFailure(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	jobs.failures["job-1-1"] = errors.New("storage failed")
	// Act
	_, err := jobs.Get(context.Background(), "job-1-1")
	// Assert
	if err == nil || !strings.Contains(err.Error(), "storage failed") {
		t.Fatalf("error=%v", err)
	}
}

func TestLocalJobsRejectsBadUpdateRecord(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	if _, err := jobs.state.Put(context.Background(), localAttemptPrefix+"job-1-1", []byte("{"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err := jobs.updateRecord(context.Background(), "job-1-1", func(*localAttemptRecord) {})
	// Assert
	if err == nil {
		t.Fatal("corrupt record accepted")
	}
}

func TestLocalJobsRecordsUnpersistableCompletion(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	// Act
	jobs.finishWorker("missing", nil)
	_, err := jobs.Get(context.Background(), "missing")
	// Assert
	if err == nil || !strings.Contains(err.Error(), "persist worker status") {
		t.Fatalf("error=%v", err)
	}
}

type failingLocalStore struct {
	store.Store
	failGet bool
	failPut bool
}

func (s failingLocalStore) Get(ctx context.Context, name string) ([]byte, int64, error) {
	if s.failGet {
		return nil, 0, errors.New("read failed")
	}
	return s.Store.Get(ctx, name)
}
func (s failingLocalStore) Put(ctx context.Context, name string, data []byte, gen int64) (int64, error) {
	if s.failPut {
		return 0, errors.New("write failed")
	}
	return s.Store.Put(ctx, name, data, gen)
}

func TestLocalJobsPropagatesDurableStoreFailure(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	jobs.state = failingLocalStore{Store: jobs.state, failGet: true}
	// Act
	_, createErr := jobs.Create(context.Background(), localJobSpec())
	_, getErr := jobs.Get(context.Background(), "job-1-1")
	cancelErr := jobs.Cancel(context.Background(), "job-1-1")
	deleteErr := jobs.Delete(context.Background(), "job-1-1")
	// Assert
	if createErr == nil || getErr == nil || cancelErr == nil || deleteErr == nil {
		t.Fatalf("create=%v get=%v cancel=%v delete=%v", createErr, getErr, cancelErr, deleteErr)
	}
}

func TestLocalJobsCleansScratchWhenReservationWriteFails(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	jobs.state = failingLocalStore{Store: jobs.state, failPut: true}
	// Act
	_, err := jobs.Create(context.Background(), localJobSpec())
	_, scratchErr := os.Stat(filepath.Join(root, "jobs", "job-1-1"))
	// Assert
	if err == nil || !os.IsNotExist(scratchErr) {
		t.Fatalf("error=%v scratch=%v", err, scratchErr)
	}
}

func TestLocalJobsPropagatesArtifactFailures(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	jobs.artifacts = failingLocalStore{Store: jobs.artifacts, failGet: true}
	// Act
	err := jobs.retainLauncherLog(localJobSpec(), []byte("log"))
	// Assert
	if err == nil || !strings.Contains(err.Error(), "read failed") {
		t.Fatalf("error=%v", err)
	}
}

func TestReconcileRejectsInvalidOwnershipAndAcceptsTerminalRecord(t *testing.T) {
	// Arrange
	ctx := context.Background()
	s := store.NewMemory()
	terminal, err := json.Marshal(localAttemptRecord{State: "failed"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, localAttemptPrefix+"terminal", terminal, 0); err != nil {
		t.Fatal(err)
	}
	invalid, err := json.Marshal(localAttemptRecord{State: "running", ScratchDir: "/elsewhere"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, localAttemptPrefix+"active", invalid, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	terminalErr := reconcileLocalAttempt(ctx, privateTestDir(t), s, localAttemptPrefix+"terminal")
	invalidErr := reconcileLocalAttempt(ctx, privateTestDir(t), s, localAttemptPrefix+"active")
	// Assert
	if terminalErr != nil || invalidErr == nil {
		t.Fatalf("terminal=%v invalid=%v", terminalErr, invalidErr)
	}
}

func TestMissingWorkerGroupCanBeReconciled(t *testing.T) {
	// Arrange
	record := localAttemptRecord{WorkerPID: 2000000000, WorkerPGID: 2000000000, StartTicks: 1, BinaryMarker: "/bin/false"}
	// Act
	err := stopRecordedGroup(context.Background(), record)
	// Assert
	if err != nil {
		t.Fatalf("missing group: %v", err)
	}
}

func TestWorkerStartRejectsMissingProcess(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	// Act
	err := jobs.recordWorkerStart("job-1-1", 2000000000)
	// Assert
	if err == nil {
		t.Fatal("missing process accepted")
	}
}

func TestRemoveScratchAcceptsAlreadyMissingJobsDirectory(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	// Act
	err := removeAttemptScratch(root, filepath.Join(root, "jobs", "item"))
	// Assert
	if err != nil {
		t.Fatal(err)
	}
}

func TestBoundedLogTruncatesWithoutRejectingWrites(t *testing.T) {
	// Arrange
	log := &boundedLog{limit: 4}
	// Act
	n, err := log.Write([]byte("123456"))
	_, second := log.Write([]byte("ignored"))
	// Assert
	if err != nil || second != nil || n != 6 || string(log.Bytes()) != "1234" {
		t.Fatalf("n=%d err=%v second=%v log=%q", n, err, second, log.Bytes())
	}
}

func TestLocalJobsCancellingTerminalWorkerIsIdempotent(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 1", 1<<20)
	spec := localJobSpec()
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	waitLocalTerminal(t, jobs, spec.JobID)
	// Act
	err := jobs.Cancel(context.Background(), spec.JobID)
	// Assert
	if err != nil {
		t.Fatal(err)
	}
}

func TestLocalJobsRejectsUnwritableJobsRoot(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	if err := os.WriteFile(filepath.Join(root, "jobs"), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := jobs.Create(context.Background(), localJobSpec())
	// Assert
	if err == nil {
		t.Fatal("file accepted as jobs directory")
	}
}

func TestLocalJobsRejectsFailedStatusUpdate(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	if err := jobs.createRecord(context.Background(), "job-1-1", localAttemptRecord{}); err != nil {
		t.Fatal(err)
	}
	jobs.state = failingLocalStore{Store: jobs.state, failPut: true}
	// Act
	err := jobs.updateRecord(context.Background(), "job-1-1", func(r *localAttemptRecord) { r.State = "failed" })
	// Assert
	if err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("error=%v", err)
	}
}

func TestLocalJobsPropagatesLogWriteFailure(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	jobs.artifacts = failingLocalStore{Store: jobs.artifacts, failPut: true}
	// Act
	err := jobs.retainLauncherLog(localJobSpec(), []byte("log"))
	// Assert
	if err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("error=%v", err)
	}
}

func TestRestartQuarantinesUnverifiedBarrierReservation(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	scratch := filepath.Join(root, "jobs", "job-1-1")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	state, err := store.NewFile(filepath.Join(root, "state"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(localAttemptRecord{AttemptID: "job-1-1", State: "launching", StartBarrier: true, ScratchDir: scratch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}

	// Act
	service, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	jobs, err := NewLocalJobs(root, state, store.NewMemory(), localRunfile(t, "cmd/launcher/launcher_/launcher"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	status, statusErr := jobs.Get(context.Background(), "job-1-1")
	spec := localJobSpec()
	spec.JobID = "job-1-2"
	_, createErr := jobs.Create(context.Background(), spec)
	deleteErr := jobs.Delete(context.Background(), "job-1-1")
	_, scratchErr := os.Stat(scratch)

	// Assert
	if statusErr != nil || status.State != batch.StateFailed || !strings.Contains(status.Reason, "quarantined") || !errors.Is(createErr, batch.ErrQuota) || deleteErr == nil || scratchErr != nil {
		t.Fatalf("status=%+v statusErr=%v createErr=%v deleteErr=%v scratch=%v", status, statusErr, createErr, deleteErr, scratchErr)
	}
}

func TestRecoveryWithCgroupTeardown(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(strconv.FormatBool(fail), func(t *testing.T) {
			// Arrange
			root, base := privateTestDir(t), privateTestDir(t)
			id := "job-1-1"
			scratch := filepath.Join(root, "jobs", id)
			cgroup := filepath.Join(base, "factory-attempt-"+id)
			if err := os.MkdirAll(scratch, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(cgroup, "nested"), 0700); err != nil {
				t.Fatal(err)
			}
			state, err := store.NewFile(filepath.Join(root, "state"), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			record := localAttemptRecord{State: "running", ScratchDir: scratch, AttemptCgroup: cgroup}
			data, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := state.Put(context.Background(), localAttemptPrefix+id, data, 0); err != nil {
				t.Fatal(err)
			}
			terminate := func(_ context.Context, path string) error {
				if path != cgroup {
					return errors.New("wrong cgroup")
				}
				if fail {
					return errors.New("still populated")
				}
				return os.RemoveAll(path)
			}
			// Act
			err = reconcileLocalAttemptsWithCgroup(context.Background(), root, state, base, terminate)
			if err != nil {
				t.Fatal(err)
			}
			data, _, err = state.Get(context.Background(), localAttemptPrefix+id)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &record); err != nil {
				t.Fatal(err)
			}
			_, scratchErr := os.Stat(scratch)
			// Assert
			if fail && (record.State != "quarantined" || scratchErr != nil) {
				t.Fatalf("record=%+v scratch=%v", record, scratchErr)
			}
			if !fail && (record.State != "failed" || !errors.Is(scratchErr, os.ErrNotExist)) {
				t.Fatalf("record=%+v scratch=%v", record, scratchErr)
			}
		})
	}
}

func TestRestartQuarantinesLiveNestedProcessGroupOnReadOnlyCgroup(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	scratch := filepath.Join(root, "jobs", "job-1-1")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	worker := exec.Command("/bin/sh", "-c", "setsid /bin/sleep 30 & echo $!; wait")
	worker.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := worker.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		_ = worker.Process.Kill()
		_ = worker.Wait()
		t.Fatal("missing child PID")
	}
	child, err := strconv.Atoi(scanner.Text())
	if err != nil || child <= 1 {
		_ = worker.Process.Kill()
		_ = worker.Wait()
		t.Fatal("invalid child PID")
	}
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL); _ = worker.Process.Kill(); _ = worker.Wait() })
	other := exec.Command("/bin/sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	state, err := store.NewFile(filepath.Join(root, "state"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	record := localAttemptRecord{State: "running", ScratchDir: scratch}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	service, err := OpenLocalService(root, 1<<20, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	launcher := filepath.Join(privateTestDir(t), "launcher")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	jobs, err := NewLocalJobs(root, state, store.NewMemory(), launcher, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	status, statusErr := jobs.Get(context.Background(), "job-1-1")
	spec := localJobSpec()
	spec.JobID = "job-1-2"
	_, createErr := jobs.Create(context.Background(), spec)
	deleteErr := jobs.Delete(context.Background(), "job-1-1")
	_, scratchErr := os.Stat(scratch)
	_, otherErr := processStartTicks(other.Process.Pid)
	_, childErr := processStartTicks(child)
	// Assert
	if statusErr != nil || status.State != batch.StateFailed || !strings.Contains(status.Reason, "quarantined") || !errors.Is(createErr, batch.ErrQuota) || !errors.Is(deleteErr, ErrWorkerQuarantined) || scratchErr != nil || otherErr != nil || childErr != nil {
		t.Fatalf("status=%+v statusErr=%v create=%v delete=%v scratch=%v other=%v child=%v", status, statusErr, createErr, deleteErr, scratchErr, otherErr, childErr)
	}
}

func TestRecoveryQuarantinesUnownedCgroup(t *testing.T) {
	// Arrange
	root, base := privateTestDir(t), privateTestDir(t)
	state := store.NewMemory()
	record := localAttemptRecord{State: "running", ScratchDir: filepath.Join(root, "jobs", "job-1-1"), AttemptCgroup: filepath.Join(base, "other")}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}
	called := false
	terminate := func(context.Context, string) error { called = true; return nil }
	// Act
	err = reconcileLocalAttemptsWithCgroup(context.Background(), root, state, base, terminate)
	data, _, readErr := state.Get(context.Background(), localAttemptPrefix+"job-1-1")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if readErr = json.Unmarshal(data, &record); readErr != nil {
		t.Fatal(readErr)
	}
	// Assert
	if err != nil || called || record.State != "quarantined" {
		t.Fatalf("err=%v called=%v record=%+v", err, called, record)
	}
}

func TestStopRecordedGroupRefusesReusedIdentity(t *testing.T) {
	// Arrange
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	start, err := processStartTicks(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	record := localAttemptRecord{WorkerPID: cmd.Process.Pid, WorkerPGID: cmd.Process.Pid, StartTicks: start + 1, BinaryMarker: "/bin/sleep"}
	// Act
	err = stopRecordedGroup(context.Background(), record)
	// Assert
	if err == nil || !strings.Contains(err.Error(), "reused") {
		t.Fatalf("err=%v", err)
	}
}

func TestCleanupLocalAttemptPreservesScratchOnTerminationFailure(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	jobs := &LocalJobs{terminate: func(context.Context, string) error { return errors.New("still populated") }}
	record := localAttemptRecord{ScratchDir: root, AttemptCgroup: "/owned/cgroup"}
	// Act
	err := jobs.cleanupLocalAttempt(record)
	_, statErr := os.Stat(root)
	// Assert
	if err == nil || statErr != nil {
		t.Fatalf("cleanup=%v stat=%v", err, statErr)
	}
}

func TestReserveAttemptPersistsCgroup(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	jobs.cgroupBase = privateTestDir(t)
	// Act
	record, err := jobs.reserveLocalAttempt(context.Background(), localJobSpec())
	// Assert
	if err != nil || record.AttemptCgroup != filepath.Join(jobs.cgroupBase, "factory-attempt-job-1-1") {
		t.Fatalf("record=%+v err=%v", record, err)
	}
}

func TestReserveAttemptCleansScratchWhenCgroupExists(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	jobs.cgroupBase = privateTestDir(t)
	if err := os.Mkdir(filepath.Join(jobs.cgroupBase, "factory-attempt-job-1-1"), 0700); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := jobs.reserveLocalAttempt(context.Background(), localJobSpec())
	_, scratchErr := os.Stat(filepath.Join(root, "jobs", "job-1-1"))
	// Assert
	if err == nil || !errors.Is(scratchErr, os.ErrNotExist) {
		t.Fatalf("err=%v scratch=%v", err, scratchErr)
	}
}

func TestQuarantineWorkerPersistsFailure(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	if err := jobs.createRecord(context.Background(), "job-1-1", localAttemptRecord{State: "running"}); err != nil {
		t.Fatal(err)
	}
	// Act
	jobs.quarantineWorker("job-1-1", errors.New("cannot terminate"))
	status, err := jobs.Get(context.Background(), "job-1-1")
	// Assert
	if err != nil || status.State != batch.StateFailed || !strings.Contains(status.Reason, "quarantined") {
		t.Fatalf("status=%+v err=%v", status, err)
	}
}

func TestQuarantineWorkerRecordsPersistenceFailure(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	// Act
	jobs.quarantineWorker("missing", errors.New("cannot terminate"))
	_, err := jobs.Get(context.Background(), "missing")
	// Assert
	if err == nil || !strings.Contains(err.Error(), "persist worker") {
		t.Fatalf("err=%v", err)
	}
}

func TestFailedStartQuarantinesWhenCgroupCleanupFails(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	jobs.terminate = func(context.Context, string) error { return errors.New("cannot terminate") }
	record := localAttemptRecord{State: "launching", ScratchDir: root, AttemptCgroup: "/test/cgroup"}
	if err := jobs.createRecord(context.Background(), "job-1-1", record); err != nil {
		t.Fatal(err)
	}
	// Act
	jobs.failBeforeStart("job-1-1", record, errors.New("start failed"))
	status, err := jobs.Get(context.Background(), "job-1-1")
	// Assert
	if err != nil || status.State != batch.StateFailed || !strings.Contains(status.Reason, "quarantined") {
		t.Fatalf("status=%+v err=%v", status, err)
	}
}

func TestReconcileLegacyReservationWithMissingGroup(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	scratch := filepath.Join(root, "jobs", "job-1-1")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	state := store.NewMemory()
	record := localAttemptRecord{State: "launching", ScratchDir: scratch, WorkerPID: 2000000000, WorkerPGID: 2000000000, StartTicks: 1, BinaryMarker: "/bin/false"}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err = reconcileLocalAttemptWithCgroup(context.Background(), root, state, localAttemptPrefix+"job-1-1", "", nil)
	data, _, readErr := state.Get(context.Background(), localAttemptPrefix+"job-1-1")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if readErr = json.Unmarshal(data, &record); readErr != nil {
		t.Fatal(readErr)
	}
	_, scratchErr := os.Stat(scratch)
	// Assert
	if err != nil || record.State != "failed" || !errors.Is(scratchErr, os.ErrNotExist) {
		t.Fatalf("err=%v record=%+v scratch=%v", err, record, scratchErr)
	}
}

func TestRecoveryQuarantinesSymlinkCgroup(t *testing.T) {
	// Arrange
	root, base := privateTestDir(t), privateTestDir(t)
	state := store.NewMemory()
	path := filepath.Join(base, "factory-attempt-job-1-1")
	if err := os.Symlink(privateTestDir(t), path); err != nil {
		t.Fatal(err)
	}
	record := localAttemptRecord{State: "running", ScratchDir: filepath.Join(root, "jobs", "job-1-1"), AttemptCgroup: path}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}
	called := false
	// Act
	err = reconcileLocalAttemptsWithCgroup(context.Background(), root, state, base, func(context.Context, string) error { called = true; return nil })
	data, _, readErr := state.Get(context.Background(), localAttemptPrefix+"job-1-1")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	// Assert
	if err != nil || called || record.State != "quarantined" {
		t.Fatalf("err=%v called=%v record=%+v", err, called, record)
	}
}

func TestReserveCgroupCleansUpAfterStoreFailure(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	jobs.cgroupBase = privateTestDir(t)
	jobs.state = failingLocalStore{Store: jobs.state, failPut: true}
	jobs.terminate = func(_ context.Context, path string) error { return os.Remove(path) }
	// Act
	_, err := jobs.reserveLocalAttempt(context.Background(), localJobSpec())
	_, scratchErr := os.Stat(filepath.Join(root, "jobs", "job-1-1"))
	_, cgroupErr := os.Stat(filepath.Join(jobs.cgroupBase, "factory-attempt-job-1-1"))
	// Assert
	if err == nil || !errors.Is(scratchErr, os.ErrNotExist) || !errors.Is(cgroupErr, os.ErrNotExist) {
		t.Fatalf("err=%v scratch=%v cgroup=%v", err, scratchErr, cgroupErr)
	}
}

func TestRecoveryRejectsMissingAttemptRecord(t *testing.T) {
	// Arrange
	state := store.NewMemory()
	// Act
	err := reconcileLocalAttemptWithCgroup(context.Background(), privateTestDir(t), state, "local-attempts/missing", "", nil)
	// Assert
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("err=%v", err)
	}
}

func TestStopRecordedGroupTerminatesVerifiedWorker(t *testing.T) {
	// Arrange
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	start, err := processStartTicks(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	record := localAttemptRecord{WorkerPID: cmd.Process.Pid, WorkerPGID: cmd.Process.Pid, StartTicks: start, BinaryMarker: "/bin/sleep"}
	// Act
	err = stopRecordedGroup(context.Background(), record)
	// Assert
	if err != nil {
		t.Fatalf("stop worker: %v", err)
	}
}

func TestWaitGroupGoneHonorsCancellation(t *testing.T) {
	// Arrange
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Act
	err := waitGroupGone(ctx, cmd.Process.Pid)
	// Assert
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
}

func TestRecoveryQuarantinesWhenScratchParentIsUnsafe(t *testing.T) {
	// Arrange
	root, base := privateTestDir(t), privateTestDir(t)
	if err := os.WriteFile(filepath.Join(root, "jobs"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	state := store.NewMemory()
	path := filepath.Join(base, "factory-attempt-job-1-1")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	record := localAttemptRecord{State: "running", ScratchDir: filepath.Join(root, "jobs", "job-1-1"), AttemptCgroup: path}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err = reconcileLocalAttemptsWithCgroup(context.Background(), root, state, base, func(_ context.Context, p string) error { return os.Remove(p) })
	data, _, readErr := state.Get(context.Background(), localAttemptPrefix+"job-1-1")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	// Assert
	if err != nil || record.State != "quarantined" {
		t.Fatalf("err=%v record=%+v", err, record)
	}
}

func TestQuarantineCheckRejectsCorruptRecord(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	if _, err := jobs.state.Put(context.Background(), localAttemptPrefix+"bad", []byte("{"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err := jobs.checkQuarantine(context.Background())
	// Assert
	if err == nil {
		t.Fatal("corrupt record accepted")
	}
}

func TestQuarantineCheckPropagatesReadFailure(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	if err := jobs.createRecord(context.Background(), "job-1-1", localAttemptRecord{State: "running"}); err != nil {
		t.Fatal(err)
	}
	jobs.state = failingLocalStore{Store: jobs.state, failGet: true}
	// Act
	err := jobs.checkQuarantine(context.Background())
	// Assert
	if err == nil || !strings.Contains(err.Error(), "read failed") {
		t.Fatalf("err=%v", err)
	}
}

func TestCreateRejectsInvalidLocalAttemptID(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	spec := localJobSpec()
	spec.JobID = strings.Repeat("a", 81)
	// Act
	_, err := jobs.Create(context.Background(), spec)
	// Assert
	if err == nil {
		t.Fatal("invalid job ID accepted")
	}
}

func TestReserveAttemptRejectsExistingScratch(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	if err := os.MkdirAll(filepath.Join(root, "jobs", "job-1-1"), 0700); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := jobs.reserveLocalAttempt(context.Background(), localJobSpec())
	// Assert
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("err=%v", err)
	}
}

func TestRecoveryRejectsInvalidLegacyWorkerIdentity(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	state := store.NewMemory()
	record := localAttemptRecord{State: "launching", ScratchDir: filepath.Join(root, "jobs", "job-1-1")}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err = reconcileLocalAttemptWithCgroup(context.Background(), root, state, localAttemptPrefix+"job-1-1", "", nil)
	// Assert
	if err == nil {
		t.Fatal("unverified worker accepted")
	}
}

func TestReserveAttemptRejectsUnusableJobsDirectory(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	if err := os.WriteFile(filepath.Join(root, "jobs"), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := jobs.reserveLocalAttempt(context.Background(), localJobSpec())
	// Assert
	if err == nil {
		t.Fatal("file accepted as jobs directory")
	}
}

func TestQuarantineWriteFailureKeepsAdmissionClosed(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	if err := jobs.createRecord(context.Background(), "job-1-1", localAttemptRecord{State: "running"}); err != nil {
		t.Fatal(err)
	}
	jobs.state = failingLocalStore{Store: jobs.state, failPut: true}
	// Act
	jobs.quarantineWorker("job-1-1", errors.New("containment failed"))
	spec := localJobSpec()
	spec.JobID = "job-1-2"
	_, err := jobs.Create(context.Background(), spec)
	// Assert
	if !errors.Is(err, batch.ErrQuota) {
		t.Fatalf("admission=%v", err)
	}
}

func TestRestartRecoversDurablePrelaunchReservation(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	scratch := filepath.Join(root, "jobs", "job-1-1")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	state := store.NewMemory()
	record := localAttemptRecord{State: "reserving", ScratchDir: scratch, StartBarrier: true}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err = reconcileLocalAttemptsWithCgroup(context.Background(), root, state, "", nil)
	data, _, readErr := state.Get(context.Background(), localAttemptPrefix+"job-1-1")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	_, scratchErr := os.Stat(scratch)
	// Assert
	if err != nil || record.State != "failed" || !errors.Is(scratchErr, os.ErrNotExist) {
		t.Fatalf("err=%v record=%+v scratch=%v", err, record, scratchErr)
	}
}

type reservationOrderStore struct {
	store.Store
	root     string
	observed bool
}

func (s *reservationOrderStore) Put(ctx context.Context, name string, data []byte, generation int64) (int64, error) {
	if name == localAttemptPrefix+"job-1-1" && generation == 0 {
		var record localAttemptRecord
		if err := json.Unmarshal(data, &record); err != nil {
			return 0, err
		}
		_, err := os.Stat(filepath.Join(s.root, "jobs", "job-1-1"))
		s.observed = record.State == "reserving" && errors.Is(err, os.ErrNotExist)
	}
	return s.Store.Put(ctx, name, data, generation)
}

func TestReservationOwnershipPrecedesScratchAllocation(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	state := &reservationOrderStore{Store: jobs.state, root: root}
	jobs.state = state
	// Act
	_, err := jobs.reserveLocalAttempt(context.Background(), localJobSpec())
	// Assert
	if err != nil || !state.observed {
		t.Fatalf("err=%v durable-before-allocation=%v", err, state.observed)
	}
}

func TestRestartRecoversReservedCgroupAndPreservesOtherProcess(t *testing.T) {
	// Arrange
	root, base := privateTestDir(t), privateTestDir(t)
	id := "job-1-1"
	scratch := filepath.Join(root, "jobs", id)
	cgroup := filepath.Join(base, "factory-attempt-"+id)
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cgroup, 0700); err != nil {
		t.Fatal(err)
	}
	other := exec.Command("/bin/sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	state := store.NewMemory()
	record := localAttemptRecord{State: "reserving", ScratchDir: scratch, AttemptCgroup: cgroup}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+id, data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err = reconcileLocalAttemptsWithCgroup(context.Background(), root, state, base, nil)
	_, cgErr := os.Stat(cgroup)
	_, scratchErr := os.Stat(scratch)
	_, otherErr := processStartTicks(other.Process.Pid)
	// Assert
	if err != nil || !errors.Is(cgErr, os.ErrNotExist) || !errors.Is(scratchErr, os.ErrNotExist) || otherErr != nil {
		t.Fatalf("err=%v cgroup=%v scratch=%v unrelated=%v", err, cgErr, scratchErr, otherErr)
	}
}

func TestReservationRollbackRemovesAllocationsAndRecord(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	scratch, cgroup := filepath.Join(root, "scratch"), filepath.Join(root, "cgroup")
	for _, path := range []string{scratch, cgroup} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := jobs.createRecord(context.Background(), "job-1-1", localAttemptRecord{State: "reserving"}); err != nil {
		t.Fatal(err)
	}
	// Act
	err := jobs.abortReservation(context.Background(), "job-1-1", errors.New("allocation failed"), scratch, cgroup)
	_, _, getErr := jobs.state.Get(context.Background(), localAttemptPrefix+"job-1-1")
	_, scratchErr := os.Stat(scratch)
	// Assert
	if err == nil || !errors.Is(getErr, store.ErrNotFound) || !errors.Is(scratchErr, os.ErrNotExist) {
		t.Fatalf("err=%v get=%v scratch=%v", err, getErr, scratchErr)
	}
}

func TestReservationRollbackFailureHoldsAdmission(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	cgroup := filepath.Join(root, "cgroup")
	if err := os.Mkdir(cgroup, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgroup, "occupied"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	rollbackErr := jobs.abortReservation(context.Background(), "job-1-1", errors.New("allocation failed"), "", cgroup)
	spec := localJobSpec()
	spec.JobID = "job-1-2"
	_, createErr := jobs.Create(context.Background(), spec)
	// Assert
	if rollbackErr == nil || !errors.Is(createErr, batch.ErrQuota) {
		t.Fatalf("rollback=%v create=%v", rollbackErr, createErr)
	}
}

func TestRecoveryQuarantinesUnsafeReservationCgroup(t *testing.T) {
	// Arrange
	root, base := privateTestDir(t), privateTestDir(t)
	id := "job-1-1"
	path := filepath.Join(base, "factory-attempt-"+id)
	if err := os.Symlink(privateTestDir(t), path); err != nil {
		t.Fatal(err)
	}
	state := store.NewMemory()
	record := localAttemptRecord{State: "reserving", ScratchDir: filepath.Join(root, "jobs", id), AttemptCgroup: path}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+id, data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err = reconcileLocalAttemptsWithCgroup(context.Background(), root, state, base, nil)
	data, _, readErr := state.Get(context.Background(), localAttemptPrefix+id)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	// Assert
	if err != nil || record.State != "quarantined" {
		t.Fatalf("err=%v record=%+v", err, record)
	}
}

func TestReservationCgroupMissingIsSafe(t *testing.T) {
	// Arrange
	base := privateTestDir(t)
	// Act
	err := removeReservationCgroup(localAttemptPrefix+"job-1-1", base, filepath.Join(base, "factory-attempt-job-1-1"))
	// Assert
	if err != nil {
		t.Fatal(err)
	}
}

func TestReservationCgroupOutsideBaseRejected(t *testing.T) {
	// Arrange
	base := privateTestDir(t)
	// Act
	err := removeReservationCgroup(localAttemptPrefix+"job-1-1", base, filepath.Join(base, "wrong"))
	// Assert
	if err == nil {
		t.Fatal("unowned cgroup accepted")
	}
}

func TestPrelaunchRecoveryQuarantinesUnsafeScratch(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	if err := os.WriteFile(filepath.Join(root, "jobs"), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	state := store.NewMemory()
	record := localAttemptRecord{State: "reserving", ScratchDir: filepath.Join(root, "jobs", "job-1-1")}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), localAttemptPrefix+"job-1-1", data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err = reconcileLocalAttemptsWithCgroup(context.Background(), root, state, "", nil)
	data, _, readErr := state.Get(context.Background(), localAttemptPrefix+"job-1-1")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	// Assert
	if err != nil || record.State != "quarantined" {
		t.Fatalf("err=%v record=%+v", err, record)
	}
}

func TestReservationPathCheckReportsInaccessibleParent(t *testing.T) {
	// Arrange
	parent := filepath.Join(privateTestDir(t), "file")
	if err := os.WriteFile(parent, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	err := ensureReservationPathsFree(filepath.Join(parent, "child"))
	// Assert
	if err == nil {
		t.Fatal("invalid parent accepted")
	}
}

func TestReservationRollbackPropagatesRecordReadFailure(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	jobs.state = failingLocalStore{Store: jobs.state, failGet: true}
	// Act
	err := jobs.abortReservation(context.Background(), "job-1-1", errors.New("allocation failed"), "", "")
	// Assert
	if err == nil || !strings.Contains(err.Error(), "read failed") {
		t.Fatalf("err=%v", err)
	}
}

type failReservationTransition struct{ store.Store }

func (s failReservationTransition) Put(ctx context.Context, name string, data []byte, generation int64) (int64, error) {
	if generation > 0 {
		return 0, errors.New("transition failed")
	}
	return s.Store.Put(ctx, name, data, generation)
}

func TestReservationTransitionFailureRollsBack(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	jobs.cgroupBase = privateTestDir(t)
	jobs.state = failReservationTransition{Store: jobs.state}
	// Act
	_, err := jobs.reserveLocalAttempt(context.Background(), localJobSpec())
	_, scratchErr := os.Stat(filepath.Join(root, "jobs", "job-1-1"))
	// Assert
	if err == nil || !errors.Is(scratchErr, os.ErrNotExist) {
		t.Fatalf("err=%v scratch=%v", err, scratchErr)
	}
}

func TestReservationCleanupFailurePersistsQuarantine(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 0", 1<<20)
	cgroup := filepath.Join(root, "cgroup")
	if err := os.Mkdir(cgroup, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgroup, "occupied"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	record := localAttemptRecord{State: "reserving", Status: batch.JobStatus{State: batch.StateQueued}}
	if err := jobs.createRecord(context.Background(), "job-1-1", record); err != nil {
		t.Fatal(err)
	}
	// Act
	rollbackErr := jobs.abortReservation(context.Background(), "job-1-1", errors.New("allocation failed"), "", cgroup)
	status, err := jobs.Get(context.Background(), "job-1-1")
	// Assert
	if rollbackErr == nil || err != nil || status.State != batch.StateFailed || !strings.Contains(status.Reason, "quarantined") {
		t.Fatalf("rollback=%v status=%+v err=%v", rollbackErr, status, err)
	}
}

type failReservationDelete struct{ store.Store }

func (s failReservationDelete) Delete(context.Context, string, int64) error {
	return errors.New("delete failed")
}

func TestReservationDeleteFailurePersistsQuarantine(t *testing.T) {
	// Arrange
	jobs, _ := localJobFixture(t, "exit 0", 1<<20)
	if err := jobs.createRecord(context.Background(), "job-1-1", localAttemptRecord{State: "reserving", Status: batch.JobStatus{State: batch.StateQueued}}); err != nil {
		t.Fatal(err)
	}
	jobs.state = failReservationDelete{Store: jobs.state}
	// Act
	err := jobs.abortReservation(context.Background(), "job-1-1", errors.New("allocation failed"), "", "")
	status, statusErr := jobs.Get(context.Background(), "job-1-1")
	// Assert
	if err == nil || statusErr != nil || status.State != batch.StateFailed {
		t.Fatalf("err=%v status=%+v statusErr=%v", err, status, statusErr)
	}
}

type cancelAfterReservationStore struct {
	store.Store
	cancel context.CancelFunc
}

func (s cancelAfterReservationStore) Get(ctx context.Context, name string) ([]byte, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	return s.Store.Get(ctx, name)
}

func (s cancelAfterReservationStore) Put(ctx context.Context, name string, data []byte, generation int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	next, err := s.Store.Put(ctx, name, data, generation)
	if err == nil && generation == 0 && strings.HasPrefix(name, localAttemptPrefix) {
		s.cancel()
	}
	return next, err
}

func (s cancelAfterReservationStore) Delete(ctx context.Context, name string, generation int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.Delete(ctx, name, generation)
}

func TestCanceledReservationRetiresAndAllowsAdmission(t *testing.T) {
	// Arrange
	jobs, root := localJobFixture(t, "exit 1", 1<<20)
	ctx, cancel := context.WithCancel(context.Background())
	state := cancelAfterReservationStore{Store: jobs.state, cancel: cancel}
	jobs.state = state
	spec := localJobSpec()
	// Act
	_, firstErr := jobs.Create(ctx, spec)
	_, _, recordErr := state.Get(context.Background(), localAttemptPrefix+spec.JobID)
	_, scratchErr := os.Stat(filepath.Join(root, "jobs", spec.JobID))
	jobs.state = state.Store
	ref, retryErr := jobs.Create(context.Background(), spec)
	// Assert
	if !errors.Is(firstErr, context.Canceled) || !errors.Is(recordErr, store.ErrNotFound) || !errors.Is(scratchErr, os.ErrNotExist) || retryErr != nil || ref.Existed {
		t.Fatalf("first=%v record=%v scratch=%v retry=%+v err=%v", firstErr, recordErr, scratchErr, ref, retryErr)
	}
}

func TestWriteFailedAttemptPreservesGenerationFence(t *testing.T) {
	// Arrange
	ctx := context.Background()
	state := store.NewMemory()
	name := localAttemptPrefix + "job-1-1"
	record := localAttemptRecord{State: "running"}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := state.Put(ctx, name, data, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(ctx, name, data, generation); err != nil {
		t.Fatal(err)
	}
	// Act
	err = writeFailedAttempt(ctx, state, name, generation, record, "failed", "interrupted")
	// Assert
	if !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatalf("stale generation accepted: %v", err)
	}
}
