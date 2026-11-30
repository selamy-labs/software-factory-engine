// Package procrun provides the single, mandatory choke point for subprocess execution
// across the software factory.
//
// Every subprocess launched through procrun:
// 1. Allocates a new process group (SysProcAttr.Setpgid = true).
// 2. On context cancellation, delivers SIGKILL to the entire process group (-pid).
// 3. Sets WaitDelay to guarantee child processes holding stdout/stderr cannot block indefinitely.
// 4. Measures wall-clock execution duration.
// 5. Cleans up descendant process trees using scoped cgroup v2 / subreaper containment.
package procrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const prSetChildSubreaper = 36

var (
	activeCall   int32
	activePids   sync.Map
	activeScopes sync.Map // map[string]*callScope
	myPid        = os.Getpid()
	myPgid       int
	mySid        int
)

// ErrCallActive is returned when another procrun call scope is already active in this process.
var ErrCallActive = errors.New("procrun: another call scope is already active")

func init() {
	_, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, uintptr(prSetChildSubreaper), 1, 0)
	if pgid, err := syscall.Getpgid(myPid); err == nil {
		myPgid = pgid
	}
	if st, ok := parseProcStat(myPid); ok {
		mySid = st.sid
	}
}

// Program represents an authorized executable for subprocess execution.
// The path field is unexported so no other package can construct an arbitrary Program.
type Program struct {
	path string
}

// Path returns the executable path.
func (p Program) Path() string {
	return p.path
}

// String returns the executable path.
func (p Program) String() string {
	return p.path
}

// IsZero reports whether the Program is uninitialized.
func (p Program) IsZero() bool {
	return p.path == ""
}

// NewGitProgram creates a Program for git execution (authorized for internal/trustedrepo).
func NewGitProgram() Program {
	return Program{path: "git"}
}

// ValidateLauncher checks the explicitly configured launcher executable.
func ValidateLauncher(path string) error {
	if !filepath.IsAbs(path) || filepath.Base(path) != "launcher" {
		return errors.New("procrun: launcher must be an absolute path named launcher")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
		return errors.New("procrun: launcher is not an executable regular file")
	}
	return nil
}

// NewLauncherProgram authorizes a validated local launcher executable.
func NewLauncherProgram(path string) Program {
	if ValidateLauncher(path) != nil {
		return Program{}
	}
	return Program{path: path}
}

// NewTarProgram creates a Program for tar extraction (authorized for internal/trustedrepo).
func NewTarProgram() Program {
	return Program{path: "tar"}
}

// NewBazelProgram creates a Program for Bazel execution (authorized for cmd/launcher).
func NewBazelProgram(path string) Program {
	if path == "" {
		path = "bazel"
	}
	base := filepath.Base(path)
	if base != "bazel" && base != "bazelisk" {
		panic(fmt.Sprintf("procrun: NewBazelProgram: invalid path %q (basename must be bazel or bazelisk)", path))
	}
	return Program{path: path}
}

// NewOpenCodeProgram creates a Program for OpenCode execution (authorized for cmd/launcher).
func NewOpenCodeProgram(path string) Program {
	if path == "" {
		path = "opencode"
	}
	base := filepath.Base(path)
	if base != "opencode" {
		panic(fmt.Sprintf("procrun: NewOpenCodeProgram: invalid path %q (basename must be opencode)", path))
	}
	return Program{path: path}
}

// NewPodmanProgram authorizes the configured Podman executable.
func NewPodmanProgram(path string) Program {
	if path == "" {
		path = "podman"
	}
	if filepath.Base(path) != "podman" {
		return Program{}
	}
	return Program{path: path}
}

// NewShellProgram creates a Program for /bin/sh gate execution (authorized for internal/runner).
func NewShellProgram() Program {
	return Program{path: "/bin/sh"}
}

// NewDuProgram creates a Program for du disk usage measurement (authorized for cmd/launcher).
func NewDuProgram() Program {
	return Program{path: "du"}
}

// NewRunnerProgram creates a Program for preflight runner execution (authorized for internal/runner).
func NewRunnerProgram(path string) Program {
	if path == "" {
		path = "prek"
	}
	base := filepath.Base(path)
	if strings.Contains(base, "git") {
		panic(fmt.Sprintf("procrun: NewRunnerProgram: invalid path %q: git forbidden", path))
	}
	if base != "prek" && base != "runner" {
		panic(fmt.Sprintf("procrun: NewRunnerProgram: invalid path %q (basename must be prek or runner)", path))
	}
	return Program{path: path}
}

type callScope struct {
	cgDir     string
	cgFile    *os.File
	childPid  int
	childPgid int
	childSid  int
	callTag   string
	knownPids sync.Map
	baseline  map[int]uint64
}

var (
	cgroupSelfPath = "/proc/self/cgroup"
	cgroupMount    = "/sys/fs/cgroup"
)

func parseSelfCgroup(data []byte) string {
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.Split(strings.TrimSpace(line), ":")
		if len(parts) == 3 && (parts[0] == "0" || parts[0] == "") {
			rel := strings.TrimPrefix(parts[2], "/")
			return filepath.Join(cgroupMount, rel)
		}
	}
	return ""
}

func isWritableDir(dir string) bool {
	if dir == "" {
		return false
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	testDir := filepath.Join(dir, fmt.Sprintf(".test-%d", time.Now().UnixNano()))
	if err := os.Mkdir(testDir, 0o755); err != nil {
		return false
	}
	_ = os.Remove(testDir)
	return true
}

// DetectCgroupBase reports the writable cgroup v2 parent, if available.
func DetectCgroupBase() string {
	return detectCgroupBase()
}

func detectCgroupBase() string {
	data, err := os.ReadFile(cgroupSelfPath)
	if err != nil {
		return ""
	}
	base := parseSelfCgroup(data)
	if isWritableDir(base) {
		return base
	}
	return ""
}

func initCgroupBase() string {
	base := detectCgroupBase()
	if base == "" || checkCgroup2Filesystem(base) != nil || !probeCgroupStart(base) {
		return ""
	}
	return base
}

func probeCgroupStart(base string) bool {
	trueBin, err := exec.LookPath("true")
	if err != nil {
		return false
	}
	dir := filepath.Join(base, fmt.Sprintf(".probe-%d-%d", os.Getpid(), time.Now().UnixNano()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		return false
	}
	defer func() { _ = os.Remove(dir) }()
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	cmd := exec.Command(trueBin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, UseCgroupFD: true, CgroupFD: int(f.Fd())}
	if err := cmd.Start(); err != nil {
		return false
	}
	_ = cmd.Wait()
	return true
}

var cgroupBase = initCgroupBase()

func parseProcEntry(entry os.DirEntry) (int, bool) {
	if !entry.IsDir() {
		return 0, false
	}
	pid, err := strconv.Atoi(entry.Name())
	if err != nil || pid <= 1 {
		return 0, false
	}
	return pid, true
}

func shouldIncludeInBaseline(st procStat, myPid, myPgid int) bool {
	return st.pgrp == myPgid || st.ppid == myPid
}

func captureBaseline(myPid, myPgid int) map[int]uint64 {
	base := make(map[int]uint64)
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return base
	}
	for _, entry := range entries {
		pid, ok := parseProcEntry(entry)
		if !ok {
			continue
		}
		st, ok := parseProcStat(pid)
		if ok && shouldIncludeInBaseline(st, myPid, myPgid) {
			base[pid] = st.startTicks
		}
	}
	return base
}

func createCallScope() *callScope {
	scope := &callScope{
		callTag:  fmt.Sprintf("PROCRUN_CALL_%d_%d", os.Getpid(), time.Now().UnixNano()),
		baseline: captureBaseline(myPid, myPgid),
	}
	activeScopes.Store(scope.callTag, scope)
	if cgroupBase != "" {
		dir := filepath.Join(cgroupBase, fmt.Sprintf("call-%d-%d", os.Getpid(), time.Now().UnixNano()))
		if err := os.Mkdir(dir, 0o755); err == nil {
			f, err := os.Open(dir)
			if err == nil {
				scope.cgDir = dir
				scope.cgFile = f
			} else {
				_ = os.Remove(dir)
			}
		}
	}
	return scope
}

func safeKill(pid int, sig syscall.Signal) error {
	if pid <= 1 {
		return errors.New("procrun: refusing to signal pid <= 1")
	}
	if pid == myPid {
		return errors.New("procrun: refusing to signal current process")
	}
	return syscall.Kill(pid, sig)
}

func safeKillGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 1 {
		return errors.New("procrun: refusing to signal process group <= 1")
	}
	if pgid == myPgid || pgid == myPid {
		return errors.New("procrun: refusing to signal current process group")
	}
	return syscall.Kill(-pgid, sig)
}

// TerminateProcessGroup kills a previously verified, owned process group.
// Callers must verify the leader identity immediately before calling it.
func TerminateProcessGroup(pgid int) error {
	return safeKillGroup(pgid, syscall.SIGKILL)
}

// ProcessGroupExists reports whether a process group is still present.
func ProcessGroupExists(pgid int) (bool, error) {
	err := safeKillGroup(pgid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	if errors.Is(err, syscall.EPERM) {
		return true, nil
	}
	return err == nil, err
}

func (s *callScope) reapZombies() {
	var ws syscall.WaitStatus
	s.knownPids.Range(func(key, _ any) bool {
		pid := key.(int)
		if pid > 1 && pid != s.childPid {
			_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		}
		return true
	})
}

func (s *callScope) cleanup() {
	if s.childPid > 1 {
		_ = safeKillGroup(s.childPid, syscall.SIGKILL)
		_ = safeKill(s.childPid, syscall.SIGKILL)
	}
	if s.cgDir != "" {
		s.cleanupCgroup()
	}
	s.cleanupLineage()
}

func (s *callScope) cleanupCgroup() {
	defer func() {
		_ = os.Remove(s.cgDir)
	}()
	killPath := filepath.Join(s.cgDir, "cgroup.kill")
	if _, err := os.Stat(killPath); err == nil {
		_ = os.WriteFile(killPath, []byte("1\n"), 0o644)
	} else {
		s.killCgroupProcs()
	}
	s.waitCgroupEmpty()
}

func (s *callScope) killCgroupProcs() {
	data, err := os.ReadFile(filepath.Join(s.cgDir, "cgroup.procs"))
	if err != nil {
		return
	}
	for _, field := range strings.Fields(string(data)) {
		if pid, err := strconv.Atoi(field); err == nil && pid > 1 {
			s.knownPids.Store(pid, struct{}{})
			_ = safeKillGroup(pid, syscall.SIGKILL)
			_ = safeKill(pid, syscall.SIGKILL)
		}
	}
}

func (s *callScope) reapCgroupProcs() {
	data, err := os.ReadFile(filepath.Join(s.cgDir, "cgroup.procs"))
	if err != nil {
		return
	}
	var ws syscall.WaitStatus
	for _, field := range strings.Fields(string(data)) {
		if pid, err := strconv.Atoi(field); err == nil && pid > 1 && pid != s.childPid {
			s.knownPids.Store(pid, struct{}{})
			_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		}
	}
}

func (s *callScope) waitCgroupEmpty() {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.reapCgroupProcs()
		data, _ := os.ReadFile(filepath.Join(s.cgDir, "cgroup.procs"))
		if len(strings.TrimSpace(string(data))) == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type procStat struct {
	state      string
	ppid       int
	pgrp       int
	sid        int
	startTicks uint64
}

func parseProcStat(pid int) (procStat, bool) {
	statPath := fmt.Sprintf("/proc/%d/stat", pid)
	data, err := os.ReadFile(statPath)
	if err != nil {
		return procStat{}, false
	}
	return parseProcStatData(data)
}

func parseProcStatData(data []byte) (procStat, bool) {
	sStr := string(data)
	rParen := strings.LastIndexByte(sStr, ')')
	if rParen < 0 || rParen+2 >= len(sStr) {
		return procStat{}, false
	}
	fields := strings.Fields(sStr[rParen+2:])
	if len(fields) < 20 {
		return procStat{}, false
	}
	ppid, err1 := strconv.Atoi(fields[1])
	pgrp, err2 := strconv.Atoi(fields[2])
	sid, err3 := strconv.Atoi(fields[3])
	ticks, err4 := strconv.ParseUint(fields[19], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return procStat{}, false
	}
	return procStat{
		state:      fields[0],
		ppid:       ppid,
		pgrp:       pgrp,
		sid:        sid,
		startTicks: ticks,
	}, true
}

func hasCallTag(pid int, tag string) bool {
	if tag == "" {
		return false
	}
	envBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return false
	}
	return bytes.Contains(envBytes, []byte(tag+"=1"))
}

func hasOtherActiveCallTag(pid int, currentTag string) bool {
	envBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return false
	}
	return hasOtherActiveCallTagFrom(envBytes, currentTag)
}

func hasOtherActiveCallTagFrom(envBytes []byte, currentTag string) bool {
	if bytes.Contains(envBytes, []byte(currentTag+"=1")) {
		return false
	}
	hasOther := false
	activeScopes.Range(func(key, value any) bool {
		tag := key.(string)
		if tag != currentTag && bytes.Contains(envBytes, []byte(tag+"=1")) {
			hasOther = true
			return false
		}
		return true
	})
	return hasOther
}

func (s *callScope) isDirectOrGroupDescendant(st procStat, myPid int) bool {
	if s.childPid > 1 && (st.ppid == s.childPid || st.pgrp == s.childPid) {
		return true
	}
	if s.childPgid > 1 && s.childPgid != myPgid && st.pgrp == s.childPgid {
		return true
	}
	if _, ok := s.knownPids.Load(st.ppid); ok && st.ppid != myPid {
		return true
	}
	return false
}

func isClaimedByOtherScope(st procStat, pid int, currentTag string) bool {
	claimed := false
	activeScopes.Range(func(key, value any) bool {
		other := value.(*callScope)
		if other.callTag == currentTag {
			return true
		}
		if other.childPid > 1 && st.pgrp == other.childPid {
			claimed = true
			return false
		}
		if other.childPgid > 1 && st.pgrp == other.childPgid {
			claimed = true
			return false
		}
		if _, ok := other.knownPids.Load(pid); ok {
			claimed = true
			return false
		}
		return true
	})
	return claimed
}

func (s *callScope) isReparentedDescendant(st procStat, pid, myPid int) bool {
	if st.ppid != myPid {
		return false
	}
	if hasOtherActiveCallTag(pid, s.callTag) || isClaimedByOtherScope(st, pid, s.callTag) {
		return false
	}
	return true
}

func (s *callScope) isBaselineMember(st procStat, pid int) bool {
	if s.baseline == nil {
		return false
	}
	baseTicks, exists := s.baseline[pid]
	return exists && baseTicks == st.startTicks
}

func (s *callScope) isDescendant(st procStat, pid, myPid int) bool {
	if s.isBaselineMember(st, pid) {
		return false
	}
	if s.isDirectOrGroupDescendant(st, myPid) {
		return true
	}
	if hasCallTag(pid, s.callTag) {
		return true
	}
	return s.isReparentedDescendant(st, pid, myPid)
}

func (s *callScope) isOrphanProcess(pid, myPid int) bool {
	if pid <= 1 || pid == myPid || pid == s.childPid {
		return false
	}
	if _, active := activePids.Load(pid); active {
		return false
	}
	st, ok := parseProcStat(pid)
	if !ok {
		return false
	}
	if !s.isDescendant(st, pid, myPid) {
		return false
	}
	s.knownPids.Store(pid, struct{}{})
	if st.state == "Z" {
		if st.ppid == myPid || (s.childPid > 1 && st.ppid == s.childPid) {
			var ws syscall.WaitStatus
			_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		}
		return false
	}
	return true
}

func killAndReapOrphan(pid int) {
	if pid <= 1 {
		return
	}
	if st, ok := parseProcStat(pid); ok {
		if st.pgrp > 1 && st.pgrp != myPgid && st.pgrp != myPid {
			_ = safeKillGroup(st.pgrp, syscall.SIGKILL)
		}
	}
	_ = safeKill(pid, syscall.SIGKILL)
	var ws syscall.WaitStatus
	for i := 0; i < 50; i++ {
		wpid, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		if wpid == pid || errors.Is(err, syscall.ECHILD) {
			break
		}
		time.Sleep(1 * time.Millisecond)
	}
}

func (s *callScope) scanAndCleanOrphans(myPid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	found := false
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if s.isOrphanProcess(pid, myPid) {
			found = true
			killAndReapOrphan(pid)
		}
	}
	return found
}

func (s *callScope) cleanupLineage() {
	myPid := os.Getpid()
	consecutiveClean := 0
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.reapZombies()
		if !s.scanAndCleanOrphans(myPid) {
			consecutiveClean++
			if consecutiveClean >= 2 {
				break
			}
		} else {
			consecutiveClean = 0
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.reapZombies()
}

// DefaultWaitDelay is the grace period granted to a cancelled subprocess before
// Go forcibly closes pipe descriptors.
const DefaultWaitDelay = 2 * time.Second

// ErrProcessFailed wraps a non-zero exit code.
var ErrProcessFailed = errors.New("procrun: process failed")

// ExitError records a process that finished with a non-zero exit code.
type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("procrun: exit %d: %s", e.Code, e.Stderr)
}

func (e *ExitError) ExitCode() int {
	return e.Code
}

// IsNotFound reports whether err represents an executable not found error.
func IsNotFound(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist)
}

// LookPath searches for an executable in the directories named by PATH.
func LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

// Options configures a subprocess execution.
type Options struct {
	// CgroupDir is an existing caller-owned cgroup for this process tree.
	CgroupDir string
	Dir       string
	Env       []string
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
	WaitDelay time.Duration
	Timeout   time.Duration
	// OnStart records a started child before Run waits for its exit.
	// An error terminates and reaps the process group.
	OnStart func(pid int) error
}

// Result captures the outcome of a subprocess execution.
type Result struct {
	ExitCode int
	Stdout   string
	Stderr   string
	Duration time.Duration
}

func cleanMinimalEnv() []string {
	return cleanMinimalEnvFrom(os.Environ())
}

func cleanMinimalEnvFrom(raw []string) []string {
	allowed := map[string]bool{"PATH": true, "HOME": true, "USER": true, "TMPDIR": true}
	var env []string
	for _, kv := range raw {
		eq := strings.IndexByte(kv, '=')
		if eq > 0 && allowed[kv[:eq]] {
			env = append(env, kv)
		}
	}
	hasPath := false
	hasHome := false
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			hasPath = true
		} else if strings.HasPrefix(e, "HOME=") {
			hasHome = true
		}
	}
	if !hasPath {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	if !hasHome {
		env = append(env, "HOME=/tmp")
	}
	return env
}

func prepareEnv(optEnv []string, scope *callScope) []string {
	var env []string
	if len(optEnv) > 0 {
		env = append([]string(nil), optEnv...)
	} else {
		env = cleanMinimalEnv()
	}
	if scope != nil && scope.callTag != "" {
		env = append(env, scope.callTag+"=1")
	}
	return env
}

func prepareSysProcAttr(scope *callScope) *syscall.SysProcAttr {
	attr := &syscall.SysProcAttr{Setpgid: true}
	if scope != nil && scope.cgFile != nil {
		attr.UseCgroupFD = true
		attr.CgroupFD = int(scope.cgFile.Fd())
	}
	return attr
}

func prepareCmd(cmd *exec.Cmd, opt Options, stdoutBuf, stderrBuf io.Writer, scope *callScope) {
	cmd.Dir = opt.Dir
	cmd.Env = prepareEnv(opt.Env, scope)
	cmd.Stdin = opt.Stdin

	cmd.Stdout = stdoutBuf
	if opt.Stdout != nil {
		cmd.Stdout = opt.Stdout
	}
	cmd.Stderr = stderrBuf
	if opt.Stderr != nil {
		cmd.Stderr = opt.Stderr
	}

	cmd.SysProcAttr = prepareSysProcAttr(scope)
	cmd.Cancel = func() error {
		if cmd.Process != nil && cmd.Process.Pid > 1 {
			return safeKillGroup(cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = opt.WaitDelay
	if cmd.WaitDelay <= 0 {
		cmd.WaitDelay = DefaultWaitDelay
	}
}

func handleExit(err error, cmd *exec.Cmd, res *Result) error {
	if err == nil {
		res.ExitCode = 0
		return nil
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		if cmd != nil && cmd.ProcessState != nil && cmd.ProcessState.Exited() {
			res.ExitCode = cmd.ProcessState.ExitCode()
			if res.ExitCode == 0 {
				return nil
			}
			return &ExitError{Code: res.ExitCode, Stderr: res.Stderr}
		}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return &ExitError{Code: res.ExitCode, Stderr: res.Stderr}
	}
	res.ExitCode = -1
	return err
}

// DefaultTimeout is applied when opt.Timeout is not set or <= 0.
const DefaultTimeout = 5 * time.Minute

var defaultTimeout = DefaultTimeout

func resolveContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		return context.WithTimeout(ctx, defaultTimeout)
	}
	return ctx, func() {}
}

// Run executes prog with args under ctx, applying process-group isolation and cancellation.
func sampleChildStat(scope *callScope, childPid int) {
	scope.childPid = childPid
	scope.knownPids.Store(childPid, struct{}{})
	st, ok := parseProcStat(childPid)
	if !ok {
		return
	}
	if st.pgrp > 1 && st.pgrp != myPgid {
		scope.childPgid = st.pgrp
	}
	scope.childSid = st.sid
}

func Run(ctx context.Context, opt Options, prog Program, args ...string) (Result, error) {
	if !atomic.CompareAndSwapInt32(&activeCall, 0, 1) {
		return Result{}, ErrCallActive
	}
	defer atomic.StoreInt32(&activeCall, 0)

	if prog.IsZero() {
		return Result{}, errors.New("procrun: empty program")
	}
	ctx, cancel := resolveContext(ctx, opt.Timeout)
	defer cancel()

	scope, err := scopeForOptions(opt)
	if err != nil {
		return Result{}, err
	}
	cmd := exec.CommandContext(ctx, prog.path, args...)
	var stdoutBuf, stderrBuf bytes.Buffer
	prepareCmd(cmd, opt, &stdoutBuf, &stderrBuf, scope)

	start := time.Now()
	err = cmd.Start()
	if scope.cgFile != nil {
		_ = scope.cgFile.Close()
		scope.cgFile = nil
	}
	if err != nil {
		activeScopes.Delete(scope.callTag)
		if scope.cgDir != "" {
			_ = os.Remove(scope.cgDir)
		}
		return Result{Duration: time.Since(start)}, err
	}

	childPid := cmd.Process.Pid
	sampleChildStat(scope, childPid)
	activePids.Store(childPid, true)
	defer func() {
		activePids.Delete(childPid)
		scope.cleanup()
		activeScopes.Delete(scope.callTag)
	}()

	if err := callOnStart(opt.OnStart, childPid); err != nil {
		cancel()
		_ = cmd.Wait()
		return Result{Duration: time.Since(start)}, fmt.Errorf("procrun: record child: %w", err)
	}

	waitErr := cmd.Wait()
	duration := time.Since(start)

	res := Result{Duration: duration}
	if opt.Stdout == nil {
		res.Stdout = stdoutBuf.String()
	}
	if opt.Stderr == nil {
		res.Stderr = stderrBuf.String()
	}

	exitErr := handleExit(waitErr, cmd, &res)
	return res, exitErr
}

func callOnStart(callback func(int) error, pid int) error {
	if callback == nil {
		return nil
	}
	return callback(pid)
}

// Output runs prog with args and returns stdout bytes.
func Output(ctx context.Context, opt Options, prog Program, args ...string) ([]byte, error) {
	var stdout bytes.Buffer
	opt.Stdout = &stdout
	_, err := Run(ctx, opt, prog, args...)
	return stdout.Bytes(), err
}

// CombinedOutput runs prog with args and returns combined stdout and stderr bytes.
func CombinedOutput(ctx context.Context, opt Options, prog Program, args ...string) ([]byte, error) {
	var buf bytes.Buffer
	opt.Stdout = &buf
	opt.Stderr = &buf
	_, err := Run(ctx, opt, prog, args...)
	return buf.Bytes(), err
}

func scopeForOptions(opt Options) (*callScope, error) {
	scope := createCallScope()
	if opt.CgroupDir == "" {
		return scope, nil
	}
	if scope.cgFile != nil {
		_ = scope.cgFile.Close()
	}
	if scope.cgDir != "" {
		_ = os.Remove(scope.cgDir)
	}
	scope.cgDir = ""
	f, err := os.Open(opt.CgroupDir)
	if err != nil {
		activeScopes.Delete(scope.callTag)
		return nil, err
	}
	scope.cgFile = f
	return scope, nil
}

// NewGHProgram creates the fixed read-only board GitHub CLI executable.
// Only cmd/factoryboard is authorized to call this constructor.
func NewGHProgram() Program { return Program{path: "gh"} }

// NewRecordingPythonProgram selects the fixed interpreter in the one-shot
// recording publisher image. Only cmd/recording-publisher may construct it.
func NewRecordingPythonProgram() Program { return Program{path: "/usr/bin/python3"} }
