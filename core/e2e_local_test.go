package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func localRunfile(t *testing.T, relative string) string {
	t.Helper()
	return filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), relative)
}

func TestCompiledDaemonRetrievesItemAfterRestart(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	state, err := store.NewFile(filepath.Join(root, "state"), 128<<20)
	if err != nil {
		t.Fatal(err)
	}
	item, err := proto.Marshal(&factoryv1.Item{Name: "items/job-1", State: factoryv1.Item_STATE_MERGED})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), "items/job-1", item, 0); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	daemon := localRunfile(t, "cmd/factoryd/factoryd_/factoryd")
	cli := localRunfile(t, "cmd/factoryctl/factoryctl_/factoryctl")
	launcher := localRunfile(t, "cmd/launcher/launcher_/launcher")
	spec := filepath.Join(root, "spec.md")
	rubric := filepath.Join(root, "rubric.md")
	if err := os.WriteFile(spec, []byte("# test spec\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rubric, []byte("# test rubric\n"), 0600); err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(root, "target-policies.json")
	policy := `{"targets":[{"repository":"example-org/software-factory","pinned_commit":"` + strings.Repeat("a", 40) +
		`","config_sha256":"` + strings.Repeat("b", 64) + `","declared_gates":[{"gate":"formatting","command":"prek run --all-files go-format"}]}]}`
	if err := os.WriteFile(policyPath, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(root, "reader-key.pem")
	keyBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyPath, keyBytes, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{
		"--state-dir", root, "--listen", address, "--launcher-bin", launcher,
		"--reader-app-id", "1", "--reader-key-file", keyPath,
		"--model-key", "projects/test/secrets/model", "--worker-image", "example/worker",
		"--worker-digest", "sha256:" + strings.Repeat("a", 64), "--worker-service-account", "worker@example.invalid", "--agent-model", "example/model",
		"--profile", localRunfile(t, "infra/profiles/standard-v1.json"),
		"--target-allowlist", policyPath,
		"--spec", spec,
		"--rubric", rubric,
		"--tenants", localRunfile(t, "infra/profiles/tenants"),
	}

	// Act
	first := runLocalDaemonStatus(t, daemon, cli, args, address)
	second := runLocalDaemonStatus(t, daemon, cli, args, address)

	// Assert
	if !strings.Contains(first, "items/job-1") || !strings.Contains(second, "items/job-1") {
		t.Fatalf("first=%q second=%q", first, second)
	}
}

func runLocalDaemonStatus(t *testing.T, daemon, cli string, args []string, address string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, daemon, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			output, err := exec.CommandContext(ctx, cli, "status", "--endpoint", address, "--token-file", filepath.Join(args[1], authFile), "--name", "items/job-1").CombinedOutput()
			if err != nil {
				t.Fatalf("status: %v output=%s daemon=%s", err, output, stderr.String())
			}
			return string(output)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("daemon did not start: %s", stderr.String())
	return ""
}

func TestCompiledLauncherFailureIsRetainedAndScratchRemoved(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	artifacts := store.NewMemory()
	jobs, err := NewLocalJobs(root, store.NewMemory(), artifacts, localRunfile(t, "cmd/launcher/launcher_/launcher"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer jobs.Close()
	spec := localJobSpec()

	// Act
	if _, err := jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	status := waitLocalTerminal(t, jobs, spec.JobID)
	log, _, logErr := artifacts.Get(context.Background(), "attempts/job-1/1/logs/launcher.log")
	_, scratchErr := os.Stat(filepath.Join(root, "jobs", spec.JobID))

	// Assert
	if status.State != batch.StateFailed || logErr != nil || !strings.Contains(string(log), "refuse") || !os.IsNotExist(scratchErr) {
		t.Fatalf("status=%+v log=%q logErr=%v scratchErr=%v", status, log, logErr, scratchErr)
	}
}

func TestCompiledLauncherDoesNotWorkWithoutStartAuthorization(t *testing.T) {
	// Arrange
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, localRunfile(t, "cmd/launcher/launcher_/launcher"))
	cmd.Stdin = strings.NewReader("")
	cmd.Env = append(os.Environ(), "FACTORY_LOCAL_START=1", "FACTORY_REQUEST_URL="+server.URL, "FACTORY_REQUEST_SHA256="+strings.Repeat("a", 64), "FACTORY_CREDENTIALS_URL="+server.URL)

	// Act
	err := cmd.Run()

	// Assert
	if err == nil || requests.Load() != 0 {
		t.Fatalf("error=%v requests=%d", err, requests.Load())
	}
}

// TestFixtureDaemonRetainsLauncherArtifactsAcrossRestart exercises compiled
// CLI and test-only daemon processes. The launcher and external services are
// fixtures; this does not claim a production launcher or OCI execution.
func TestFixtureDaemonRetainsLauncherArtifactsAcrossRestart(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "init", "-q", "-b", "main")
	gitFixture(t, repo, "config", "user.name", "Fixture")
	gitFixture(t, repo, "config", "user.email", "fixture@example.invalid")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("before\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "add", "README.md")
	gitFixture(t, repo, "commit", "-q", "-m", "fixture base")
	base := strings.TrimSpace(gitFixture(t, repo, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("after\n"), 0600); err != nil {
		t.Fatal(err)
	}
	wantPatch := gitFixture(t, repo, "diff", "--", "README.md")
	gitFixture(t, repo, "checkout", "--", "README.md")
	bare := filepath.Join(root, "bare.git")
	gitFixture(t, root, "clone", "-q", "--bare", repo, bare)
	bundle := filepath.Join(root, "source.bundle")
	gitFixture(t, bare, "bundle", "create", bundle, "--all")
	launcher := filepath.Join(root, "launcher")
	if err := os.WriteFile(launcher, []byte(fixtureLauncher), 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	daemon := localRunfile(t, "core/e2etestdaemon/e2etestdaemon_/e2etestdaemon")
	cli := localRunfile(t, "cmd/factoryctl/factoryctl_/factoryctl")
	args := []string{"--state-dir", filepath.Join(root, "state-root"), "--listen", address, "--launcher", launcher, "--bundle", bundle, "--base", base, "--profile", localRunfile(t, "infra/profiles/standard-v1.json")}
	first := startFixtureDaemon(t, daemon, args, address)
	defer first.stop()
	tokenFile := filepath.Join(root, "state-root", authFile)
	output := fixtureCLI(t, cli, "submit", "--endpoint", address, "--token-file", tokenFile, "--key", "fixture-key", "--repository", "example-partner/platform", "--issue", "42", "--label", "factory", "--model-key", "projects/example-factory/secrets/example-model-parent", "--requester", "fixture:test")
	if !strings.Contains(output, "items/job-1") {
		t.Fatalf("submission: %s", output)
	}
	var patch, result []byte
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		patch, err = fixtureArtifact(cli, address, tokenFile, "patch")
		if err == nil {
			result, err = fixtureArtifact(cli, address, tokenFile, "test-result")
		}
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("fixture artifacts: %v", err)
	}
	for time.Now().Before(deadline) {
		status := fixtureCLI(t, cli, "status", "--endpoint", address, "--token-file", tokenFile, "--name", "items/job-1")
		if strings.Contains(status, "OUTCOME_SUCCEEDED") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	status := fixtureCLI(t, cli, "status", "--endpoint", address, "--token-file", tokenFile, "--name", "items/job-1")
	if !strings.Contains(status, "OUTCOME_SUCCEEDED") {
		t.Fatalf("fixture did not succeed: %s", status)
	}
	first.stop()

	// Act
	second := startFixtureDaemon(t, daemon, args, address)
	defer second.stop()
	patchAfter, patchErr := fixtureArtifact(cli, address, tokenFile, "patch")
	resultAfter, resultErr := fixtureArtifact(cli, address, tokenFile, "test-result")

	// Assert
	if patchErr != nil || resultErr != nil || string(patch) != wantPatch || !bytes.Equal(patch, patchAfter) || !bytes.Equal(result, resultAfter) || string(result) != "{\"passed\":true}\n" {
		t.Fatalf("patch=%q after=%q result=%q after=%q errors=%v %v", patch, patchAfter, result, resultAfter, patchErr, resultErr)
	}
}

func gitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

type fixtureDaemon struct {
	cmd     *exec.Cmd
	stopped bool
}

func (d *fixtureDaemon) stop() {
	if d.stopped {
		return
	}
	d.stopped = true
	_ = d.cmd.Process.Signal(syscall.SIGTERM)
	_ = d.cmd.Wait()
}

func startFixtureDaemon(t *testing.T, path string, args []string, address string) *fixtureDaemon {
	t.Helper()
	cmd := exec.Command(path, args...)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	d := &fixtureDaemon{cmd: cmd}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return d
		}
		time.Sleep(20 * time.Millisecond)
	}
	d.stop()
	t.Fatal("fixture daemon did not start")
	return nil
}

func fixtureCLI(t *testing.T, cli string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, cli, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("factoryctl %v: %v: %s", args, err, out)
	}
	return string(out)
}

func fixtureArtifact(cli, address, tokenFile, name string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, "result", "--endpoint", address, "--token-file", tokenFile, "--name", "items/job-1", "--epoch", "1", "--artifact", name)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("retrieve %s: %w: %s", name, err, stderr.String())
	}
	var response struct {
		Content []byte `json:"content"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return nil, err
	}
	return response.Content, nil
}

const fixtureLauncher = `#!/usr/bin/python3
import json, os, pathlib, subprocess, sys, urllib.request
if sys.stdin.buffer.read(1) != b'\x01':
    sys.exit(70)
def get(url):
    with urllib.request.urlopen(url) as response:
        return response.read()
def put(url, data):
    with urllib.request.urlopen(urllib.request.Request(url, data=data, method='PUT')) as response:
        response.read()
creds = json.loads(get(os.environ['FACTORY_CREDENTIALS_URL']))
pathlib.Path('source.bundle').write_bytes(get(creds['source_bundle_url']))
subprocess.run(['git', 'clone', '-q', '-b', 'main', 'source.bundle', 'work'], check=True)
pathlib.Path('work/README.md').write_text('after\n')
patch = subprocess.check_output(['git', '-C', 'work', 'diff', '--', 'README.md'])
passed = pathlib.Path('work/README.md').read_text() == 'after\n'
if not passed:
    sys.exit(1)
put(creds['log_upload_urls']['patch.diff'], patch)
put(creds['log_upload_urls']['test-result.json'], json.dumps({'passed': passed}, separators=(',', ':')).encode() + b'\n')
manifest = {'epoch': creds['epoch'], 'outcome': 'succeeded', 'artifact': {'commit_sha': 'c0ffee'}, 'gate_report': {'advisory': True, 'passed': True, 'commit_sha': 'c0ffee', 'results': [{'gate': 'formatting', 'passed': True}]}}
put(creds['manifest_upload_url'], json.dumps(manifest).encode())
`
