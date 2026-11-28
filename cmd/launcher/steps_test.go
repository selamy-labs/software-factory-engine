package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// S5: on a Batch VM the run budget counts from the VM's boot, which is no
// later than the task start Batch's maxRunDuration counts from, so a slow
// image pull no longer eats the upload reserve; off Batch, or with an
// uptime that is unreadable or not this task's VM, it counts from the
// launcher's start.
func TestWorkBudgetCountsFromTheBatchVMBoot(t *testing.T) {
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	launcherStart := now.Add(-10 * time.Minute)
	fromLauncher := time.Hour - UploadReserve - 10*time.Minute
	cases := []struct {
		name   string
		batch  bool
		uptime string // "" leaves the file absent
		want   time.Duration
	}{
		{"booted 4 min before the launcher", true, "840.25 1000.00\n", fromLauncher - 4*time.Minute - 250*time.Millisecond},
		{"not on Batch", false, "840 1000\n", fromLauncher},
		{"uptime unreadable", true, "", fromLauncher},
		{"uptime empty", true, "\n", fromLauncher},
		{"uptime malformed", true, "soon 1\n", fromLauncher},
		{"uptime negative", true, "-5 1\n", fromLauncher},
		{"boot after the launcher start", true, "60 1\n", fromLauncher},
		{"boot long before (not this task's VM)", true, "86400 1\n", fromLauncher},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			path := filepath.Join(t.TempDir(), "uptime")
			if tc.uptime != "" {
				if err := os.WriteFile(path, []byte(tc.uptime), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			old := uptimeFile
			uptimeFile = path
			t.Cleanup(func() { uptimeFile = old })
			a := bareAttempt(t, t.TempDir(), t.TempDir(), &factoryv1.JobRequest{RunBound: durationpb.New(time.Hour)})
			a.start, a.d.Now = launcherStart, func() time.Time { return now }
			a.d.Getenv = func(k credentials.Key) string {
				if tc.batch && k == credentials.KeyBatchTaskIndex {
					return "0"
				}
				return ""
			}

			// Act
			got := a.workBudget()

			// Assert
			if got != tc.want {
				t.Fatalf("budget %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBoundedGateContext(t *testing.T) {
	// Case 1: No deadline
	bg := context.Background()
	gateCtx, cancel := boundedGateContext(bg)
	defer cancel()
	if _, ok := gateCtx.Deadline(); ok {
		t.Fatal("expected no deadline on background context")
	}

	// Case 2: Deadline > packReserve
	longTimeout := 2 * time.Minute
	ctxWithLong, cancelLong := context.WithTimeout(bg, longTimeout)
	defer cancelLong()
	gateCtx2, cancel2 := boundedGateContext(ctxWithLong)
	defer cancel2()
	dl2, ok2 := gateCtx2.Deadline()
	if !ok2 {
		t.Fatal("expected deadline on gateCtx2")
	}
	remaining := time.Until(dl2)
	if remaining < time.Minute || remaining > longTimeout-defaultPackReserve {
		t.Fatalf("unexpected remaining deadline: %v", remaining)
	}

	// Case 3: Deadline <= packReserve
	ctxWithShort, cancelShort := context.WithTimeout(bg, 5*time.Second)
	defer cancelShort()
	gateCtx3, cancel3 := boundedGateContext(ctxWithShort)
	defer cancel3()
	if gateCtx3.Err() == nil {
		t.Fatal("expected immediately cancelled context for deadline <= packReserve")
	}
}

func TestAttemptBoundedGateContext_CustomPackReserve(t *testing.T) {
	bg := context.Background()
	a := &attempt{packReserve: 10 * time.Second}
	ctx, cancel := context.WithTimeout(bg, 15*time.Second)
	defer cancel()

	gateCtx, gateCancel := a.boundedGateContext(ctx)
	defer gateCancel()

	dl, ok := gateCtx.Deadline()
	if !ok {
		t.Fatal("expected deadline on gateCtx")
	}
	remaining := time.Until(dl)
	if remaining < 3*time.Second || remaining > 6*time.Second {
		t.Fatalf("unexpected remaining deadline with custom pack reserve: %v", remaining)
	}

	shortCtx, shortCancel := context.WithTimeout(bg, 5*time.Second)
	defer shortCancel()
	gateCtx2, gateCancel2 := a.boundedGateContext(shortCtx)
	defer gateCancel2()
	if gateCtx2.Err() == nil {
		t.Fatal("expected gateCtx2 to be cancelled immediately")
	}
}

func TestAgentErrorAndFileArgs(t *testing.T) {
	args := agentFileArgs([]string{"a.txt", "b.txt"})
	if len(args) != 4 || args[0] != "--file" || args[1] != "a.txt" || args[2] != "--file" || args[3] != "b.txt" {
		t.Fatalf("unexpected file args: %v", args)
	}

	if err := agentError(context.Background(), nil); err != nil {
		t.Fatalf("expected nil error, got: %v", err)
	}

	if err := agentError(context.Background(), exec.ErrNotFound); err == nil || !strings.Contains(err.Error(), "agent-cli-missing") {
		t.Fatalf("expected agent-cli-missing error, got: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := agentError(canceledCtx, context.Canceled); err == nil || !strings.Contains(err.Error(), "run-bound") {
		t.Fatalf("expected run-bound error, got: %v", err)
	}

	if err := agentError(context.Background(), errors.New("other")); err == nil || !strings.Contains(err.Error(), "agent-start-failed") {
		t.Fatalf("expected agent-start-failed error, got: %v", err)
	}
}

func TestReadAgentCommitSHA_Errors(t *testing.T) {
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "clone")
	a := bareAttempt(t, workdir, clone, &factoryv1.JobRequest{})

	// Missing .git/HEAD
	_, err := a.readAgentCommitSHA()
	if err == nil {
		t.Fatal("expected error reading missing .git/HEAD")
	}

	// Malformed .git/HEAD (not hex40)
	gitDir := filepath.Join(clone, ".git")
	_ = os.MkdirAll(gitDir, 0o755)
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("not-a-sha\n"), 0o644)
	_, err = a.readAgentCommitSHA()
	if err == nil {
		t.Fatal("expected error for malformed .git/HEAD")
	}
}

func TestAttachAgentObjects_StoreDirFallback(t *testing.T) {
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "clone")
	gitDir := filepath.Join(clone, ".git", "objects")
	_ = os.MkdirAll(gitDir, 0o755)
	a := bareAttempt(t, workdir, clone, &factoryv1.JobRequest{})
	a.storeDir = "" // Empty storeDir falls back to clone

	if err := a.attachAgentObjects(context.Background()); err != nil {
		t.Fatalf("expected attachAgentObjects to succeed with fallback, got: %v", err)
	}
	altFile := filepath.Join(clone, ".git", "objects", "info", "alternates")
	data, err := os.ReadFile(altFile)
	if err != nil {
		t.Fatalf("failed to read alternates file: %v", err)
	}
	if string(data) != gitDir+"\n" {
		t.Fatalf("unexpected alternates content: %q", string(data))
	}
}

func TestPackArtifact_DistinguishesWorkBudgetExpiryFromExplicitCancellation(t *testing.T) {
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "clone")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	g := fixture.Git{Dir: clone}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	parent := git(t, clone, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(clone, "README.md"), []byte("updated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-am", "update"); err != nil {
		t.Fatal(err)
	}
	head := git(t, clone, "rev-parse", "HEAD")

	req := &factoryv1.JobRequest{
		ParentSha: parent,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.packReserve = 2 * time.Second

	// Case 1: Explicit cancellation before packing
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err := a.packArtifact(canceledCtx, head, fixture.CommitMessage{Subject: "update"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on explicit cancellation, got: %v", err)
	}
	if a.artifact != nil {
		t.Fatalf("expected nil artifact on explicit cancellation, got: %+v", a.artifact)
	}

	// Case 2: Work-budget expired for gates, but packing reserve remains in outer context
	outerCtx, outerCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer outerCancel()

	gateCtx, gateCancel := a.boundedGateContext(outerCtx)
	gateCancel() // gate context cancelled/expired
	_ = gateCtx

	err = a.packArtifact(outerCtx, head, fixture.CommitMessage{Subject: "update"})
	if err != nil {
		t.Fatalf("expected packArtifact to succeed when pack reserve remains, got: %v", err)
	}
	if a.artifact == nil || a.artifact.CommitSHA != head {
		t.Fatalf("expected artifact for head %s, got: %+v", head, a.artifact)
	}
}
