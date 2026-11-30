package procrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func NewTestProgram(path string) Program {
	return Program{path: path}
}

func TestProcrun_SuccessAndOutput(t *testing.T) {
	ctx := context.Background()
	res, err := Run(ctx, Options{}, NewTestProgram("/bin/echo"), "hello", "world")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "hello world" {
		t.Fatalf("unexpected result: %+v", res)
	}

	out, err := Output(ctx, Options{}, NewTestProgram("/bin/echo"), "test-output")
	if err != nil || strings.TrimSpace(string(out)) != "test-output" {
		t.Fatalf("unexpected Output: %q, err: %v", string(out), err)
	}

	comb, err := CombinedOutput(ctx, Options{}, NewTestProgram("/bin/echo"), "test-combined")
	if err != nil || strings.TrimSpace(string(comb)) != "test-combined" {
		t.Fatalf("unexpected CombinedOutput: %q, err: %v", string(comb), err)
	}
}

func TestProcrun_ExitError(t *testing.T) {
	ctx := context.Background()
	res, err := Run(ctx, Options{}, NewTestProgram("/bin/sh"), "-c", "echo 'failed msg' >&2; exit 42")
	if err == nil {
		t.Fatal("expected error on exit 42")
	}
	if res.ExitCode != 42 {
		t.Fatalf("expected exit code 42, got %d", res.ExitCode)
	}
	if !strings.Contains(res.Stderr, "failed msg") {
		t.Fatalf("expected stderr in result, got: %q", res.Stderr)
	}
}

func waitForPID(t *testing.T, startedMarker, pidFile string, deadline time.Time) int {
	for {
		if _, err := os.Stat(startedMarker); err == nil {
			if fi, err := os.Stat(pidFile); err == nil && fi.Size() > 0 {
				data, err := os.ReadFile(pidFile)
				if err == nil {
					var childPid int
					if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &childPid); err == nil && childPid > 0 {
						return childPid
					}
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for process to start and record PID")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func assertProcessDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	start := time.Now()
	for time.Since(start) < timeout {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("child process %d still alive after %v", pid, timeout)
}

func TestProcrun_TableDrivenCancellationTerminatesProcessGroup(t *testing.T) {
	cases := []struct {
		name       string
		scriptBody string
	}{
		{
			name: "background_child_sleep",
			scriptBody: `#!/bin/sh
touch "$1"
sleep 60 &
echo $! > "$2"
wait
`,
		},
		{
			name: "nested_subshell_with_pipes",
			scriptBody: `#!/bin/sh
touch "$1"
( sleep 60 ) &
echo $! > "$2"
wait
`,
		},
		{
			name: "hook_simulator",
			scriptBody: `#!/bin/sh
touch "$1"
sh -c 'sleep 60' &
echo $! > "$2"
wait
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			startedMarker := filepath.Join(dir, "started.marker")
			pidFile := filepath.Join(dir, "child.pid")
			scriptPath := filepath.Join(dir, "run.sh")
			if err := os.WriteFile(scriptPath, []byte(tc.scriptBody), 0o755); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			errCh := make(chan error, 1)
			go func() {
				_, err := Run(ctx, Options{Dir: dir}, NewTestProgram(scriptPath), startedMarker, pidFile)
				errCh <- err
			}()

			childPid := waitForPID(t, startedMarker, pidFile, time.Now().Add(5*time.Second))
			if err := syscall.Kill(childPid, 0); err != nil {
				t.Fatalf("child process %d should be running: %v", childPid, err)
			}

			cancelStart := time.Now()
			cancel()

			select {
			case <-errCh:
				elapsed := time.Since(cancelStart)
				if elapsed > 1500*time.Millisecond {
					t.Fatalf("cancellation took %v (> 1.5s limit), process group kill likely missing", elapsed)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("process did not terminate after cancellation")
			}

			assertProcessDead(t, childPid, 2*time.Second)
		})
	}
}

func TestProcrun_ParentExitsFirstGrandchildKilled(t *testing.T) {
	dir := t.TempDir()
	startedMarker := filepath.Join(dir, "started.marker")
	pidFile := filepath.Join(dir, "child.pid")
	scriptPath := filepath.Join(dir, "early_exit.sh")
	script := `#!/bin/sh
touch "$1"
sleep 60 >/dev/null 2>&1 < /dev/null &
echo $! > "$2"
exit 0
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := Run(context.Background(), Options{Dir: dir}, NewTestProgram(scriptPath), startedMarker, pidFile)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("unexpected failure: res=%+v, err=%v", res, err)
	}

	childPid := waitForPID(t, startedMarker, pidFile, time.Now().Add(5*time.Second))
	assertProcessDead(t, childPid, 2*time.Second)
}

func TestProcrun_CancelAfterParentExit(t *testing.T) {
	dir := t.TempDir()
	startedMarker := filepath.Join(dir, "started.marker")
	pidFile := filepath.Join(dir, "child.pid")
	scriptPath := filepath.Join(dir, "cancel_after.sh")
	script := `#!/bin/sh
touch "$1"
sleep 60 >/dev/null 2>&1 < /dev/null &
echo $! > "$2"
exit 0
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	res, err := Run(ctx, Options{Dir: dir}, NewTestProgram(scriptPath), startedMarker, pidFile)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("unexpected failure: res=%+v, err=%v", res, err)
	}
	cancel()

	childPid := waitForPID(t, startedMarker, pidFile, time.Now().Add(5*time.Second))
	assertProcessDead(t, childPid, 2*time.Second)
}

func TestProcrun_RetainedPipesTerminatedWithinWaitDelay(t *testing.T) {
	dir := t.TempDir()
	startedMarker := filepath.Join(dir, "started.marker")
	pidFile := filepath.Join(dir, "child.pid")
	scriptPath := filepath.Join(dir, "retained_pipes.sh")
	script := `#!/bin/sh
touch "$1"
( sleep 60 ) >&1 &
echo $! > "$2"
exit 0
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	opt := Options{Dir: dir, WaitDelay: 500 * time.Millisecond}
	start := time.Now()
	res, err := Run(context.Background(), opt, NewTestProgram(scriptPath), startedMarker, pidFile)
	elapsed := time.Since(start)

	if err != nil && res.ExitCode != 0 {
		t.Logf("completed with error: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("execution took %v, WaitDelay did not terminate child pipes promptly", elapsed)
	}

	childPid := waitForPID(t, startedMarker, pidFile, time.Now().Add(5*time.Second))
	assertProcessDead(t, childPid, 2*time.Second)
}

func TestProcrun_MinimalEnvironmentScrubsSecrets(t *testing.T) {
	t.Setenv("FACTORY_LEAKED_SECRET", "super-secret-token")
	t.Setenv("PATH", "/usr/bin:/bin")

	// 1. Nil Env
	res, err := Run(context.Background(), Options{}, NewTestProgram("/bin/sh"), "-c", "echo FACTORY_SECRET=$FACTORY_LEAKED_SECRET; echo PATH_SET=${PATH:+yes}")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if strings.Contains(res.Stdout, "super-secret-token") {
		t.Fatalf("procrun with nil Env leaked parent FACTORY_* secret into child: %q", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "PATH_SET=yes") {
		t.Fatalf("procrun with nil Env failed to provide PATH: %q", res.Stdout)
	}

	// 2. Empty Env slice
	res2, err := Run(context.Background(), Options{Env: []string{}}, NewTestProgram("/bin/sh"), "-c", "echo FACTORY_SECRET=$FACTORY_LEAKED_SECRET; echo PATH_SET=${PATH:+yes}")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if strings.Contains(res2.Stdout, "super-secret-token") {
		t.Fatalf("procrun with empty Env leaked parent FACTORY_* secret into child: %q", res2.Stdout)
	}
}

func TestProcrun_OptionTimeout(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	_, err := Run(ctx, Options{Timeout: 500 * time.Millisecond}, NewTestProgram("/bin/sleep"), "10")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from procrun Options.Timeout")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected timeout within ~500ms, took %v", elapsed)
	}
}

func TestProcrun_SetsidDescendantKilled(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "setsid.pid")
	script := fmt.Sprintf("setsid sh -c 'echo $$ > %s; exec sleep 30' & sleep 0.3", pidFile)
	_, err := Run(context.Background(), Options{}, NewTestProgram("/bin/sh"), "-c", script)
	if err != nil {
		t.Fatalf("unexpected error running script: %v", err)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read pidFile: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("invalid pid in file: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	// Verify the setsid process was terminated and is not running
	err = syscall.Kill(pid, 0)
	if err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("setsid process %d survived procrun execution", pid)
	}
}

func TestProcrun_HelpersCoverage(t *testing.T) {
	exitErr := &ExitError{Code: 42, Stderr: "something went wrong"}
	if exitErr.ExitCode() != 42 {
		t.Fatalf("want 42, got %d", exitErr.ExitCode())
	}
	if !strings.Contains(exitErr.Error(), "42") || !strings.Contains(exitErr.Error(), "something went wrong") {
		t.Fatalf("unexpected error string: %s", exitErr.Error())
	}

	if !IsNotFound(os.ErrNotExist) {
		t.Fatal("expected IsNotFound(os.ErrNotExist) to be true")
	}
	if IsNotFound(errors.New("other error")) {
		t.Fatal("expected IsNotFound(other error) to be false")
	}

	shPath, err := LookPath("sh")
	if err != nil || shPath == "" {
		t.Fatalf("expected LookPath(sh) to find sh, got %q, %v", shPath, err)
	}
}

func TestProcrun_PreservesCallerDeadlineLongerThanDefaultTimeout(t *testing.T) {
	orig := defaultTimeout
	defaultTimeout = 50 * time.Millisecond
	defer func() { defaultTimeout = orig }()

	deadline := time.Now().Add(500 * time.Millisecond)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	// Child runs for 150ms, longer than defaultTimeout (50ms) but shorter than caller deadline (500ms)
	res, err := Run(ctx, Options{}, NewTestProgram("/bin/sleep"), "0.15")
	if err != nil {
		t.Fatalf("unexpected error (caller deadline was shortened): %v, res: %+v", err, res)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected exit code 0, got %d", res.ExitCode)
	}
}

func TestProcrun_DefaultTimeoutWhenNoDeadline(t *testing.T) {
	ctx := context.Background()
	_, err := Run(ctx, Options{Timeout: 100 * time.Millisecond}, NewTestProgram("/bin/sleep"), "5")
	if err == nil {
		t.Fatal("expected timeout error")
	}
}

func TestCleanupOrphans_TerminatesNestedSetsidTree(t *testing.T) {
	// Start an unrelated sibling process directly (outside procrun)
	siblingCmd := exec.Command("sleep", "30")
	if err := siblingCmd.Start(); err != nil {
		t.Fatalf("failed to start sibling: %v", err)
	}
	defer func() {
		if siblingCmd.Process != nil {
			_ = siblingCmd.Process.Kill()
			_ = siblingCmd.Wait()
		}
	}()

	siblingPid := siblingCmd.Process.Pid
	if err := syscall.Kill(siblingPid, 0); err != nil {
		t.Fatalf("sibling process not running: %v", err)
	}

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "leaf.pid")
	spawnScript := filepath.Join(dir, "spawn.sh")
	scriptContent := fmt.Sprintf(`#!/bin/sh
depth="$1"
if [ "$depth" -ge 8 ]; then
    echo $$ > %s
    exec sleep 30
fi
next=$((depth + 1))
env -i setsid "$0" "$next" &
sleep 0.05
`, pidFile)
	if err := os.WriteFile(spawnScript, []byte(scriptContent), 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := Run(context.Background(), Options{}, NewTestProgram(spawnScript), "1")
	if err != nil {
		t.Fatalf("unexpected error running spawn script: %v", err)
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read leaf pidFile: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("invalid leaf pid: %v", err)
	}

	time.Sleep(50 * time.Millisecond)
	err = syscall.Kill(pid, 0)
	if err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("leaf process %d survived procrun execution", pid)
	}

	// Verify unrelated sibling is STILL RUNNING!
	if err := syscall.Kill(siblingPid, 0); err != nil {
		t.Fatalf("unrelated sibling process %d was killed by procrun cleanup: %v", siblingPid, err)
	}
}

func TestProcrun_ConcurrentCallRefused(t *testing.T) {
	var startB = make(chan struct{})
	var doneA = make(chan struct{})
	var bErr error
	var bRes Result

	go func() {
		defer close(doneA)
		_, _ = Run(context.Background(), Options{Timeout: 1 * time.Second}, NewShellProgram(), "-c", "sleep 0.2")
	}()

	go func() {
		time.Sleep(30 * time.Millisecond)
		bRes, bErr = Run(context.Background(), Options{Timeout: 1 * time.Second}, NewShellProgram(), "-c", "echo hello")
		close(startB)
	}()

	<-startB
	if !errors.Is(bErr, ErrCallActive) {
		t.Fatalf("expected concurrent call B to return ErrCallActive, got err=%v res=%+v", bErr, bRes)
	}

	// Also verify Output and CombinedOutput fail closed when active
	if _, err := Output(context.Background(), Options{}, NewShellProgram(), "-c", "echo out"); !errors.Is(err, ErrCallActive) {
		t.Fatalf("expected Output during active call to return ErrCallActive, got %v", err)
	}
	if _, err := CombinedOutput(context.Background(), Options{}, NewShellProgram(), "-c", "echo comb"); !errors.Is(err, ErrCallActive) {
		t.Fatalf("expected CombinedOutput during active call to return ErrCallActive, got %v", err)
	}

	<-doneA

	// Sequential call after doneA must succeed
	seqRes, seqErr := Run(context.Background(), Options{Timeout: 1 * time.Second}, NewShellProgram(), "-c", "echo ok")
	if seqErr != nil || seqRes.ExitCode != 0 {
		t.Fatalf("expected sequential call after active call to succeed, got err=%v res=%+v", seqErr, seqRes)
	}
}

func TestCleanupOrphans_LauncherGroupDescendantTerminated(t *testing.T) {
	orig := cgroupBase
	cgroupBase = ""
	defer func() { cgroupBase = orig }()

	tmp := t.TempDir()
	pidFile := tmp + "/grandchild.pid"

	launcherPgid := myPgid
	script := fmt.Sprintf(`
env -i python3 -c '
import os, sys, time
pgid = int(sys.argv[1])
pidfile = sys.argv[2]
pid = os.fork()
if pid == 0:
    os.setpgid(0, pgid)
    with open(pidfile, "w") as f:
        f.write(str(os.getpid()))
    time.sleep(30)
    sys.exit(0)
sys.exit(0)
' %d %s
`, launcherPgid, pidFile)

	res, err := Run(context.Background(), Options{Timeout: 5 * time.Second}, NewShellProgram(), "-c", script)
	if err != nil {
		t.Fatalf("procrun failed: %v, res: %+v", err, res)
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read pidFile: %v", err)
	}
	gcPid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("invalid grandchild pid: %v", err)
	}

	time.Sleep(50 * time.Millisecond)
	errKill := syscall.Kill(gcPid, 0)
	if errKill == nil {
		_ = syscall.Kill(gcPid, syscall.SIGKILL)
		t.Fatalf("grandchild process %d in launcher group %d survived procrun cleanup", gcPid, launcherPgid)
	}
}

func TestProgram_MethodsAndConstructors(t *testing.T) {
	p := NewGitProgram()
	if p.Path() != "git" || p.String() != "git" || p.IsZero() {
		t.Fatalf("unexpected git program: %v", p)
	}
	var zero Program
	if !zero.IsZero() {
		t.Fatal("empty Program should be zero")
	}
	_ = NewTarProgram()
	_ = NewShellProgram()
	_ = NewRunnerProgram("runner")
	_ = NewRunnerProgram("prek")
	_ = NewRunnerProgram("/usr/local/bin/runner")
	_ = NewRunnerProgram("")
	assertRunnerPanic := func(path string) {
		t.Helper()
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("expected NewRunnerProgram(%q) to panic", path)
			}
		}()
		_ = NewRunnerProgram(path)
	}
	assertRunnerPanic("fake-runner")
	assertRunnerPanic("runner-exploit")
	assertRunnerPanic("prek-hack")
	assertRunnerPanic("git")
	_ = NewBazelProgram("")
	_ = NewOpenCodeProgram("")
	_ = NewDuProgram()
}

func TestCallScope_CgroupAndDirHelpers(t *testing.T) {
	if isWritableDir("") {
		t.Fatal("expected isWritableDir(\"\") to be false")
	}
	tmp := t.TempDir()
	if !isWritableDir(tmp) {
		t.Fatal("expected isWritableDir(tmp) to be true")
	}
	notDir := filepath.Join(tmp, "file.txt")
	_ = os.WriteFile(notDir, []byte("x"), 0o644)
	if isWritableDir(notDir) {
		t.Fatal("expected isWritableDir(file) to be false")
	}

	scope := &callScope{
		cgDir:   filepath.Join(tmp, "cg"),
		callTag: "TEST_TAG",
	}
	if err := os.MkdirAll(scope.cgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Test cgroup.kill branch
	killFile := filepath.Join(scope.cgDir, "cgroup.kill")
	_ = os.WriteFile(killFile, []byte(""), 0o644)
	scope.cleanupCgroup()

	// Test killCgroupProcs branch
	scope.cgDir = filepath.Join(tmp, "cg2")
	_ = os.MkdirAll(scope.cgDir, 0o755)
	procsFile := filepath.Join(scope.cgDir, "cgroup.procs")
	_ = os.WriteFile(procsFile, []byte("999999\n"), 0o644)
	scope.cleanupCgroup()

	// Test createCallScope with cgroupBase set
	oldBase := cgroupBase
	defer func() { cgroupBase = oldBase }()
	cgroupBase = tmp
	s2 := createCallScope()
	defer activeScopes.Delete(s2.callTag)
	if s2.cgDir != "" {
		s2.cleanupCgroup()
	}

	// Test hasCallTag empty and procstat branches
	if hasCallTag(os.Getpid(), "") {
		t.Fatal("expected empty tag to be false")
	}
	_ = hasCallTag(-1, "TAG")

	myPid := os.Getpid()
	if s2.isOrphanProcess(0, myPid) || s2.isOrphanProcess(myPid, myPid) {
		t.Fatal("expected 0 and myPid not to be orphans")
	}

	// Test Run with empty program
	_, err := Run(context.Background(), Options{}, Program{})
	if err == nil {
		t.Fatal("expected error running empty program")
	}
}

func TestIsOrphanProcess_RefusesPidOneWithZeroChildPid(t *testing.T) {
	scope := &callScope{
		childPid: 0,
		callTag:  "TEST_TAG",
	}
	myPid := os.Getpid()
	if scope.isOrphanProcess(1, myPid) {
		t.Fatal("isOrphanProcess(1, myPid) returned true for childPid 0; PID 1 must never be an orphan")
	}
	if scope.isOrphanProcess(0, myPid) {
		t.Fatal("isOrphanProcess(0, myPid) returned true for childPid 0; PID 0 must never be an orphan")
	}
	if scope.isOrphanProcess(-1, myPid) {
		t.Fatal("isOrphanProcess(-1, myPid) returned true for childPid 0; negative PID must never be an orphan")
	}
}

func TestSafeKill_RefusesNonPositivePids(t *testing.T) {
	if err := safeKill(1, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKill(1) to be refused")
	}
	if err := safeKill(0, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKill(0) to be refused")
	}
	if err := safeKill(-1, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKill(-1) to be refused")
	}
	if err := safeKillGroup(1, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKillGroup(1) to be refused")
	}
	if err := safeKillGroup(0, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKillGroup(0) to be refused")
	}
	if err := safeKillGroup(-1, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKillGroup(-1) to be refused")
	}
}

func TestProcrun_StaticGuard_NoRawNegativeSyscallKill(t *testing.T) {
	candidates := []string{
		"procrun.go",
		filepath.Join("internal", "procrun", "procrun.go"),
	}
	if dir := os.Getenv("TEST_SRCDIR"); dir != "" {
		ws := os.Getenv("TEST_WORKSPACE")
		if ws != "" {
			candidates = append(candidates, filepath.Join(dir, ws, "internal", "procrun", "procrun.go"))
		}
		candidates = append(candidates, filepath.Join(dir, "_main", "internal", "procrun", "procrun.go"))
	}
	var path string
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			path = c
			break
		}
	}
	if path == "" {
		t.Fatalf("procrun.go not found in runfiles or source (tried %v)", candidates)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("failed to parse %s: %v", path, err)
	}

	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if !ok || (pkgIdent.Name != "syscall" && pkgIdent.Name != "unix") || sel.Sel.Name != "Kill" {
			return true
		}
		if len(call.Args) < 1 {
			return true
		}
		switch arg := call.Args[0].(type) {
		case *ast.BasicLit:
			t.Fatalf("literal target passed to %s.Kill at %v: %s", pkgIdent.Name, fset.Position(arg.Pos()), arg.Value)
		case *ast.UnaryExpr:
			if arg.Op == token.SUB {
				if _, isLit := arg.X.(*ast.BasicLit); isLit {
					t.Fatalf("negative literal target passed to %s.Kill at %v", pkgIdent.Name, fset.Position(arg.Pos()))
				}
			}
		}
		return true
	})
}

func TestProcrun_ScopedReaping_DoesNotStealSiblingExitStatus(t *testing.T) {
	sibling := exec.Command("true")
	if err := sibling.Start(); err != nil {
		t.Fatalf("failed to start sibling: %v", err)
	}

	time.Sleep(50 * time.Millisecond)

	scope := &callScope{
		childPid: os.Getpid() + 999999,
		callTag:  "UNRELATED_CALL",
	}
	scope.reapZombies()

	err := sibling.Wait()
	if err != nil {
		t.Fatalf("sibling.Wait() failed (exit status stolen by reapZombies): %v", err)
	}
}

func TestCleanupOrphans_WithoutCgroup_ClearsEnvSetsid(t *testing.T) {
	orig := cgroupBase
	cgroupBase = ""
	defer func() { cgroupBase = orig }()

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "leaf.pid")
	spawnScript := filepath.Join(dir, "spawn.sh")
	scriptContent := fmt.Sprintf(`#!/bin/sh
depth="$1"
if [ "$depth" -ge 4 ]; then
    echo $$ > %s
    exec sleep 30
fi
next=$((depth + 1))
env -i setsid "$0" "$next" &
sleep 0.05
`, pidFile)
	if err := os.WriteFile(spawnScript, []byte(scriptContent), 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := Run(context.Background(), Options{}, NewTestProgram(spawnScript), "1")
	if err != nil {
		t.Fatalf("unexpected error running spawn script: %v", err)
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read leaf pid: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))

	time.Sleep(50 * time.Millisecond)
	err = syscall.Kill(pid, 0)
	if err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("leaf process %d survived procrun cleanup when env was cleared and cgroup unavailable", pid)
	}
}

func TestIsDescendant_EqualStartTicksInLauncherGroupOwned(t *testing.T) {
	s := createCallScope()
	defer activeScopes.Delete(s.callTag)

	st := procStat{
		state:      "S",
		ppid:       myPid,
		pgrp:       myPgid,
		startTicks: 500,
	}

	if !s.isDescendant(st, 99999, myPid) {
		t.Fatalf("expected descendant with equal startTicks in launcher group to be owned, got false")
	}
}

func TestIsDescendant_BaselineMemberNotOwned(t *testing.T) {
	s := createCallScope()
	defer activeScopes.Delete(s.callTag)

	s.baseline = map[int]uint64{
		99998: 450,
	}
	st := procStat{
		state:      "S",
		ppid:       myPid,
		pgrp:       myPgid,
		startTicks: 450,
	}

	if s.isDescendant(st, 99998, myPid) {
		t.Fatalf("expected baseline member to not be owned, got true")
	}
}

func TestIsDescendant_NewUnrelatedProcessInCallerGroupNotOwned(t *testing.T) {
	// Arrange: a sibling CLI starts after the worker's baseline snapshot.
	s := &callScope{baseline: map[int]uint64{}, childPid: 10000}
	st := procStat{ppid: myPid + 100000, pgrp: myPgid, startTicks: 500}

	// Act
	owned := s.isDescendant(st, 99998, myPid)

	// Assert
	if owned {
		t.Fatal("unrelated process in caller group must not be treated as a worker descendant")
	}
}

func init() {
	mode := os.Getenv("TEST_PROCRUN_HELPER")
	if mode == "" {
		return
	}
	pgid, _ := strconv.Atoi(os.Getenv("TARGET_PGID"))
	pidFile := os.Getenv("PID_FILE")
	ackFile := os.Getenv("ACK_FILE")
	pgidFile := os.Getenv("PGID_FILE")

	switch mode {
	case "helper_leaf":
		if err := syscall.Setpgid(0, pgid); err != nil {
			os.Exit(2)
		}
		curPgid, err := syscall.Getpgid(0)
		if err != nil || curPgid != pgid {
			os.Exit(3)
		}
		if pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o644)
		}
		if pgidFile != "" {
			_ = os.WriteFile(pgidFile, []byte(strconv.Itoa(curPgid)), 0o644)
		}
		if ackFile != "" {
			_ = os.WriteFile(ackFile, []byte("ok"), 0o644)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)

	case "helper_parent":
		if os.Getenv("PARENT_JOIN_PGID") == "1" {
			if err := syscall.Setpgid(0, pgid); err != nil {
				os.Exit(11)
			}
		}
		cmd := exec.Command(os.Args[0])
		cmd.Env = []string{
			"TEST_PROCRUN_HELPER=helper_leaf",
			"TARGET_PGID=" + strconv.Itoa(pgid),
			"PID_FILE=" + pidFile,
			"ACK_FILE=" + ackFile,
			"PGID_FILE=" + pgidFile,
		}
		if err := cmd.Start(); err != nil {
			os.Exit(12)
		}
		for i := 0; i < 100; i++ {
			if _, err := os.Stat(ackFile); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		os.Exit(0)
	}
}

func TestIsDescendant_CapturedLauncherGroupPreservesBaseline(t *testing.T) {
	s := createCallScope()
	defer activeScopes.Delete(s.callTag)

	s.childPgid = myPgid
	s.childPid = 10000

	basePid := 20000
	baseTicks := uint64(500)
	s.baseline[basePid] = baseTicks

	stBase := procStat{
		state:      "S",
		ppid:       1,
		pgrp:       myPgid,
		startTicks: baseTicks,
	}

	newPid := 30000
	stNew := procStat{
		state:      "S",
		ppid:       s.childPid,
		pgrp:       myPgid,
		startTicks: 600,
	}

	if s.isDescendant(stBase, basePid, myPid) {
		t.Fatalf("expected baseline member in launcher group to NOT be owned, got owned")
	}

	if !s.isDescendant(stNew, newPid, myPid) {
		t.Fatalf("expected new member in launcher group to be owned, got not owned")
	}
}

func TestCleanupOrphans_EnvClearedLauncherGroupDescendantTerminated(t *testing.T) {
	orig := cgroupBase
	cgroupBase = ""
	defer func() { cgroupBase = orig }()

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	ackFile := filepath.Join(dir, "grandchild.ack")
	pgidFile := filepath.Join(dir, "grandchild.pgid")

	launcherPgid := myPgid
	script := fmt.Sprintf("exec env -i TEST_PROCRUN_HELPER=helper_parent TARGET_PGID=%d PID_FILE=%s ACK_FILE=%s PGID_FILE=%s %s", launcherPgid, pidFile, ackFile, pgidFile, os.Args[0])

	res, err := Run(context.Background(), Options{Timeout: 5 * time.Second}, NewShellProgram(), "-c", script)
	if err != nil {
		t.Fatalf("procrun failed: %v, res: %+v", err, res)
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read pidFile: %v", err)
	}
	gcPid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("invalid grandchild pid: %v", err)
	}

	pgidData, err := os.ReadFile(pgidFile)
	if err != nil || strings.TrimSpace(string(pgidData)) != strconv.Itoa(launcherPgid) {
		t.Fatalf("grandchild process not in launcher pgid: recorded=%s launcher=%d (err: %v)", string(pgidData), launcherPgid, err)
	}

	time.Sleep(50 * time.Millisecond)
	errKill := syscall.Kill(gcPid, 0)
	if errKill == nil {
		_ = syscall.Kill(gcPid, syscall.SIGKILL)
		t.Fatalf("grandchild process %d in launcher group %d survived procrun cleanup", gcPid, launcherPgid)
	}

	if err := syscall.Kill(myPid, 0); err != nil {
		t.Fatalf("launcher process %d was unexpectedly signalled/killed: %v", myPid, err)
	}
}

func TestCleanupOrphans_CapturedLauncherGroupPreservesBaseline(t *testing.T) {
	orig := cgroupBase
	cgroupBase = ""
	defer func() { cgroupBase = orig }()

	dir := t.TempDir()
	basePidFile := filepath.Join(dir, "baseline.pid")
	baseAckFile := filepath.Join(dir, "baseline.ack")
	basePgidFile := filepath.Join(dir, "baseline.pgid")

	childPidFile := filepath.Join(dir, "child.pid")
	childAckFile := filepath.Join(dir, "child.ack")
	childPgidFile := filepath.Join(dir, "child.pgid")

	launcherPgid := myPgid

	baseCmd := exec.Command(os.Args[0])
	baseCmd.Env = []string{
		"TEST_PROCRUN_HELPER=helper_leaf",
		"TARGET_PGID=" + strconv.Itoa(launcherPgid),
		"PID_FILE=" + basePidFile,
		"ACK_FILE=" + baseAckFile,
		"PGID_FILE=" + basePgidFile,
	}
	if err := baseCmd.Start(); err != nil {
		t.Fatalf("failed to start baseline process: %v", err)
	}
	defer func() {
		if baseCmd.Process != nil {
			_ = syscall.Kill(baseCmd.Process.Pid, syscall.SIGKILL)
			_ = baseCmd.Wait()
		}
	}()

	for i := 0; i < 100; i++ {
		if _, err := os.Stat(baseAckFile); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	baseData, err := os.ReadFile(basePidFile)
	if err != nil {
		t.Fatalf("failed to read basePidFile: %v", err)
	}
	basePid, _ := strconv.Atoi(strings.TrimSpace(string(baseData)))

	if err := syscall.Kill(basePid, 0); err != nil {
		t.Fatalf("baseline process died prematurely: %v", err)
	}
	basePgidData, err := os.ReadFile(basePgidFile)
	if err != nil || strings.TrimSpace(string(basePgidData)) != strconv.Itoa(launcherPgid) {
		t.Fatalf("baseline process not in launcher pgid: recorded=%s launcher=%d (err: %v)", string(basePgidData), launcherPgid, err)
	}

	script := fmt.Sprintf("exec env -i TEST_PROCRUN_HELPER=helper_parent PARENT_JOIN_PGID=1 TARGET_PGID=%d PID_FILE=%s ACK_FILE=%s PGID_FILE=%s %s", launcherPgid, childPidFile, childAckFile, childPgidFile, os.Args[0])

	res, err := Run(context.Background(), Options{Timeout: 5 * time.Second}, NewShellProgram(), "-c", script)
	if err != nil {
		t.Fatalf("procrun failed: %v, res: %+v", err, res)
	}

	childData, err := os.ReadFile(childPidFile)
	if err != nil {
		t.Fatalf("failed to read childPidFile: %v", err)
	}
	childGcPid, _ := strconv.Atoi(strings.TrimSpace(string(childData)))
	childPgidData, err := os.ReadFile(childPgidFile)
	if err != nil || strings.TrimSpace(string(childPgidData)) != strconv.Itoa(launcherPgid) {
		t.Fatalf("child process not in launcher pgid: recorded=%s launcher=%d (err: %v)", string(childPgidData), launcherPgid, err)
	}

	time.Sleep(50 * time.Millisecond)

	if err := syscall.Kill(childGcPid, 0); err == nil {
		_ = syscall.Kill(childGcPid, syscall.SIGKILL)
		t.Fatalf("call descendant %d in launcher group %d survived procrun cleanup", childGcPid, launcherPgid)
	}

	if err := syscall.Kill(basePid, 0); err != nil {
		t.Fatalf("pre-existing baseline member %d in launcher group %d was erroneously killed by cleanup: %v", basePid, launcherPgid, err)
	}

	if err := syscall.Kill(myPid, 0); err != nil {
		t.Fatalf("launcher process %d was unexpectedly signalled/killed: %v", myPid, err)
	}
}

func TestProgram_BasenamePanics(t *testing.T) {
	assertPanic := func(fn func()) {
		t.Helper()
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic, got none")
			}
		}()
		fn()
	}
	assertPanic(func() { NewBazelProgram("/path/to/invalid-bin") })
	assertPanic(func() { NewOpenCodeProgram("/path/to/invalid-bin") })
}

func TestSafeKill_Guardrails(t *testing.T) {
	if err := safeKill(0, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKill(0) to fail")
	}
	if err := safeKill(1, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKill(1) to fail")
	}
	if err := safeKill(myPid, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKill(myPid) to fail")
	}
	if err := safeKillGroup(0, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKillGroup(0) to fail")
	}
	if err := safeKillGroup(1, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKillGroup(1) to fail")
	}
	if err := safeKillGroup(myPgid, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKillGroup(myPgid) to fail")
	}
	if err := safeKillGroup(myPid, syscall.Signal(0)); err == nil {
		t.Fatal("expected safeKillGroup(myPid) to fail")
	}
}

func TestRun_SerializationErrCallActive(t *testing.T) {
	if !atomic.CompareAndSwapInt32(&activeCall, 0, 1) {
		t.Fatal("failed setting activeCall")
	}
	_, err := Run(context.Background(), Options{}, NewTarProgram())
	atomic.StoreInt32(&activeCall, 0)
	if !errors.Is(err, ErrCallActive) {
		t.Fatalf("expected ErrCallActive, got %v", err)
	}
}

func TestParseProcStat_EdgeCases(t *testing.T) {
	if _, ok := parseProcStat(-1); ok {
		t.Fatal("expected false for invalid pid -1")
	}
	if _, ok := parseProcStat(0); ok {
		t.Fatal("expected false for pid 0")
	}
}

func TestScope_OtherActiveScopeClaiming(t *testing.T) {
	scope1 := &callScope{callTag: "SCOPE_1", childPid: 99998, childPgid: 99998}
	scope2 := &callScope{callTag: "SCOPE_2", childPid: 99997, childPgid: 99997}
	activeScopes.Store(scope1.callTag, scope1)
	activeScopes.Store(scope2.callTag, scope2)
	defer func() {
		activeScopes.Delete(scope1.callTag)
		activeScopes.Delete(scope2.callTag)
	}()

	st := procStat{pgrp: 99998, startTicks: 100}
	if !isClaimedByOtherScope(st, 12345, "SCOPE_2") {
		t.Fatal("expected st to be claimed by scope1")
	}
	if isClaimedByOtherScope(st, 12345, "SCOPE_1") {
		t.Fatal("expected st not to be claimed by self scope1")
	}
	scope1.knownPids.Store(54321, struct{}{})
	st2 := procStat{pgrp: 10, startTicks: 100}
	if !isClaimedByOtherScope(st2, 54321, "SCOPE_2") {
		t.Fatal("expected st2 to be claimed by knownPid in scope1")
	}

	if hasCallTag(os.Getpid(), "") {
		t.Fatal("expected hasCallTag with empty tag to be false")
	}
	if hasCallTag(-1, "NONEXISTENT_TAG") {
		t.Fatal("expected hasCallTag with invalid pid to be false")
	}
	if hasOtherActiveCallTag(-1, "ANY") {
		t.Fatal("expected hasOtherActiveCallTag with invalid pid to be false")
	}

	env := cleanMinimalEnv()
	hasPath, hasHome := false, false
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			hasPath = true
		}
		if strings.HasPrefix(e, "HOME=") {
			hasHome = true
		}
	}
	if !hasPath || !hasHome {
		t.Fatalf("expected PATH and HOME in minimal env: %v", env)
	}
}

func TestCgroup_DetectAndPureHelpers(t *testing.T) {
	origMount := cgroupMount
	origSelfPath := cgroupSelfPath
	origBase := cgroupBase
	defer func() {
		cgroupMount = origMount
		cgroupSelfPath = origSelfPath
		cgroupBase = origBase
	}()

	tmp := t.TempDir()

	// 1. Nonexistent cgroup self path
	cgroupSelfPath = filepath.Join(tmp, "nonexistent")
	if base := detectCgroupBase(); base != "" {
		t.Fatalf("expected empty cgroup base for nonexistent file, got %q", base)
	}

	// 2. Invalid cgroup file format (parseSelfCgroup returns "")
	cgroupSelfPath = filepath.Join(tmp, "invalid_cgroup")
	if err := os.WriteFile(cgroupSelfPath, []byte("invalid content without colons\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if base := detectCgroupBase(); base != "" {
		t.Fatalf("expected empty cgroup base for invalid content, got %q", base)
	}

	// 3. Unwritable cgroup path: probe parent is a regular file, so os.Mkdir fails with
	// ENOTDIR deterministically for every UID (including root and CAP_DAC_OVERRIDE).
	unwritablePath := filepath.Join(tmp, "unwritable_file")
	if err := os.WriteFile(unwritablePath, []byte("not_a_directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cgroupMount = unwritablePath
	cgroupSelfPath = filepath.Join(tmp, "valid_cgroup")
	if err := os.WriteFile(cgroupSelfPath, []byte("0::/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if isWritableDir(unwritablePath) {
		t.Fatal("expected isWritableDir on regular file to be false for all UIDs")
	}
	if base := detectCgroupBase(); base != "" {
		t.Fatalf("expected empty cgroup base for unwritable path, got %q", base)
	}

	// 4. Writable cgroup directory (isWritableDir returns true)
	writableDir := filepath.Join(tmp, "writable")
	if err := os.Mkdir(writableDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cgroupMount = writableDir
	if !isWritableDir(writableDir) {
		t.Fatal("expected isWritableDir on 0755 directory to be true")
	}
	if base := detectCgroupBase(); base != writableDir {
		t.Fatalf("expected cgroup base %q, got %q", writableDir, base)
	}

	// 5. parseSelfCgroup pure helper with various formats
	if got := parseSelfCgroup([]byte("1:name=systemd:/\n")); got != "" {
		t.Fatalf("expected empty for v1 cgroup, got %q", got)
	}
	if got := parseSelfCgroup([]byte("0::/user.slice/test\n")); got != filepath.Join(writableDir, "user.slice/test") {
		t.Fatalf("unexpected parsed path: %q", got)
	}
}

func TestPrepareSysProcAttr_WithAndWithoutCgroup(t *testing.T) {
	// 1. Without cgroup (nil scope)
	attrNil := prepareSysProcAttr(nil)
	if !attrNil.Setpgid || attrNil.UseCgroupFD {
		t.Fatal("expected Setpgid=true and UseCgroupFD=false for nil scope")
	}

	// 2. Without cgroup (nil cgFile)
	scopeNoCg := &callScope{}
	attrNoCg := prepareSysProcAttr(scopeNoCg)
	if !attrNoCg.Setpgid || attrNoCg.UseCgroupFD {
		t.Fatal("expected Setpgid=true and UseCgroupFD=false when cgFile is nil")
	}

	// 3. With cgroup file
	tmp := t.TempDir()
	f, err := os.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	scopeWithCg := &callScope{cgFile: f}
	attrWithCg := prepareSysProcAttr(scopeWithCg)
	if !attrWithCg.Setpgid || !attrWithCg.UseCgroupFD || attrWithCg.CgroupFD != int(f.Fd()) {
		t.Fatalf("expected UseCgroupFD=true and CgroupFD=%d, got %+v", int(f.Fd()), attrWithCg)
	}
}

func TestCallScope_CleanupBranches(t *testing.T) {
	tmp := t.TempDir()

	// 1. cleanup with cgDir present: exercises s.cleanupCgroup() invocation in scope.cleanup()
	scopeWithCg := &callScope{
		cgDir:   filepath.Join(tmp, "cleanup_cg"),
		callTag: "TAG_CLEANUP_CG",
	}
	if err := os.MkdirAll(scopeWithCg.cgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scopeWithCg.cleanup()

	// Postcondition: cgDir must be removed
	if _, err := os.Stat(scopeWithCg.cgDir); !os.IsNotExist(err) {
		t.Fatalf("expected cgDir %s to be removed by cleanup, got err: %v", scopeWithCg.cgDir, err)
	}

	// 2. cleanup with empty cgDir: exercises false branch of s.cgDir != ""
	scopeNoCg := &callScope{
		callTag: "TAG_CLEANUP_NOCG",
	}
	scopeNoCg.cleanup()

	// 3. Direct cleanupCgroup test: verifies cgroup directory removal directly
	directDir := filepath.Join(tmp, "cleanup_direct")
	if err := os.MkdirAll(directDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scopeDirect := &callScope{cgDir: directDir}
	scopeDirect.cleanupCgroup()
	if _, err := os.Stat(directDir); !os.IsNotExist(err) {
		t.Fatalf("expected directDir %s to be removed by cleanupCgroup, got err: %v", directDir, err)
	}
}

func TestParseProcStatData_EdgeCases(t *testing.T) {
	// Missing closing paren
	if _, ok := parseProcStatData([]byte("123 (comm S 1 2 3")); ok {
		t.Fatal("expected false for missing closing paren")
	}

	// Closing paren at end of string
	if _, ok := parseProcStatData([]byte("123 (comm)")); ok {
		t.Fatal("expected false for string ending at closing paren")
	}

	// Fewer than 20 fields
	if _, ok := parseProcStatData([]byte("123 (comm) S 1 2 3 4 5")); ok {
		t.Fatal("expected false for fewer than 20 fields")
	}

	// Non-integer fields
	if _, ok := parseProcStatData([]byte("123 (comm) S not_int not_int 3 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0")); ok {
		t.Fatal("expected false for non-integer stat fields")
	}

	// Valid stat data
	valid := []byte("123 (test_comm) R 10 20 30 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 999")
	st, ok := parseProcStatData(valid)
	if !ok {
		t.Fatal("expected true for valid stat data")
	}
	if st.state != "R" || st.ppid != 10 || st.pgrp != 20 || st.sid != 30 || st.startTicks != 999 {
		t.Fatalf("unexpected parsed procStat: %+v", st)
	}
}

func TestHasOtherActiveCallTag_Branches(t *testing.T) {
	// 1. Current tag in environ
	if hasOtherActiveCallTagFrom([]byte("CURRENT_TAG=1\x00OTHER=val\x00"), "CURRENT_TAG") {
		t.Fatal("expected false when environ matches current tag")
	}

	// 2. Other registered active call tag in environ
	otherScope := &callScope{callTag: "OTHER_REGISTERED"}
	activeScopes.Store("OTHER_REGISTERED", otherScope)
	defer activeScopes.Delete("OTHER_REGISTERED")

	if !hasOtherActiveCallTagFrom([]byte("OTHER_REGISTERED=1\x00"), "CURRENT_TAG") {
		t.Fatal("expected true when environ matches another registered active call tag")
	}

	// 3. Unrelated environ
	if hasOtherActiveCallTagFrom([]byte("FOO=BAR\x00BAZ=QUX\x00"), "CURRENT_TAG") {
		t.Fatal("expected false for unrelated environ")
	}
}

func TestCleanMinimalEnvFrom_Branches(t *testing.T) {
	// 1. Empty raw env: defaults PATH and HOME
	envEmpty := cleanMinimalEnvFrom([]string{})
	hasPath, hasHome := false, false
	for _, e := range envEmpty {
		if e == "PATH=/usr/local/bin:/usr/bin:/bin" {
			hasPath = true
		}
		if e == "HOME=/tmp" {
			hasHome = true
		}
	}
	if !hasPath || !hasHome {
		t.Fatalf("expected default PATH and HOME in empty env: %v", envEmpty)
	}

	// 2. Raw env with custom PATH, HOME, USER, TMPDIR and unallowed variables
	raw := []string{
		"PATH=/custom/bin",
		"HOME=/custom/home",
		"USER=testuser",
		"TMPDIR=/custom/tmp",
		"FORBIDDEN_VAR=secret",
		"MALFORMED_NO_EQUALS",
		"=EMPTY_KEY",
	}
	cleaned := cleanMinimalEnvFrom(raw)
	foundAllowed := 0
	for _, e := range cleaned {
		if strings.HasPrefix(e, "FORBIDDEN") || strings.HasPrefix(e, "MALFORMED") || strings.HasPrefix(e, "=") {
			t.Fatalf("unexpected unallowed entry in cleaned env: %q", e)
		}
		if strings.HasPrefix(e, "PATH=") || strings.HasPrefix(e, "HOME=") || strings.HasPrefix(e, "USER=") || strings.HasPrefix(e, "TMPDIR=") {
			foundAllowed++
		}
	}
	if foundAllowed != 4 {
		t.Fatalf("expected 4 allowed variables in cleaned env, got %d: %v", foundAllowed, cleaned)
	}

	// 3. prepareEnv with non-empty optEnv
	optEnv := prepareEnv([]string{"CUSTOM_VAR=value"}, nil)
	if len(optEnv) != 1 || optEnv[0] != "CUSTOM_VAR=value" {
		t.Fatalf("unexpected prepareEnv result: %v", optEnv)
	}
}

func TestCallScope_DescendantAndClaimedPredicates(t *testing.T) {
	myPid := os.Getpid()

	// 1. isDirectOrGroupDescendant
	s := &callScope{childPgid: 77777}
	if !s.isDirectOrGroupDescendant(procStat{pgrp: 77777}, myPid) {
		t.Fatal("expected true when pgrp matches childPgid")
	}
	s.knownPids.Store(66666, struct{}{})
	if !s.isDirectOrGroupDescendant(procStat{ppid: 66666}, myPid) {
		t.Fatal("expected true when ppid matches knownPid")
	}
	if s.isDirectOrGroupDescendant(procStat{ppid: myPid}, myPid) {
		t.Fatal("expected false when ppid is myPid")
	}

	// 2. isClaimedByOtherScope
	other := &callScope{callTag: "OTHER_CLAIM_TEST", childPgid: 55555}
	other.knownPids.Store(44444, struct{}{})
	activeScopes.Store("OTHER_CLAIM_TEST", other)
	defer activeScopes.Delete("OTHER_CLAIM_TEST")

	if !isClaimedByOtherScope(procStat{pgrp: 55555}, 100, "CURRENT") {
		t.Fatal("expected true when pgrp matches other.childPgid")
	}
	if !isClaimedByOtherScope(procStat{pgrp: 100}, 44444, "CURRENT") {
		t.Fatal("expected true when pid matches other.knownPids")
	}
	if isClaimedByOtherScope(procStat{pgrp: 55555}, 100, "OTHER_CLAIM_TEST") {
		t.Fatal("expected false when tag matches other scope")
	}

	// 4. isBaselineMember
	sNilBase := &callScope{}
	if sNilBase.isBaselineMember(procStat{startTicks: 500}, 100) {
		t.Fatal("expected false when baseline is nil")
	}

	// A reparented candidate is eligible until another scope claims its PID.
	sRep := &callScope{callTag: "REP_TAG", baseline: map[int]uint64{}}
	candidate := procStat{ppid: myPid, pgrp: 88888, startTicks: 500}
	if !sRep.isDescendant(candidate, 100, myPid) {
		t.Fatal("expected unclaimed reparented candidate to be eligible")
	}
	otherClaim := &callScope{callTag: "OTHER_CLAIM_SCOPE"}
	otherClaim.knownPids.Store(100, struct{}{})
	activeScopes.Store("OTHER_CLAIM_SCOPE", otherClaim)
	defer activeScopes.Delete("OTHER_CLAIM_SCOPE")
	if sRep.isDescendant(candidate, 100, myPid) {
		t.Fatal("expected other scope's claim to refuse the reparented candidate")
	}

	// 7. isOrphanProcess when pid is in activePids
	activePids.Store(99991, true)
	defer activePids.Delete(99991)
	if sRep.isOrphanProcess(99991, myPid) {
		t.Fatal("expected false for pid in activePids")
	}

	// 7b. isOrphanProcess for non-existent pid (parseProcStat fails)
	if sRep.isOrphanProcess(999999999, myPid) {
		t.Fatal("expected false for non-existent pid in isOrphanProcess")
	}

	// 8. sampleChildStat for invalid pid
	sStat := &callScope{}
	sampleChildStat(sStat, -1)
	if sStat.childPid != -1 {
		t.Fatalf("expected childPid=-1, got %d", sStat.childPid)
	}
}

func TestHandleExit_AndCmdCancel(t *testing.T) {
	// 1. handleExit with unrecognized error
	res := Result{}
	genericErr := errors.New("custom generic process failure")
	retErr := handleExit(genericErr, nil, &res)
	if !errors.Is(retErr, genericErr) {
		t.Fatalf("expected genericErr returned, got %v", retErr)
	}
	if res.ExitCode != -1 {
		t.Fatalf("expected ExitCode=-1 on unrecognized error, got %d", res.ExitCode)
	}

	// 2. cmd.Cancel when Process is nil
	cmd := &exec.Cmd{}
	prepareCmd(cmd, Options{}, &bytes.Buffer{}, &bytes.Buffer{}, &callScope{})
	if err := cmd.Cancel(); err != nil {
		t.Fatalf("expected nil from cmd.Cancel when Process is nil, got %v", err)
	}
}

func TestRun_CgroupStartFailureCleanup(t *testing.T) {
	origBase := cgroupBase
	defer func() { cgroupBase = origBase }()

	// Point cgroupBase to an ordinary temporary directory (not a cgroup filesystem)
	tempBase := t.TempDir()
	cgroupBase = tempBase

	// Snapshot activeScopes keys before Run to make postcondition 2 order-independent.
	initialScopes := make(map[any]bool)
	activeScopes.Range(func(key, _ any) bool {
		initialScopes[key] = true
		return true
	})

	_, err := Run(context.Background(), Options{}, NewShellProgram(), "-c", "exit 0")
	if err == nil {
		t.Fatal("expected error launching process when CgroupFD points to ordinary directory")
	}

	// Postcondition 1: The temporary cgroupBase must be empty (the created call directory must be removed on start failure).
	entries, readErr := os.ReadDir(tempBase)
	if readErr != nil {
		t.Fatalf("failed to read cgroupBase %s: %v", tempBase, readErr)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected cgroupBase %s to be empty after start failure, found %d entries: %v", tempBase, len(entries), names)
	}

	// Postcondition 2: Snapshot comparison - no scope may remain added to activeScopes after Run returns.
	var addedScopes []any
	activeScopes.Range(func(key, _ any) bool {
		if !initialScopes[key] {
			addedScopes = append(addedScopes, key)
		}
		return true
	})
	if len(addedScopes) != 0 {
		t.Fatalf("expected no scope to remain added to activeScopes after Run start failure, found added: %v", addedScopes)
	}
}

func TestOnStartReceivesLiveChildPID(t *testing.T) {
	// Arrange
	var observed int
	options := Options{OnStart: func(pid int) error {
		observed = pid
		return syscall.Kill(pid, 0)
	}}

	// Act
	_, err := Run(context.Background(), options, NewTestProgram("/bin/sh"), "-c", "sleep 0.1")

	// Assert
	if err != nil || observed <= 1 {
		t.Fatalf("pid=%d error=%v", observed, err)
	}
}

func TestOnStartFailureTerminatesChild(t *testing.T) {
	// Arrange
	var observed int
	cause := errors.New("recording failed")
	options := Options{OnStart: func(pid int) error {
		observed = pid
		return cause
	}}

	// Act
	_, err := Run(context.Background(), options, NewTestProgram("/bin/sh"), "-c", "sleep 30")

	// Assert
	if !errors.Is(err, cause) || syscall.Kill(observed, 0) == nil {
		t.Fatalf("pid=%d error=%v", observed, err)
	}
}

func TestNewPodmanProgramAcceptsPodman(t *testing.T) {
	// Arrange
	path := "/usr/bin/podman"

	// Act
	program := NewPodmanProgram(path)

	// Assert
	if program.Path() != path {
		t.Fatalf("path = %q", program.Path())
	}
}

func TestNewPodmanProgramRejectsOtherExecutable(t *testing.T) {
	// Arrange
	path := "/usr/bin/sh"

	// Act
	program := NewPodmanProgram(path)

	// Assert
	if !program.IsZero() {
		t.Fatal("non-Podman executable was authorized")
	}
}

func TestRunReturnsNonZeroExitCodeOnFailure(t *testing.T) {
	// Act
	res, err := Run(context.Background(), Options{}, NewTestProgram("/bin/sh"), "-c", "exit 7")

	// Assert
	if err == nil || res.ExitCode != 7 {
		t.Fatalf("ExitCode = %d, err = %v; want ExitCode 7 and non-nil error", res.ExitCode, err)
	}
}

func TestInitCgroupBaseRejectsNonCgroupDir(t *testing.T) {
	origMount := cgroupMount
	origSelfPath := cgroupSelfPath
	defer func() {
		cgroupMount = origMount
		cgroupSelfPath = origSelfPath
	}()

	writableDir := t.TempDir()
	selfFile := filepath.Join(t.TempDir(), "cgroup")
	if err := os.WriteFile(selfFile, []byte("0::/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cgroupMount = writableDir
	cgroupSelfPath = selfFile

	if got := detectCgroupBase(); got != writableDir {
		t.Fatalf("detectCgroupBase() = %q; want %q", got, writableDir)
	}
	if got := initCgroupBase(); got != "" {
		t.Fatalf("initCgroupBase() = %q; want empty for non-cgroup2 dir", got)
	}
	if probeCgroupStart(writableDir) {
		t.Fatal("probeCgroupStart() succeeded on non-cgroup2 dir")
	}
	entries, err := os.ReadDir(writableDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected clean writableDir after probe, got entries=%v err=%v", entries, err)
	}
}
