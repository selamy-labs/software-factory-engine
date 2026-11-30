package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

func TestTargetPolicy(t *testing.T) {
	policy := []byte(`{"example/widgets":{"app_slug":"example-publisher","workflow_id":123,"artifact":"recordings-{attempt}","prefix":"output","checkout":"head"}}`)
	args := []string{"example/widgets", "1", "234", "2"}
	child, err := invocation(policy, args, 42)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--repo", "example/widgets", "--pr", "1", "--run", "234", "--attempt", "2", "--app-id", "42", "--app-slug", "example-publisher", "--workflow-id", "123", "--artifact", "recordings-2", "--prefix", "output", "--checkout", "head"}
	if !slices.Equal(child, want) {
		t.Fatalf("wrong trusted invocation: %v", child)
	}
	for _, bad := range [][]string{{}, {"another/repo", "1", "234", "2"}, {"example/widgets", "00", "6", "1"}, {"example/widgets", "5", "7", "-1"}} {
		if _, err := invocation(policy, bad, 42); err == nil {
			t.Fatalf("accepted invalid request: %v", bad)
		}
	}
}

func TestLaunchesOnlyConfiguredTargetWithPrivateCredential(t *testing.T) {
	t.Setenv("FACTORY_PUBLISHER_APP_ID", "42")
	l := deployed()
	d := t.TempDir()
	l.policy = filepath.Join(d, "targets.json")
	l.program = filepath.Join(d, "trusted.py")
	args := []string{"example/widgets", "4", "5", "2"}
	ctx := context.Background()
	if run(args, l, io.Discard) == 0 {
		t.Fatal("accepted missing policy")
	}
	policy := `{"example/widgets":{"app_slug":"example-publisher","workflow_id":11,"artifact":"story-{attempt}","checkout":"merge","required_workflow_ids":[71,72],"workflow_blob_sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}`
	if err := os.WriteFile(l.policy, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	token := "installation-fixture"
	l.mint = func(_ context.Context, owner, repo string) (string, error) {
		if owner != "example" || repo != "widgets" {
			t.Fatal("credential bound to wrong target")
		}
		return token, nil
	}
	program := `import os,sys
assert sys.stdin.read() == "installation-fixture"
assert all("installation-fixture" not in item for item in list(os.environ.values()) + sys.argv)
assert sys.argv[-6:] == ["--workflow-blob-sha", "b" * 40, "--required-workflow-id", "71", "--required-workflow-id", "72"]
assert not os.environ.get("FACTORY_PUBLISHER_APP_ID")
`
	if err := os.WriteFile(l.program, []byte(program), 0600); err != nil {
		t.Fatal(err)
	}
	if run(args, l, os.Stderr) != 0 {
		t.Fatal("valid launch failed")
	}
	l.mint = func(context.Context, string, string) (string, error) {
		return "", errors.New("private provider diagnostic")
	}
	if err := l.execute(ctx, args); err == nil || strings.Contains(err.Error(), "private provider") {
		t.Fatal("failed to redact provider error")
	}
	for _, p := range []string{"{", strings.Replace(policy, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "invalid", 1)} {
		if err := os.WriteFile(l.policy, []byte(p), 0600); err != nil {
			t.Fatal(err)
		}
		if err := l.execute(ctx, args); err == nil {
			t.Fatal("accepted invalid private policy")
		}
	}
}

func TestRequiredWorkflowsFailClosed(t *testing.T) {
	args := []string{"example/widgets", "4", "5", "2"}
	for _, value := range []string{"null", "1", "[false]", "[0]", "[-1]", "[89,89]", "[2.5]"} {
		policy := []byte(`{"example/widgets":{"app_slug":"example-publisher","workflow_id":11,"artifact":"story-{attempt}","checkout":"head","required_workflow_ids":` + value + `}}`)
		if _, err := invocation(policy, args, 42); err == nil {
			t.Errorf("accepted required_workflow_ids=%s", value)
		}
	}
}

func TestChildCannotDiscloseItsPipeOnFailure(t *testing.T) {
	// Arrange
	script := filepath.Join(t.TempDir(), "runner.py")
	token := "synthetic-test-value"
	for _, exit := range []string{"1", "0"} {
		content := "import sys\nvalue=sys.stdin.read()\nprint(value)\nprint(value,file=sys.stderr)\nsys.exit(" + exit + ")"
		if err := os.WriteFile(script, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		// Act
		err := runPublisher(context.Background(), script, nil, token, &output)
		// Assert
		if err == nil || strings.Contains(err.Error(), token) || output.Len() != 0 {
			t.Fatal("credential reached output")
		}
	}
	if err := runPublisher(context.Background(), script, nil, strings.Repeat("x", 8193), io.Discard); err == nil {
		t.Fatal("accepted oversized credential")
	}
}

func TestFormatSubprocessErrorDistinguishesStartFailureAndRedactsToken(t *testing.T) {
	token := "secret-token-value"
	exitOut := formatSubprocessError(procrun.Result{ExitCode: 7}, &procrun.ExitError{Code: 7, Stderr: token}, token)
	if exitOut.Error() != "recording subprocess failed (exit 7)" {
		t.Fatalf("got %q", exitOut.Error())
	}
	startOut := formatSubprocessError(procrun.Result{}, fmt.Errorf("exec %s: permission denied", token), token)
	if strings.Contains(startOut.Error(), token) || !strings.HasPrefix(startOut.Error(), "recording subprocess failed to start:") {
		t.Fatalf("got %q", startOut.Error())
	}
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if err := runPublisher(context.Background(), missing, nil, token, io.Discard); err == nil || err.Error() != "recording subprocess failed (exit 2)" {
		t.Fatalf("expected exit 2, got %v", err)
	}
}
