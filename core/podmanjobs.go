package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
	"github.com/selamy-labs/software-factory-engine/internal/store"
)

// PodmanConfig holds the limits required for a bounded local worker.
type PodmanConfig struct {
	PodmanBin       string
	MaxScratchBytes int64
	MemoryBytes     int64
	PidsLimit       int
}

// podmanRunArgs renders an isolated worker. Environment values are passed to
// Podman through its process environment, not placed in the command line.
func podmanRunArgs(cfg PodmanConfig, spec batch.JobSpec, socket string) ([]string, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if !localAttemptID.MatchString(spec.JobID) || !itemName.MatchString("items/"+spec.Item) {
		return nil, fmt.Errorf("%w: invalid attempt identity", batch.ErrInvalidSpec)
	}
	if cfg.MaxScratchBytes < 3*4096 || cfg.MemoryBytes <= 0 || cfg.PidsLimit <= 0 {
		return nil, fmt.Errorf("%w: positive hard limits required", batch.ErrInvalidSpec)
	}
	if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket || strings.ContainsAny(socket, ",\n\r") {
		return nil, fmt.Errorf("%w: invalid bridge socket", batch.ErrInvalidSpec)
	}
	tmp := (cfg.MaxScratchBytes / 3 / 4096) * 4096
	shm := tmp
	home := ((cfg.MaxScratchBytes - tmp - shm) / 4096) * 4096
	args := []string{
		"run", "--name=factory-" + spec.JobID,
		"--network=none", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--read-only", "--read-only-tmpfs=false", "--image-volume=ignore", "--pull=never",
		"--log-driver=none", "--pids-limit=" + strconv.Itoa(cfg.PidsLimit),
		"--memory=" + strconv.FormatInt(cfg.MemoryBytes, 10), "--cpus=1",
		"--shm-size=" + strconv.FormatInt(shm, 10),
		"--userns=keep-id:uid=65532,gid=65532", "--user=65532:65532",
		"--tmpfs=/tmp:rw,nosuid,nodev,mode=1777,size=" + strconv.FormatInt(tmp, 10),
		"--tmpfs=/home/nonroot:rw,nosuid,nodev,uid=65532,gid=65532,size=" + strconv.FormatInt(home, 10),
		"--mount=type=bind,src=" + socket + ",dst=/run/factory/objects.sock,ro=true",
		"--env=FACTORY_OBJECT_SOCKET=/run/factory/objects.sock",
		"--env=FACTORY_REQUEST_URL", "--env=FACTORY_REQUEST_SHA256", "--env=FACTORY_CREDENTIALS_URL", "--env=" + batch.EnvTargetPolicy,
		"--label=item=" + spec.Item, "--label=epoch=" + strconv.FormatInt(spec.Epoch, 10),
		"--entrypoint=/usr/local/bin/entrypoint", spec.Image,
	}
	return args, nil
}

const podmanAttemptPrefix = "podman-attempts/"

var podmanContainerID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type podmanRunner interface {
	Run(context.Context, []string, []string) (string, int, error)
}

type realPodmanRunner struct{ binary string }

func (r realPodmanRunner) Run(ctx context.Context, args, env []string) (string, int, error) {
	var stdout boundedLog
	stdout.limit = 32 << 10
	res, err := procrun.Run(ctx, procrun.Options{Env: env, Stdout: &stdout, Stderr: &stdout}, procrun.NewPodmanProgram(r.binary), args...)
	return string(stdout.Bytes()), res.ExitCode, err
}

type podmanRecord struct {
	Status    batch.JobStatus `json:"status"`
	State     string          `json:"state"`
	SocketDir string          `json:"socket_dir"`
	Owner     string          `json:"owner"`
}

// PodmanJobs runs one rootless container at a time with no container network
// and a read-only attempt-scoped Unix socket. Scoped model egress is a separate
// host-side concern and is not provided by this adapter.
type PodmanJobs struct {
	root    string
	state   store.Store
	objects *LocalObjects
	cfg     PodmanConfig
	runner  podmanRunner
	mu      sync.Mutex
	cancel  map[string]context.CancelFunc
	wait    sync.WaitGroup
	closed  bool
	blocked error
}

var _ batch.Jobs = (*PodmanJobs)(nil)

// NewPodmanJobs validates the runtime and refuses unresolved earlier attempts.
// The caller holds the Core store-root lock for this executor's lifetime.
func NewPodmanJobs(ctx context.Context, root string, state store.Store, objects *LocalObjects, cfg PodmanConfig) (*PodmanJobs, error) {
	return newPodmanJobs(ctx, root, state, objects, cfg, realPodmanRunner{binary: cfg.PodmanBin})
}

func newPodmanJobs(ctx context.Context, root string, state store.Store, objects *LocalObjects, cfg PodmanConfig, runner podmanRunner) (*PodmanJobs, error) {
	if !filepath.IsAbs(root) || state == nil || objects == nil || runner == nil || cfg.MaxScratchBytes < 3*4096 || cfg.MemoryBytes <= 0 || cfg.PidsLimit <= 0 || procrun.NewPodmanProgram(cfg.PodmanBin).IsZero() {
		return nil, errors.New("core: invalid Podman configuration")
	}
	output, _, err := runner.Run(ctx, []string{"info", "--format", "{{.Host.Security.Rootless}}"}, podmanBaseEnv())
	if err != nil || strings.TrimSpace(output) != "true" {
		return nil, errors.New("core: rootless Podman preflight failed")
	}
	jobs := &PodmanJobs{root: root, state: state, objects: objects, cfg: cfg, runner: runner, cancel: map[string]context.CancelFunc{}}
	ids, err := state.List(ctx, podmanAttemptPrefix)
	if err != nil {
		return nil, err
	}
	for _, key := range ids {
		if err := jobs.reconcileAttempt(ctx, key); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

// removeOwnedContainer never removes a container without its durable owner token.
func (j *PodmanJobs) removeOwnedContainer(ctx context.Context, jobID, owner string) error {
	if !localAttemptID.MatchString(jobID) || owner == "" {
		return errors.New("invalid container ownership")
	}
	name := "factory-" + jobID
	_, code, err := j.runner.Run(ctx, []string{"container", "exists", name}, podmanBaseEnv())
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if code == 1 {
		return nil
	}
	if code != 0 || err != nil {
		return fmt.Errorf("container existence check failed: exit %d: %w", code, err)
	}
	got, _, err := j.runner.Run(ctx, []string{"inspect", "--format", "{{.Id}} {{index .Config.Labels \"factory-owner\"}}", name}, podmanBaseEnv())
	fields := strings.Fields(got)
	if err != nil || len(fields) != 2 || !podmanContainerID.MatchString(fields[0]) || fields[1] != owner {
		return errors.New("container ownership could not be verified")
	}
	id := fields[0]
	if _, _, err := j.runner.Run(ctx, []string{"rm", "--force", id}, podmanBaseEnv()); err != nil {
		return err
	}
	return j.confirmRemovedContainer(ctx, id, name)
}

func (j *PodmanJobs) confirmRemovedContainer(ctx context.Context, id, name string) error {
	if err := j.confirmContainerAbsent(ctx, id); err != nil {
		return err
	}
	if err := j.confirmContainerAbsent(ctx, name); err != nil {
		return fmt.Errorf("container name conflict: %w", err)
	}
	return nil
}

func (j *PodmanJobs) confirmContainerAbsent(ctx context.Context, name string) error {
	_, code, err := j.runner.Run(ctx, []string{"container", "exists", name}, podmanBaseEnv())
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if code != 1 {
		return fmt.Errorf("container removal not verified: exit %d: %w", code, err)
	}
	return nil
}

// removePodmanSocketDir removes only the expected socket and an empty owned
// directory; unexpected entries or symlinks are retained for investigation.
func removePodmanSocketDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("invalid attempt socket directory")
	}
	if err := removePodmanSocket(filepath.Join(dir, "objects.sock")); err != nil {
		return err
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func removePodmanSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || (!info.Mode().IsRegular() && info.Mode()&os.ModeSocket == 0) {
		return errors.New("invalid attempt socket")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (j *PodmanJobs) reconcileAttempt(ctx context.Context, key string) error {
	id := strings.TrimPrefix(key, podmanAttemptPrefix)
	data, gen, err := j.state.Get(ctx, key)
	if err != nil {
		return err
	}
	var record podmanRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return fmt.Errorf("%w: unresolved Podman attempt %s", ErrWorkerQuarantined, key)
	}
	if record.State == "terminal" {
		return nil
	}
	if !validPodmanRecord(j.root, id, record) {
		return fmt.Errorf("%w: unresolved Podman attempt %s", ErrWorkerQuarantined, key)
	}
	wasReserving := record.State == "reserving"
	cleanupErr := j.removeOwnedContainer(ctx, id, record.Owner)
	if cleanupErr == nil {
		cleanupErr = removePodmanSocketDir(record.SocketDir)
	}
	record.Status.State = batch.StateFailed
	record.Status.EndTime = time.Now()
	if cleanupErr != nil {
		record.State = "quarantined"
		record.Status.Reason = "container reconciliation failed; attempt quarantined"
		_ = j.writeRecord(ctx, record, gen)
		return fmt.Errorf("%w: unresolved Podman attempt %s", ErrWorkerQuarantined, key)
	}
	record.State = "terminal"
	record.Status.Reason = "daemon restarted while attempt was in flight"
	if wasReserving {
		record.Status.Reason = "daemon restarted before container start"
	}
	if err := j.writeRecord(ctx, record, gen); err != nil {
		return fmt.Errorf("%w: reconcile %s: %v", ErrWorkerQuarantined, key, err)
	}
	return nil
}

func validPodmanRecord(root, id string, record podmanRecord) bool {
	return (record.State == "reserving" || record.State == "running") &&
		localAttemptID.MatchString(id) && record.Status.JobID == id && record.Owner != "" &&
		record.SocketDir == filepath.Join(root, "podman", id)
}

// rollbackSetup is called while j.mu is held, after reservation but before launch.
func (j *PodmanJobs) rollbackSetup(ctx context.Context, record podmanRecord, dirCreated bool, cause error) error {
	var rollbackErr error
	if dirCreated {
		rollbackErr = os.Remove(record.SocketDir)
		if errors.Is(rollbackErr, os.ErrNotExist) {
			rollbackErr = nil
		}
	}
	record.State = "terminal"
	record.Status.State = batch.StateFailed
	record.Status.Reason = "attempt setup failed"
	record.Status.EndTime = time.Now()
	_, gen, err := j.readRecord(ctx, record.Status.JobID)
	if err == nil {
		err = j.writeRecord(ctx, record, gen)
	}
	rollbackErr = errors.Join(rollbackErr, err)
	if rollbackErr != nil {
		j.blocked = rollbackErr
	}
	return errors.Join(cause, rollbackErr)
}

func podmanBaseEnv() []string {
	return []string{"PATH=" + credentials.Getenv(credentials.KeyPath), "HOME=" + credentials.Getenv(credentials.KeyHome), "XDG_RUNTIME_DIR=" + credentials.Getenv(credentials.KeyXdgRuntimeDir)}
}

func (j *PodmanJobs) Create(ctx context.Context, spec batch.JobSpec) (batch.JobRef, error) {
	if _, err := podmanRunArgs(j.cfg, spec, filepath.Join(j.root, "podman", spec.JobID, "objects.sock")); err != nil {
		return batch.JobRef{}, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	name := podmanAttemptPrefix + spec.JobID
	if _, _, err := j.state.Get(ctx, name); err == nil {
		return batch.JobRef{JobID: spec.JobID, Name: "local/jobs/" + spec.JobID, Existed: true}, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return batch.JobRef{}, err
	}
	if j.closed || j.blocked != nil || len(j.cancel) != 0 {
		return batch.JobRef{}, batch.ErrQuota
	}
	dir := filepath.Join(j.root, "podman", spec.JobID)
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return batch.JobRef{}, err
	}
	record := podmanRecord{State: "reserving", SocketDir: dir, Owner: hex.EncodeToString(nonce[:]), Status: batch.JobStatus{JobID: spec.JobID, State: batch.StateQueued, Labels: spec.Labels(), CreateTime: time.Now(), RequestSHA256: spec.Env[batch.EnvRequestSHA256]}}
	if err := j.writeRecord(ctx, record, 0); err != nil {
		return batch.JobRef{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return batch.JobRef{}, j.rollbackSetup(ctx, record, false, err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return batch.JobRef{}, j.rollbackSetup(ctx, record, false, err)
	}
	bridge, err := j.objects.OpenAttemptBridge(filepath.Join(dir, "objects.sock"), spec.Item, spec.Epoch)
	if err != nil {
		return batch.JobRef{}, j.rollbackSetup(ctx, record, true, err)
	}
	go func() { _ = bridge.Serve() }()
	workerCtx, cancel := context.WithTimeout(context.Background(), spec.RunBound)
	j.cancel[spec.JobID] = cancel
	j.wait.Add(1)
	go j.run(workerCtx, spec, record, bridge)
	return batch.JobRef{JobID: spec.JobID, Name: "local/jobs/" + spec.JobID}, nil
}

func (j *PodmanJobs) writeRecord(ctx context.Context, record podmanRecord, generation int64) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = j.state.Put(ctx, podmanAttemptPrefix+record.Status.JobID, data, generation)
	return err
}

func (j *PodmanJobs) readRecord(ctx context.Context, id string) (podmanRecord, int64, error) {
	data, gen, err := j.state.Get(ctx, podmanAttemptPrefix+id)
	if errors.Is(err, store.ErrNotFound) {
		return podmanRecord{}, 0, batch.ErrNotFound
	}
	if err != nil {
		return podmanRecord{}, 0, err
	}
	var record podmanRecord
	err = json.Unmarshal(data, &record)
	return record, gen, err
}

func (j *PodmanJobs) run(ctx context.Context, spec batch.JobSpec, record podmanRecord, bridge *AttemptBridge) {
	defer j.wait.Done()
	defer func() {
		j.mu.Lock()
		if cancel := j.cancel[spec.JobID]; cancel != nil {
			cancel()
		}
		delete(j.cancel, spec.JobID)
		j.mu.Unlock()
	}()
	err := j.executePodman(ctx, spec, &record)
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cleanupErr := j.removeOwnedContainer(cleanupCtx, spec.JobID, record.Owner)
	cleanupErr = errors.Join(cleanupErr, bridge.Close())
	if cleanupErr == nil {
		cleanupErr = removePodmanSocketDir(record.SocketDir)
	}
	setPodmanOutcome(ctx, &record, err, cleanupErr)
	_, gen, readErr := j.readRecord(context.Background(), spec.JobID)
	if readErr == nil {
		readErr = j.writeRecord(context.Background(), record, gen)
	}
	if cleanupErr != nil || readErr != nil {
		j.mu.Lock()
		j.blocked = errors.Join(cleanupErr, readErr)
		j.mu.Unlock()
	}
}

func (j *PodmanJobs) executePodman(ctx context.Context, spec batch.JobSpec, record *podmanRecord) error {
	args, err := podmanRunArgs(j.cfg, spec, filepath.Join(record.SocketDir, "objects.sock"))
	if err != nil {
		return err
	}
	args = append(args[:len(args)-1], "--label=factory-owner="+record.Owner, args[len(args)-1])
	record.State, record.Status.State, record.Status.StartTime = "running", batch.StateRunning, time.Now()
	_, gen, err := j.readRecord(context.Background(), spec.JobID)
	if err != nil {
		return err
	}
	if err := j.writeRecord(context.Background(), *record, gen); err != nil {
		return err
	}
	env := podmanBaseEnv()
	for _, key := range []string{batch.EnvRequestURL, batch.EnvRequestSHA256, batch.EnvCredentialsURL, batch.EnvTargetPolicy} {
		env = append(env, key+"="+spec.Env[key])
	}
	if output, exitCode, err := j.runner.Run(ctx, args, env); err != nil {
		retentionErr := j.retainPodmanDiagnostic(spec, output, exitCode)
		return errors.Join(&podmanExecutionError{exitCode: exitCode}, diagnosticPersistenceError(retentionErr))
	}
	return (&LocalJobs{artifacts: j.objects.store}).verifyWorkerManifest(spec)
}

type podmanExecutionError struct{ exitCode int }

type podmanDiagnosticError struct{ cause error }

func (e *podmanDiagnosticError) Error() string { return "diagnostic persistence failed" }
func (e *podmanDiagnosticError) Unwrap() error { return e.cause }

func diagnosticPersistenceError(err error) error {
	if err == nil {
		return nil
	}
	return &podmanDiagnosticError{cause: err}
}

func (e *podmanExecutionError) Error() string {
	return fmt.Sprintf("container execution failed (exit %d)", e.exitCode)
}

var podmanDiagnosticPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)https?://[^[:space:]<>"']+`),
	regexp.MustCompile(`(?i)bearer[[:space:]]+[^[:space:],;"']+`),
	regexp.MustCompile(`(?i)(token|password|secret)[[:space:]]*[:=][[:space:]]*["']?[^[:space:],;"']+`),
	regexp.MustCompile(`[A-Za-z0-9+/=_-]{32,}`),
}

// retainPodmanDiagnostic never replaces a launcher-uploaded artifact.
func (j *PodmanJobs) retainPodmanDiagnostic(spec batch.JobSpec, output string, exitCode int) error {
	name := credentials.AttemptPrefix(spec.Item, spec.Epoch) + "logs/launcher.log"
	_, _, err := j.objects.store.Get(context.Background(), name)
	if err == nil {
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if len(output) > 32<<10 {
		output = output[:32<<10]
	}
	for _, pattern := range podmanDiagnosticPatterns {
		output = pattern.ReplaceAllString(output, "[redacted]")
	}
	data := []byte(fmt.Sprintf("podman exit %d\n%s", exitCode, output))
	if len(data) > 32<<10 {
		data = data[:32<<10]
	}
	_, err = j.objects.store.Put(context.Background(), name, data, 0)
	if errors.Is(err, store.ErrPreconditionFailed) {
		return nil
	}
	return err
}

func setPodmanOutcome(ctx context.Context, record *podmanRecord, runErr, cleanupErr error) {
	record.Status.EndTime = time.Now()
	switch {
	case cleanupErr != nil:
		record.State, record.Status.State, record.Status.Reason = "quarantined", batch.StateFailed, "container cleanup could not be verified"
	case errors.Is(ctx.Err(), context.Canceled):
		record.State, record.Status.State, record.Status.Reason = "terminal", batch.StateCancelled, "worker cancelled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		record.State, record.Status.State, record.Status.Reason = "terminal", batch.StateFailed, "worker exceeded its time limit"
	case runErr != nil:
		record.State, record.Status.State, record.Status.Reason = "terminal", batch.StateFailed, "container execution failed"
		var exitErr *podmanExecutionError
		if errors.As(runErr, &exitErr) {
			record.Status.Reason = fmt.Sprintf("container execution failed (exit %d)", exitErr.exitCode)
		}
	default:
		record.State, record.Status.State = "terminal", batch.StateSucceeded
	}
	var diagnosticErr *podmanDiagnosticError
	if errors.As(runErr, &diagnosticErr) {
		record.Status.Reason += "; diagnostic persistence failed"
	}
}

// Get reads a durable Podman attempt observation.
func (j *PodmanJobs) Get(ctx context.Context, id string) (batch.JobStatus, error) {
	record, _, err := j.readRecord(ctx, id)
	return record.Status, err
}

// Cancel requests termination; completion is observed through Get.
func (j *PodmanJobs) Cancel(ctx context.Context, id string) error {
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
		return ErrWorkerQuarantined
	}
	cancel()
	return nil
}

// Delete removes only a terminal, successfully cleaned attempt record.
func (j *PodmanJobs) Delete(ctx context.Context, id string) error {
	record, gen, err := j.readRecord(ctx, id)
	if err != nil {
		return err
	}
	if record.State == "quarantined" {
		return ErrWorkerQuarantined
	}
	if record.State != "terminal" {
		return batch.ErrNotTerminal
	}
	return j.state.Delete(ctx, podmanAttemptPrefix+id, gen)
}

// Close cancels workers and waits for cleanup before releasing Core ownership.
func (j *PodmanJobs) Close() {
	j.mu.Lock()
	j.closed = true
	for _, cancel := range j.cancel {
		cancel()
	}
	j.mu.Unlock()
	j.wait.Wait()
}
