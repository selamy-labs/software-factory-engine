package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const localAttemptPrefix = "local-attempts/"

var localAttemptID = regexp.MustCompile(`^[a-z0-9-]{1,80}$`)

// ErrWorkerQuarantined prevents deleting an attempt with unverified containment.
var ErrWorkerQuarantined = errors.New("core: worker containment is quarantined")

// localAttemptRecord is the persisted ownership evidence for a local worker.
type localAttemptRecord struct {
	AttemptID     string          `json:"attempt_id,omitempty"`
	State         string          `json:"state"`
	WorkerPID     int             `json:"worker_pid"`
	WorkerPGID    int             `json:"worker_pgid"`
	StartTicks    uint64          `json:"start_ticks"`
	StartedAt     time.Time       `json:"started_at"`
	BinaryMarker  string          `json:"binary_marker"`
	ScratchDir    string          `json:"scratch_dir"`
	Reason        string          `json:"reason,omitempty"`
	Status        batch.JobStatus `json:"status"`
	StartBarrier  bool            `json:"start_barrier,omitempty"`
	AttemptCgroup string          `json:"attempt_cgroup,omitempty"`
}

// reconcileLocalAttempts quarantines ambiguous workers and removes scratch only
// after the owned cgroup subtree is removed.
func reconcileLocalAttempts(ctx context.Context, root string, state store.Store) error {
	return reconcileLocalAttemptsWithCgroup(ctx, root, state, procrun.DetectCgroupBase(), procrun.TerminateAndRemoveCgroup)
}

type cgroupTerminator func(context.Context, string) error

func reconcileLocalAttemptsWithCgroup(ctx context.Context, root string, state store.Store, base string, terminate cgroupTerminator) error {
	names, err := state.List(ctx, localAttemptPrefix)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := reconcileLocalAttemptWithCgroup(ctx, root, state, name, base, terminate); err != nil {
			return fmt.Errorf("core: reconcile %s: %w", name, err)
		}
	}
	return nil
}

func reconcileLocalAttempt(ctx context.Context, root string, state store.Store, name string) error {
	return reconcileLocalAttemptWithCgroup(ctx, root, state, name, procrun.DetectCgroupBase(), procrun.TerminateAndRemoveCgroup)
}

func reconcileLocalAttemptWithCgroup(ctx context.Context, root string, state store.Store, name, base string, terminate cgroupTerminator) error {
	data, generation, err := state.Get(ctx, name)
	if err != nil {
		return err
	}
	var record localAttemptRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return err
	}
	if localAttemptTerminal(record.State) {
		return nil
	}
	id := strings.TrimPrefix(name, localAttemptPrefix)
	if !validAttemptScratch(root, id, record.ScratchDir) {
		return errors.New("invalid scratch ownership record")
	}
	if record.State == "reserving" {
		return reconcileReservation(ctx, root, state, name, base, generation, record)
	}
	if record.AttemptCgroup != "" {
		return reconcileCgroupAttempt(ctx, root, state, name, base, id, generation, record, terminate)
	}
	if needsWorkerQuarantine(record) {
		return quarantineAttempt(ctx, state, name, generation, record, "daemon restarted without verified worker containment; scratch quarantined")
	}
	if err := cleanupInterruptedAttempt(ctx, root, record); err != nil {
		return err
	}
	return writeFailedAttempt(ctx, state, name, generation, record, "failed", "daemon restarted while attempt was in flight")
}

// A reserving record is written before allocation and before any launcher starts.
func reconcileReservation(ctx context.Context, root string, state store.Store, name, base string, generation int64, record localAttemptRecord) error {
	if err := removeReservationCgroup(name, base, record.AttemptCgroup); err != nil {
		return quarantineAttempt(ctx, state, name, generation, record, "reservation cgroup cleanup failed; scratch quarantined: "+err.Error())
	}
	if err := removeAttemptScratch(root, record.ScratchDir); err != nil {
		return quarantineAttempt(ctx, state, name, generation, record, "reservation scratch cleanup failed; scratch quarantined")
	}
	return writeFailedAttempt(ctx, state, name, generation, record, "failed", "daemon restarted before launcher start")
}

func removeReservationCgroup(name, base, cgroup string) error {
	if cgroup == "" {
		return nil
	}
	id := strings.TrimPrefix(name, localAttemptPrefix)
	if base == "" || !filepath.IsAbs(base) || cgroup != filepath.Join(base, "factory-attempt-"+id) {
		return errors.New("unverified cgroup")
	}
	info, err := os.Lstat(cgroup)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("unsafe cgroup")
	}
	return os.Remove(cgroup)
}

func needsWorkerQuarantine(record localAttemptRecord) bool {
	return (record.State == "launching" && record.StartBarrier) || record.State == "running"
}

func validAttemptScratch(root, id, scratch string) bool {
	return localAttemptID.MatchString(id) && scratch == filepath.Join(root, "jobs", id)
}

func localAttemptTerminal(state string) bool {
	return state == "succeeded" || state == "failed" || state == "cancelled" || state == "quarantined"
}

func reconcileCgroupAttempt(ctx context.Context, root string, state store.Store, name, base, id string, generation int64, record localAttemptRecord, terminate cgroupTerminator) error {
	if base == "" || !filepath.IsAbs(base) || record.AttemptCgroup != filepath.Join(base, "factory-attempt-"+id) {
		return quarantineAttempt(ctx, state, name, generation, record, "invalid or unavailable cgroup ownership; scratch quarantined")
	}
	info, statErr := os.Lstat(record.AttemptCgroup)
	if statErr == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
		return quarantineAttempt(ctx, state, name, generation, record, "unsafe cgroup ownership; scratch quarantined")
	}
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if err := terminate(ctx, record.AttemptCgroup); err != nil {
		return quarantineAttempt(ctx, state, name, generation, record, "cgroup cleanup failed; scratch quarantined: "+err.Error())
	}
	if err := removeAttemptScratch(root, record.ScratchDir); err != nil {
		return quarantineAttempt(ctx, state, name, generation, record, "scratch cleanup failed; scratch quarantined: "+err.Error())
	}
	return writeFailedAttempt(ctx, state, name, generation, record, "failed", "daemon restarted while attempt was in flight")
}

func quarantineAttempt(ctx context.Context, state store.Store, name string, generation int64, record localAttemptRecord, reason string) error {
	return writeFailedAttempt(ctx, state, name, generation, record, "quarantined", reason)
}

func writeFailedAttempt(ctx context.Context, state store.Store, name string, generation int64, record localAttemptRecord, terminalState, reason string) error {
	record.State, record.Reason = terminalState, reason
	record.Status.State, record.Status.Reason, record.Status.EndTime = batch.StateFailed, reason, time.Now()
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = state.Put(ctx, name, data, generation)
	return err
}

func cleanupInterruptedAttempt(ctx context.Context, root string, record localAttemptRecord) error {
	if err := stopRecordedGroup(ctx, record); err != nil {
		return err
	}
	return removeAttemptScratch(root, record.ScratchDir)
}

func removeAttemptScratch(root, scratch string) error {
	jobs := filepath.Join(root, "jobs")
	info, err := os.Lstat(jobs)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("unsafe scratch parent")
	}
	return os.RemoveAll(scratch)
}

func stopRecordedGroup(ctx context.Context, record localAttemptRecord) error {
	if record.WorkerPID <= 1 || record.WorkerPID == os.Getpid() || record.WorkerPGID == syscall.Getpgrp() || record.WorkerPID != record.WorkerPGID || record.StartTicks == 0 || !filepath.IsAbs(record.BinaryMarker) {
		return errors.New("missing worker identity; refusing cleanup")
	}
	pid := record.WorkerPID
	start, err := processStartTicks(pid)
	if errors.Is(err, os.ErrNotExist) {
		return groupAbsent(record.WorkerPGID)
	}
	if err != nil {
		return err
	}
	if start != record.StartTicks {
		return errors.New("worker PID was reused; refusing cleanup")
	}
	if err := verifyWorkerBinaryAndGroup(record); err != nil {
		return err
	}
	if err := procrun.TerminateProcessGroup(record.WorkerPGID); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return waitGroupGone(ctx, record.WorkerPGID)
}

func verifyWorkerBinaryAndGroup(record localAttemptRecord) error {
	actual, err := os.Stat(fmt.Sprintf("/proc/%d/exe", record.WorkerPID))
	if err != nil {
		return err
	}
	expected, err := os.Stat(record.BinaryMarker)
	if err != nil || !os.SameFile(actual, expected) {
		return errors.New("worker executable changed; refusing cleanup")
	}
	pgid, err := syscall.Getpgid(record.WorkerPID)
	if err != nil || pgid != record.WorkerPGID {
		return errors.New("worker process group changed; refusing cleanup")
	}
	return nil
}

func groupAbsent(pgid int) error {
	exists, err := procrun.ProcessGroupExists(pgid)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	return errors.New("worker group still exists without verified leader; refusing cleanup")
}

func waitGroupGone(ctx context.Context, pgid int) error {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if groupAbsent(pgid) == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("worker group did not exit; refusing cleanup")
		case <-ticker.C:
		}
	}
}

func processStartTicks(pid int) (uint64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return 0, errors.New("invalid process stat")
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) <= 19 {
		return 0, errors.New("incomplete process stat")
	}
	return strconv.ParseUint(fields[19], 10, 64)
}

// LocalJobs runs the explicitly configured launcher in private attempt roots.
// Scratch usage is checked before and during execution; monitoring can observe
// an overrun only after it occurs. A filesystem or runtime quota is required
// when a hard limit is needed. The host's unqualified local backend does not
// provide that guarantee; OCI runtime qualification is tracked by infra #832.
// It is only appropriate where the operator has authorized non-OCI work.
type LocalJobs struct {
	root       string
	state      store.Store
	artifacts  store.Store
	launcher   string
	maxScratch int64
	cgroupBase string
	terminate  cgroupTerminator
	mu         sync.Mutex
	cancel     map[string]context.CancelFunc
	failures   map[string]error
	closed     bool
	wait       sync.WaitGroup
}

// NewLocalJobs creates the local backend. The caller must hold the Core root lock.
func NewLocalJobs(root string, state, artifacts store.Store, launcher string, maxScratch int64) (*LocalJobs, error) {
	if !filepath.IsAbs(root) || state == nil || artifacts == nil || maxScratch <= 0 {
		return nil, errors.New("core: invalid local executor configuration")
	}
	if err := procrun.ValidateLauncher(launcher); err != nil {
		return nil, err
	}
	return &LocalJobs{root: root, state: state, artifacts: artifacts, launcher: launcher, maxScratch: maxScratch, cgroupBase: procrun.DetectCgroupBase(), terminate: procrun.TerminateAndRemoveCgroup, cancel: map[string]context.CancelFunc{}, failures: map[string]error{}}, nil
}

// Create reserves a durable job ID and starts its launcher at most once.
func (j *LocalJobs) Create(ctx context.Context, spec batch.JobSpec) (batch.JobRef, error) {
	if err := spec.Validate(); err != nil {
		return batch.JobRef{}, err
	}
	if !localAttemptID.MatchString(spec.JobID) {
		return batch.JobRef{}, batch.ErrInvalidSpec
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, _, err := j.state.Get(ctx, localAttemptPrefix+spec.JobID); err == nil {
		return batch.JobRef{JobID: spec.JobID, Name: "local/jobs/" + spec.JobID, Existed: true}, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return batch.JobRef{}, err
	}
	if j.closed {
		return batch.JobRef{}, errors.New("core: local executor is closed")
	}
	if len(j.failures) != 0 {
		return batch.JobRef{}, fmt.Errorf("%w: unresolved local worker failure", batch.ErrQuota)
	}
	if err := j.checkQuarantine(ctx); err != nil {
		return batch.JobRef{}, err
	}
	if len(j.cancel) != 0 {
		return batch.JobRef{}, batch.ErrQuota
	}
	record, err := j.reserveLocalAttempt(ctx, spec)
	if err != nil {
		return batch.JobRef{}, err
	}
	workerCtx, cancel := context.WithTimeout(context.Background(), spec.RunBound)
	j.cancel[spec.JobID] = cancel
	j.wait.Add(1)
	go j.run(workerCtx, spec, record)
	return batch.JobRef{JobID: spec.JobID, Name: "local/jobs/" + spec.JobID}, nil
}

func (j *LocalJobs) reserveLocalAttempt(ctx context.Context, spec batch.JobSpec) (localAttemptRecord, error) {
	jobsRoot := filepath.Join(j.root, "jobs")
	if err := os.MkdirAll(jobsRoot, 0700); err != nil {
		return localAttemptRecord{}, err
	}
	if err := checkScratchBudget(jobsRoot, j.maxScratch); err != nil {
		return localAttemptRecord{}, fmt.Errorf("%w: %v", batch.ErrQuota, err)
	}
	scratch := filepath.Join(jobsRoot, spec.JobID)
	cgroup := ""
	if j.cgroupBase != "" {
		cgroup = filepath.Join(j.cgroupBase, "factory-attempt-"+spec.JobID)
	}
	if err := ensureReservationPathsFree(scratch, cgroup); err != nil {
		return localAttemptRecord{}, err
	}
	status := batch.JobStatus{JobID: spec.JobID, State: batch.StateQueued, Labels: spec.Labels(), CreateTime: time.Now(), RequestSHA256: spec.Env[batch.EnvRequestSHA256]}
	record := localAttemptRecord{AttemptID: spec.JobID, State: "reserving", StartedAt: time.Now(), ScratchDir: scratch, Status: status, StartBarrier: true, AttemptCgroup: cgroup}
	if err := j.createRecord(ctx, spec.JobID, record); err != nil {
		return localAttemptRecord{}, err
	}
	if err := os.Mkdir(scratch, 0700); err != nil {
		return localAttemptRecord{}, j.abortReservation(ctx, spec.JobID, err, "", "")
	}
	if cgroup != "" {
		if err := os.Mkdir(cgroup, 0700); err != nil {
			return localAttemptRecord{}, j.abortReservation(ctx, spec.JobID, err, scratch, "")
		}
	}
	if err := j.updateRecord(ctx, spec.JobID, func(r *localAttemptRecord) { r.State = "launching" }); err != nil {
		return localAttemptRecord{}, j.abortReservation(ctx, spec.JobID, err, scratch, cgroup)
	}
	record.State = "launching"
	return record, nil
}

func ensureReservationPathsFree(paths ...string) error {
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, err := os.Lstat(path); err == nil {
			return os.ErrExist
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (j *LocalJobs) abortReservation(ctx context.Context, id string, cause error, scratch, cgroup string) error {
	var cleanup error
	if cgroup != "" {
		cleanup = os.Remove(cgroup)
	}
	if scratch != "" {
		cleanup = errors.Join(cleanup, os.Remove(scratch))
	}
	if cleanup != nil {
		return j.holdReservationFailure(id, errors.Join(cause, cleanup))
	}
	// Cleanup is owned by Core, not by the canceled submission. Retire the
	// reservation with a bounded context after all allocations are removed.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, generation, err := j.state.Get(cleanupCtx, localAttemptPrefix+id)
	if err == nil {
		err = j.state.Delete(cleanupCtx, localAttemptPrefix+id, generation)
	}
	if err != nil {
		return j.holdReservationFailure(id, errors.Join(cause, err))
	}
	return cause
}

// Called with j.mu held during Create. Persist a terminal quarantine when
// possible; otherwise the in-memory hold prevents further admission.
func (j *LocalJobs) holdReservationFailure(id string, cause error) error {
	reason := "reservation cleanup failed; scratch quarantined: " + cause.Error()
	err := j.updateRecord(context.Background(), id, func(record *localAttemptRecord) {
		record.State, record.Reason = "quarantined", reason
		record.Status.State, record.Status.Reason, record.Status.EndTime = batch.StateFailed, reason, time.Now()
	})
	if err != nil {
		j.failures[id] = errors.Join(cause, err)
		return j.failures[id]
	}
	return cause
}

// checkQuarantine prevents another worker from starting while an earlier
// launch has an unverifiable process identity and retained scratch.
func (j *LocalJobs) checkQuarantine(ctx context.Context) error {
	names, err := j.state.List(ctx, localAttemptPrefix)
	if err != nil {
		return err
	}
	for _, name := range names {
		data, _, err := j.state.Get(ctx, name)
		if err != nil {
			return err
		}
		var record localAttemptRecord
		if err := json.Unmarshal(data, &record); err != nil {
			return err
		}
		if record.State == "quarantined" {
			return fmt.Errorf("%w: unresolved worker quarantine", batch.ErrQuota)
		}
	}
	return nil
}

func (j *LocalJobs) createRecord(ctx context.Context, id string, record localAttemptRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = j.state.Put(ctx, localAttemptPrefix+id, data, 0)
	return err
}

func (j *LocalJobs) updateRecord(ctx context.Context, id string, change func(*localAttemptRecord)) error {
	data, gen, err := j.state.Get(ctx, localAttemptPrefix+id)
	if err != nil {
		return err
	}
	var record localAttemptRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return err
	}
	change(&record)
	data, err = json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = j.state.Put(ctx, localAttemptPrefix+id, data, gen)
	return err
}

func (j *LocalJobs) run(ctx context.Context, spec batch.JobSpec, record localAttemptRecord) {
	defer j.wait.Done()
	defer func() {
		j.mu.Lock()
		if cancel := j.cancel[spec.JobID]; cancel != nil {
			cancel()
		}
		delete(j.cancel, spec.JobID)
		j.mu.Unlock()
	}()
	var output boundedLog
	output.limit = 1 << 20
	env := []string{"PATH=" + credentials.Getenv(credentials.KeyPath), "HOME=" + record.ScratchDir, "TMPDIR=" + record.ScratchDir, "FACTORY_LOCAL_START=1"}
	for _, key := range []string{batch.EnvRequestURL, batch.EnvRequestSHA256, batch.EnvCredentialsURL, batch.EnvTargetPolicy} {
		env = append(env, key+"="+spec.Env[key])
	}
	readStart, writeStart, pipeErr := os.Pipe()
	if pipeErr != nil {
		j.failBeforeStart(spec.JobID, record, pipeErr)
		return
	}
	defer readStart.Close()
	defer writeStart.Close()
	options := procrun.Options{CgroupDir: record.AttemptCgroup, Dir: record.ScratchDir, Env: env, Stdin: readStart, Stdout: &output, Stderr: &output, OnStart: func(pid int) error {
		if err := j.recordWorkerStart(spec.JobID, pid); err != nil {
			return err
		}
		_, err := writeStart.Write([]byte{1})
		return errors.Join(err, writeStart.Close())
	}}
	workerCtx, cancel := context.WithCancel(ctx)
	monitorDone := make(chan error, 1)
	go j.monitorScratch(workerCtx, cancel, monitorDone)
	_, err := procrun.Run(workerCtx, options, procrun.NewLauncherProgram(j.launcher))
	if err == nil {
		err = j.verifyWorkerManifest(spec)
	}
	cancel()
	monitorErr := <-monitorDone
	if err := checkScratchBudget(filepath.Join(j.root, "jobs"), j.maxScratch); err != nil {
		monitorErr = errors.Join(monitorErr, err)
	}
	cleanupErr := j.cleanupLocalAttempt(record)
	logErr := j.retainLauncherLog(spec, output.Bytes())
	if cleanupErr != nil {
		j.quarantineWorker(spec.JobID, cleanupErr)
		return
	}
	j.finishWorker(spec.JobID, errors.Join(err, monitorErr, logErr))
}

func (j *LocalJobs) cleanupLocalAttempt(record localAttemptRecord) error {
	if record.AttemptCgroup != "" {
		if err := j.terminate(context.Background(), record.AttemptCgroup); err != nil {
			return err
		}
	}
	return os.RemoveAll(record.ScratchDir)
}

func (j *LocalJobs) quarantineWorker(id string, cause error) {
	reason := "containment cleanup failed; scratch quarantined: " + cause.Error()
	err := j.updateRecord(context.Background(), id, func(record *localAttemptRecord) {
		record.State, record.Reason = "quarantined", reason
		record.Status.State, record.Status.Reason, record.Status.EndTime = batch.StateFailed, reason, time.Now()
	})
	if err != nil {
		j.mu.Lock()
		j.failures[id] = err
		j.mu.Unlock()
	}
}

func (j *LocalJobs) failBeforeStart(id string, record localAttemptRecord, cause error) {
	if record.AttemptCgroup != "" {
		if err := j.terminate(context.Background(), record.AttemptCgroup); err != nil {
			j.quarantineWorker(id, err)
			return
		}
	}
	if cleanupErr := os.RemoveAll(record.ScratchDir); cleanupErr != nil {
		j.mu.Lock()
		j.failures[id] = errors.Join(cause, cleanupErr)
		j.mu.Unlock()
		return
	}
	j.finishWorker(id, cause)
}

func (j *LocalJobs) recordWorkerStart(id string, pid int) error {
	start, err := processStartTicks(pid)
	if err != nil {
		return err
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid != pid {
		return errors.New("core: launcher is not a process-group leader")
	}
	return j.updateRecord(context.Background(), id, func(r *localAttemptRecord) {
		r.State, r.WorkerPID, r.WorkerPGID, r.StartTicks = "running", pid, pgid, start
		r.BinaryMarker, r.Status.State, r.Status.StartTime = j.launcher, batch.StateRunning, time.Now()
	})
}

func (j *LocalJobs) finishWorker(id string, failure error) {
	updateErr := j.updateRecord(context.Background(), id, func(r *localAttemptRecord) {
		r.State, r.Status.State, r.Status.EndTime = "succeeded", batch.StateSucceeded, time.Now()
		if failure != nil {
			r.State, r.Status.State = "failed", batch.StateFailed
			r.Reason, r.Status.Reason = failure.Error(), failure.Error()
		}
	})
	if updateErr != nil {
		j.mu.Lock()
		j.failures[id] = updateErr
		j.mu.Unlock()
	}
}

func (j *LocalJobs) verifyWorkerManifest(spec batch.JobSpec) error {
	name := fmt.Sprintf("attempts/%s/%d/manifest.json", spec.Item, spec.Epoch)
	data, _, err := j.artifacts.Get(context.Background(), name)
	if err != nil {
		return fmt.Errorf("core: worker manifest: %w", err)
	}
	var manifest struct {
		Epoch   int64  `json:"epoch"`
		Outcome string `json:"outcome"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil || manifest.Epoch != spec.Epoch {
		return errors.New("core: invalid worker manifest")
	}
	switch manifest.Outcome {
	case "succeeded", "semantic_failure":
		return j.verifyResultArtifacts(spec, manifest.Outcome)
	case "infra_failure":
		return fmt.Errorf("core: launcher reported infrastructure failure: %s", manifest.Reason)
	default:
		return errors.New("core: invalid worker outcome")
	}
}

func (j *LocalJobs) verifyResultArtifacts(spec batch.JobSpec, outcome string) error {
	prefix := fmt.Sprintf("attempts/%s/%d/", spec.Item, spec.Epoch)
	if _, _, err := j.artifacts.Get(context.Background(), prefix+"test-result.json"); err != nil {
		return fmt.Errorf("core: worker test result: %w", err)
	}
	if outcome == "succeeded" && spec.Kind == factoryv1.Attempt_KIND_WORK {
		if _, _, err := j.artifacts.Get(context.Background(), prefix+"patch.diff"); err != nil {
			return fmt.Errorf("core: worker patch: %w", err)
		}
	}
	return nil
}

func (j *LocalJobs) retainLauncherLog(spec batch.JobSpec, data []byte) error {
	name := fmt.Sprintf("attempts/%s/%d/logs/launcher.log", spec.Item, spec.Epoch)
	_, _, err := j.artifacts.Get(context.Background(), name)
	if err == nil {
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	_, err = j.artifacts.Put(context.Background(), name, data, 0)
	return err
}

func (j *LocalJobs) monitorScratch(ctx context.Context, cancel context.CancelFunc, done chan<- error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			done <- nil
			return
		case <-ticker.C:
			if err := checkScratchBudget(filepath.Join(j.root, "jobs"), j.maxScratch); err != nil {
				cancel()
				done <- err
				return
			}
		}
	}
}

type boundedLog struct {
	mu     sync.Mutex
	buffer bytes.Buffer
	limit  int
}

func (w *boundedLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	remaining := w.limit - w.buffer.Len()
	if remaining > 0 {
		if len(p) < remaining {
			remaining = len(p)
		}
		_, _ = w.buffer.Write(p[:remaining])
	}
	return len(p), nil
}

func (w *boundedLog) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.buffer.Bytes())
}

func checkScratchBudget(root string, limit int64) error {
	counter := &scratchCounter{limit: limit}
	return filepath.WalkDir(root, counter.visit)
}

type scratchCounter struct{ total, limit int64 }

func (c *scratchCounter) visit(_ string, entry fs.DirEntry, err error) error {
	if err != nil {
		return err
	}
	if entry.Type()&os.ModeSymlink != 0 {
		return errors.New("core: symlink in scratch")
	}
	if entry.IsDir() {
		return nil
	}
	info, err := entry.Info()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > c.limit-c.total {
		return errors.New("core: scratch budget exceeded")
	}
	c.total += info.Size()
	return nil
}

// Get retrieves durable executor status.
func (j *LocalJobs) Get(ctx context.Context, id string) (batch.JobStatus, error) {
	j.mu.Lock()
	failure := j.failures[id]
	j.mu.Unlock()
	if failure != nil {
		return batch.JobStatus{}, fmt.Errorf("core: persist worker status: %w", failure)
	}
	data, _, err := j.state.Get(ctx, localAttemptPrefix+id)
	if errors.Is(err, store.ErrNotFound) {
		return batch.JobStatus{}, batch.ErrNotFound
	}
	if err != nil {
		return batch.JobStatus{}, err
	}
	var record localAttemptRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return batch.JobStatus{}, err
	}
	return record.Status, nil
}

// Cancel stops an active launcher.
func (j *LocalJobs) Cancel(ctx context.Context, id string) error {
	status, err := j.Get(ctx, id)
	if err != nil {
		return err
	}
	if status.State.Terminal() {
		return nil
	}
	j.mu.Lock()
	cancel := j.cancel[id]
	j.mu.Unlock()
	if cancel == nil {
		return errors.New("core: live worker is not owned by this process")
	}
	cancel()
	return nil
}

// Delete deletes a terminal executor record.
func (j *LocalJobs) Delete(ctx context.Context, id string) error {
	status, err := j.Get(ctx, id)
	if err != nil {
		return err
	}
	if !status.State.Terminal() {
		return batch.ErrNotTerminal
	}
	data, _, err := j.state.Get(ctx, localAttemptPrefix+id)
	if err != nil {
		return err
	}
	var record localAttemptRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return err
	}
	if record.State == "quarantined" {
		return ErrWorkerQuarantined
	}
	return j.state.Delete(ctx, localAttemptPrefix+id, 0)
}

// Close stops all workers and waits for cleanup.
func (j *LocalJobs) Close() {
	j.mu.Lock()
	j.closed = true
	for _, cancel := range j.cancel {
		cancel()
	}
	j.mu.Unlock()
	j.wait.Wait()
}
