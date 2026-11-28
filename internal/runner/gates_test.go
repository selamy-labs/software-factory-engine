package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestComputeDirectoryDigest_DeterministicAndFramed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "b.txt"), []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ignored directories
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main"), 0o644); err != nil {
		t.Fatal(err)
	}

	d1, err := ComputeDirectoryDigest(dir)
	if err != nil {
		t.Fatalf("ComputeDirectoryDigest failed: %v", err)
	}
	d2, err := ComputeDirectoryDigest(dir)
	if err != nil {
		t.Fatalf("ComputeDirectoryDigest failed: %v", err)
	}
	if d1 != d2 {
		t.Fatalf("expected identical digest for same directory, got %q vs %q", d1, d2)
	}

	// Change file content
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	d3, err := ComputeDirectoryDigest(dir)
	if err != nil {
		t.Fatalf("ComputeDirectoryDigest failed: %v", err)
	}
	if d1 == d3 {
		t.Fatal("expected digest to change after modifying a file")
	}
}

func TestComputeDefinitionDigest_FilesAndDirs(t *testing.T) {
	dir := t.TempDir()
	file1 := filepath.Join(dir, "def.yaml")
	if err := os.WriteFile(file1, []byte("key: value"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "hook.sh"), []byte("#!/bin/sh\nexit 0"), 0o755); err != nil {
		t.Fatal(err)
	}

	digest, err := ComputeDefinitionDigest(dir, []string{"def.yaml", "hooks", "nonexistent.txt"})
	if err != nil {
		t.Fatalf("ComputeDefinitionDigest failed: %v", err)
	}
	if digest == "" {
		t.Fatal("expected non-empty definition digest")
	}
}

func TestHashFileEntryFramed_Format(t *testing.T) {
	var buf bytes.Buffer
	HashFileEntryFramed(&buf, "test/file.txt", 0o644, []byte("contents"))
	out := buf.String()
	if !strings.HasPrefix(out, "F\x00len:13\x00path:test/file.txt\x00mode:644\x00size:8\x00data:contents\x00") {
		t.Fatalf("unexpected framed format: %q", out)
	}
}

func TestExecuteDeclaredGates_AdvisoryAndReporting(t *testing.T) {
	dir := t.TempDir()
	gates := []GateDefinition{
		{
			Gate:    GateFormatting,
			Command: "echo format-pass",
		},
	}
	report, err := ExecuteDeclaredGates(context.Background(), dir, gates, "", "commit1", "parent1", "tree1", "base1", "defdigest1")
	if err != nil {
		t.Fatalf("ExecuteDeclaredGates failed: %v", err)
	}
	if !report.Advisory {
		t.Fatal("expected report.Advisory to be true")
	}
	if !report.Passed {
		t.Fatal("expected report.Passed to be true")
	}
	if len(report.Results) != 1 || !report.Results[0].Passed || report.Results[0].ExitCode != 0 {
		t.Fatalf("expected passing result, got %+v", report.Results)
	}
	if report.ArtifactDigest == "" {
		t.Fatal("expected non-empty ArtifactDigest")
	}

	// Test failing gate
	failGates := []GateDefinition{
		{
			Gate:    GateLinter,
			Command: "exit 42",
		},
	}
	failReport, err := ExecuteDeclaredGates(context.Background(), dir, failGates, "", "commit1", "parent1", "tree1", "base1", "defdigest1")
	if err != nil {
		t.Fatalf("ExecuteDeclaredGates failed: %v", err)
	}
	if failReport.Passed {
		t.Fatal("expected failReport.Passed to be false")
	}
	if len(failReport.Results) != 1 || failReport.Results[0].ExitCode != 42 {
		t.Fatalf("expected exit code 42, got %+v", failReport.Results)
	}
}

func TestCapOutput_Truncation(t *testing.T) {
	short := "short output"
	if capOutput(short) != short {
		t.Fatalf("expected untouched output for short string, got %q", capOutput(short))
	}

	long := strings.Repeat("x", maxOutputBytes+100)
	capped := capOutput(long)
	if len(capped) > maxOutputBytes {
		t.Fatalf("expected capped length <= %d, got %d", maxOutputBytes, len(capped))
	}
	if !strings.HasPrefix(capped, "[... truncated") {
		t.Fatalf("expected truncated prefix, got %q", capped[:30])
	}
}

func TestCollectRegularFiles_ErrorOnNonExistent(t *testing.T) {
	_, err := ComputeDirectoryDigest("/path/does/not/exist/surely")
	if err == nil {
		t.Fatal("expected error on non-existent directory")
	}
}

func TestCappedBuffer(t *testing.T) {
	buf := &cappedBuffer{limit: 50}
	n, err := buf.Write([]byte("hello"))
	if err != nil || n != 5 {
		t.Fatalf("expected 5 bytes written, got %d, err %v", n, err)
	}
	if buf.String() != "hello" {
		t.Fatalf("expected 'hello', got %q", buf.String())
	}

	n, err = buf.Write([]byte(strings.Repeat("x", 40) + "world!"))
	if err != nil || n != 46 {
		t.Fatalf("expected 46 bytes written, got %d, err %v", n, err)
	}
	// total 51 bytes, cap 50, truncated 1 byte.
	str := buf.String()
	if !strings.Contains(str, "[... truncated 1 bytes ...]") || !strings.HasSuffix(str, "world!") {
		t.Fatalf("unexpected capped string: %q", str)
	}

	// Single huge write
	buf2 := &cappedBuffer{limit: 50}
	huge := []byte(strings.Repeat("z", 100) + "endmarker")
	n, err = buf2.Write(huge)
	if err != nil || n != len(huge) {
		t.Fatalf("expected %d bytes written, got %d, err %v", len(huge), n, err)
	}
	str2 := buf2.String()
	if !strings.Contains(str2, "[... truncated 59 bytes ...]") || !strings.HasSuffix(str2, "endmarker") {
		t.Fatalf("unexpected huge capped string: %q", str2)
	}
}

func TestExecuteSingleGate_CancellationTerminatesProcessTree(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	gate := GateDefinition{
		Gate:    "test-cancel",
		Command: fmt.Sprintf("sh -c 'sleep 30 & echo $! > %q; wait'", pidFile),
	}
	start := time.Now()
	go func() {
		// Wait until pid file is written before cancelling
		for i := 0; i < 50; i++ {
			if _, err := os.Stat(pidFile); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	res := executeSingleGate(ctx, dir, gate, nil)
	duration := time.Since(start)
	if duration > 1500*time.Millisecond {
		t.Fatalf("expected executeSingleGate to terminate promptly on cancel (< 1.5s), took %v", duration)
	}
	if res.Passed {
		t.Fatal("expected cancelled gate to report Passed = false")
	}
	if res.ExitCode == 0 {
		t.Fatalf("expected non-zero exit code on cancellation, got %d", res.ExitCode)
	}

	pidData, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read child pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil {
		t.Fatalf("invalid child pid %q: %v", string(pidData), err)
	}

	// Verify child process is dead
	dead := false
	for i := 0; i < 20; i++ {
		if err := syscall.Kill(pid, 0); err != nil {
			dead = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !dead {
		t.Fatalf("expected background child process %d to be killed", pid)
	}
}
