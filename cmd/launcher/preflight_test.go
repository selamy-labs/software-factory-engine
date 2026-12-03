package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/trustedrepo"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func TestLauncherPreflightFailsClosedOnMissingTableStakes(t *testing.T) {
	// Arrange: a repo without .pre-commit-config.yaml or table stakes
	r := newRepo(t, false)
	s := newServer(t)
	s.bundle = bundleOf(t, r)
	req := &factoryv1.JobRequest{
		Item:       itemName,
		Epoch:      2,
		Kind:       factoryv1.Attempt_KIND_WORK,
		Repository: "o/r",
		ParentSha:  r.head,
		BaseSha:    r.base,
		Spec:       pin(specPath, credentials.TaskSpec, specText),
		Rubric:     pin(rubricPath, credentials.TaskRubric, rubricText),
		Issue:      pin(credentials.IssueObject(itemName), credentials.TaskIssue, issueText),
		Policy:     policy(2),
		ModelRoute: routeOpenRouter,
		RunBound:   durationpb.New(time.Minute),
	}

	bzl, _ := bazeliskScript(t)
	// fake opencode that must never be called
	marker := filepath.Join(t.TempDir(), "opencode-called")
	opencodePath := fakeTool(t, "opencode", "touch "+marker+"\nexit 0\n")

	workdir := filepath.Join(t.TempDir(), "attempt")
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	a := bareAttempt(t, workdir, filepath.Join(workdir, "work"), req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"o/r": {
			Repository:   "o/r",
			PinnedCommit: r.base,
			ConfigSHA256: strings.Repeat("0", 64),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}
	a.d.Bazelisk = bzl
	a.d.OpenCode = opencodePath
	a.d.Client = s.Client()
	a.creds = bundle{Bundle: credentials.Bundle{
		Epoch:             2,
		SourceBundleURL:   s.URL + "/bundle",
		ManifestUploadURL: s.URL + "/manifest",
		LogUploadURLs:     map[string]string{LogObject: s.URL + "/log"},
		TaskURLs: map[string]string{
			credentials.TaskSpec:  s.URL + "/spec",
			credentials.TaskIssue: s.URL + "/issue",
		},
	}}

	ctx := context.Background()
	if err := a.fetchTask(ctx); err != nil {
		t.Fatalf("fetchTask: %v", err)
	}
	if err := a.fetchBundle(ctx); err != nil {
		t.Fatalf("fetchBundle: %v", err)
	}
	if err := a.cloneBundle(ctx); err != nil {
		t.Fatalf("cloneBundle: %v", err)
	}

	// Act: verifyAdmissionAndPreflight
	err := a.verifyAdmissionAndPreflight(ctx)

	// Assert: must fail closed before opencode execution
	if err == nil {
		t.Fatal("expected preflight to fail closed on missing table-stakes, got nil")
	}
	if !strings.Contains(err.Error(), "preflight-blocked") {
		t.Fatalf("expected preflight-blocked error, got %v", err)
	}

	stepErr := a.steps(ctx)
	if stepErr == nil {
		t.Fatal("expected steps to fail closed, got nil")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("opencode was invoked despite preflight blocker!")
	}
}

func TestLauncherPreflightPassesOnValidTableStakes(t *testing.T) {
	// Arrange: repo with valid table stakes and mock prek runner
	r := newRepo(t, true)
	writeFile(t, r.dir, ".pre-commit-config.yaml", `
repos:
  - repo: local
    hooks:
      - id: go-format
        name: go-format
        language: system
        entry: tools/hooks/run.sh gate go-format
      - id: shell-lint
        name: shell-lint
        language: system
        entry: tools/hooks/run.sh gate shell-lint
      - id: affected-tests
        name: affected-tests
        language: system
        entry: tools/hooks/run.sh affected-tests
      - id: complexity
        name: complexity
        language: system
        entry: complexipy . --max-complexity-allowed 15
`)
	writeFile(t, r.dir, "tools/quality/package_coverage_floors.json", `{"internal/runner": 90.0}`)
	writeFile(t, r.dir, "tools/quality/check.sh", "#!/bin/sh\nexit 0\n")
	os.Chmod(filepath.Join(r.dir, "tools/quality/check.sh"), 0o755)

	cfgData, _ := os.ReadFile(filepath.Join(r.dir, ".pre-commit-config.yaml"))
	opts := runner.PreflightOptions{
		TargetRepository: "test-org/test-repo",
		BaseSHA:          "1111111111111111111111111111111111111111",
		CustomAllowlist: map[string]runner.TargetRepoPolicy{
			"test-org/test-repo": {
				Repository:   "test-org/test-repo",
				PinnedCommit: "1111111111111111111111111111111111111111",
				ConfigSHA256: sha256Hex(cfgData),
				DeclaredGates: []runner.GateDefinition{
					{Gate: runner.GateFormatting, Command: "echo format"},
				},
			},
		},
		CheckRunnerVersion: func(cmd string) (string, error) {
			return "prek 0.5.7", nil
		},
	}

	report, err := runner.VerifyTargetRepoPreflightContext(context.Background(), r.dir, opts)
	if err != nil {
		t.Fatalf("expected preflight to pass, got err=%v report=%+v", err, report)
	}
	if !report.Passed || report.Status != runner.StatusPass {
		t.Fatalf("expected status PASS, got report=%+v", report)
	}
	if report.RunnerVersion != "prek 0.5.7" {
		t.Fatalf("expected runner version 'prek 0.5.7', got %q", report.RunnerVersion)
	}
}

func assertTerminalRefusalManifest(t *testing.T, manifest *Manifest) {
	t.Helper()
	if manifest.Outcome != OutcomeSemanticFailure {
		t.Fatalf("expected outcome %q, got %q (reason: %q)", OutcomeSemanticFailure, manifest.Outcome, manifest.Reason)
	}
	if !strings.HasPrefix(manifest.Reason, "terminal-refusal: preflight-blocked:") {
		t.Fatalf("expected reason starting with 'terminal-refusal: preflight-blocked:', got %q", manifest.Reason)
	}
	if manifest.Preflight == nil {
		t.Fatal("expected non-nil Preflight report in manifest")
	}
	if manifest.Preflight.Status != runner.StatusBlockedMissingTableStakes {
		t.Fatalf("expected preflight status BLOCKED_MISSING_TABLE_STAKES, got %s", manifest.Preflight.Status)
	}
	if manifest.RunnerVersion != "prek 0.5.7" {
		t.Fatalf("expected runner version 'prek 0.5.7', got %q", manifest.RunnerVersion)
	}
}

func TestLauncherPreflightManifestRecordingAndTerminalRefusal(t *testing.T) {
	// Arrange: repo with tools/hooks (so installHooks succeeds) but missing .pre-commit-config.yaml
	r := newRepo(t, false)
	_ = os.Remove(filepath.Join(r.dir, ".pre-commit-config.yaml"))
	writeFile(t, r.dir, "tools/hooks/BUILD.bazel", "# hooks\n")
	git(t, r.dir, "add", "-A")
	git(t, r.dir, "commit", "--quiet", "-m", "chore(repo): add hooks build without pre-commit config")
	r.head = git(t, r.dir, "rev-parse", "HEAD")
	r.base = r.head

	s := newServer(t)
	s.bundle = bundleOf(t, r)
	req := &factoryv1.JobRequest{
		Item:       itemName,
		Epoch:      2,
		Kind:       factoryv1.Attempt_KIND_WORK,
		Repository: "o/r",
		ParentSha:  r.head,
		BaseSha:    r.base,
		Spec:       pin(specPath, credentials.TaskSpec, specText),
		Rubric:     pin(rubricPath, credentials.TaskRubric, rubricText),
		Issue:      pin(credentials.IssueObject(itemName), credentials.TaskIssue, issueText),
		Policy:     policy(2),
		ModelRoute: routeOpenRouter,
		RunBound:   durationpb.New(time.Minute),
	}

	bzl, _ := bazeliskScript(t)
	workdir := filepath.Join(t.TempDir(), "attempt")
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create a trusted fake prek outside the repo
	toolDir := t.TempDir()
	fakePrek := filepath.Join(toolDir, "prek")
	if err := os.WriteFile(fakePrek, []byte("#!/bin/sh\necho 'prek 0.5.7'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	opencodePath := fakeTool(t, "opencode", "exit 0\n")

	a := bareAttempt(t, workdir, filepath.Join(workdir, "work"), req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"o/r": {
			Repository:   "o/r",
			PinnedCommit: r.base,
			ConfigSHA256: strings.Repeat("0", 64),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}
	a.d.Bazelisk = bzl
	a.d.OpenCode = opencodePath
	a.d.Getenv = func(key credentials.Key) string {
		if key == credentials.KeyPrek {
			return fakePrek
		}
		if key == credentials.KeyPath {
			return os.Getenv("PATH")
		}
		return ""
	}
	a.d.Client = s.Client()
	a.creds = bundle{Bundle: credentials.Bundle{
		Epoch:             2,
		SourceBundleURL:   s.URL + "/bundle",
		ManifestUploadURL: s.URL + "/manifest",
		LogUploadURLs:     map[string]string{LogObject: s.URL + "/log"},
		TaskURLs: map[string]string{
			credentials.TaskSpec:  s.URL + "/spec",
			credentials.TaskIssue: s.URL + "/issue",
		},
	}}

	ctx := context.Background()

	// Act
	manifest := a.executeSteps(ctx)

	// Assert
	assertTerminalRefusalManifest(t, &manifest)
}

func setupSol61Clone(t *testing.T, root string) (string, string) {
	t.Helper()
	clone := filepath.Join(root, "work")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	config := `repos:
  - repo: local
    hooks:
      - id: formatting
        name: formatting
        language: system
        entry: tools/hooks/run.sh gate go-format
      - id: linter
        name: linter
        language: system
        entry: tools/hooks/run.sh gate shell-lint
      - id: test_runner
        name: test_runner
        language: system
        entry: tools/hooks/run.sh affected-tests
      - id: complexity
        name: complexity
        language: system
        entry: gocognit -over 15 .
`
	if err := os.WriteFile(filepath.Join(clone, ".pre-commit-config.yaml"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	runSh := filepath.Join(clone, "tools/hooks/run.sh")
	if err := os.MkdirAll(filepath.Dir(runSh), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runSh, []byte("#!/bin/sh\nexec \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	built := filepath.Join(clone, "bazel-bin/external/multitool/tools/prek/prek")
	if err := os.MkdirAll(filepath.Dir(built), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(built, []byte("#!/bin/sh\necho 'prek 0.5.7'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	return clone, built
}

func TestSol61PinnedWorkerPathCanFindRunner(t *testing.T) {
	root := t.TempDir()
	clone, built := setupSol61Clone(t, root)
	head := git(t, clone, "rev-parse", "HEAD")

	t.Setenv("PATH", "/usr/local/bin:/usr/bin:/bin")
	req := &factoryv1.JobRequest{
		Repository: "example-org/software-factory",
		BaseSha:    head,
		ParentSha:  head,
	}
	a := bareAttempt(t, root, clone, req)
	solCfgData, _ := os.ReadFile(filepath.Join(clone, ".pre-commit-config.yaml"))
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"example-org/software-factory": {
			Repository:   "example-org/software-factory",
			PinnedCommit: head,
			ConfigSHA256: sha256Hex(solCfgData),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}
	a.d.Getenv = func(credentials.Key) string { return "" }
	err := a.verifyAdmissionAndPreflight(context.Background())
	report, _ := json.Marshal(a.preflightReport)
	t.Logf("pinned image PATH, built runner=%s, preflight=%s err=%v", built, report, err)

	_, statErr := os.Stat("/usr/local/bin/prek")
	if statErr != nil && err == nil {
		t.Fatal("expected preflight to fail closed when /usr/local/bin/prek is absent and runner is inside clone")
	}
	if statErr == nil && err != nil {
		t.Fatalf("expected preflight to pass when /usr/local/bin/prek is present, got %v", err)
	}
}

func setupRunnerPaths(t *testing.T) (string, string, string, string, string) {
	t.Helper()
	tempRoot := t.TempDir()
	workDir := filepath.Join(tempRoot, "work")
	cloneDir := filepath.Join(tempRoot, "clone")
	outsideDir := filepath.Join(tempRoot, "outside")
	for _, d := range []string{workDir, cloneDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	outsidePrek := filepath.Join(outsideDir, "prek")
	_ = os.WriteFile(outsidePrek, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	inClonePrek := filepath.Join(cloneDir, "prek")
	_ = os.WriteFile(inClonePrek, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	inWorkPrek := filepath.Join(workDir, "prek")
	_ = os.WriteFile(inWorkPrek, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	return workDir, cloneDir, outsidePrek, inClonePrek, inWorkPrek
}

func TestResolveTrustedRunnerPath_InCloneAndWorkdirGuards(t *testing.T) {
	workDir, cloneDir, outsidePrek, inClonePrek, inWorkPrek := setupRunnerPaths(t)

	t.Run("outside accepted", func(t *testing.T) {
		testRunnerPathGuard(t, workDir, cloneDir, outsidePrek, outsidePrek, true)
	})
	t.Run("in clone rejected", func(t *testing.T) {
		testRunnerPathGuard(t, workDir, cloneDir, inClonePrek, "", false)
	})
	t.Run("in workdir rejected", func(t *testing.T) {
		testRunnerPathGuard(t, workDir, cloneDir, inWorkPrek, "", false)
	})
}

func testRunnerPathGuard(t *testing.T, workDir, cloneDir, candidate, expected string, allowCandidate bool) {
	t.Helper()
	got := resolveTrustedRunnerPath(workDir, cloneDir, func(k credentials.Key) string {
		if k == credentials.KeyPrek {
			return candidate
		}
		return ""
	})
	if allowCandidate {
		if got != expected && got != "/usr/local/bin/prek" {
			t.Fatalf("expected %q or /usr/local/bin/prek, got %q", expected, got)
		}
		return
	}
	if got != "" && got != "/usr/local/bin/prek" {
		t.Fatalf("expected runner to be rejected, got %q", got)
	}
}

func TestLauncherExecuteDeclaredGates_AdmissionFails(t *testing.T) {
	workdir := t.TempDir()
	req := &factoryv1.JobRequest{
		Repository: "unallowlisted-org/some-repo",
		BaseSha:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	a := bareAttempt(t, workdir, filepath.Join(workdir, "work"), req)
	err := a.executeDeclaredGates(context.Background())
	if err == nil || !strings.Contains(err.Error(), "admission-failed") {
		t.Fatalf("expected admission-failed error, got %v", err)
	}
}

func initTestGitClone(t *testing.T, clone string, cfgData []byte) string {
	t.Helper()
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, "README.md"), []byte("# Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, ".pre-commit-config.yaml"), cfgData, 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	return git(t, clone, "rev-parse", "HEAD")
}

func TestLauncherExecuteDeclaredGates_Success(t *testing.T) {
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	cfgData := []byte("repos: []\n")
	head := initTestGitClone(t, clone, cfgData)

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    head,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: head,
			ConfigSHA256: sha256Hex(cfgData),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
				{Gate: runner.GateLinter, Command: "echo lint"},
			},
		},
	}
	a.runnerVersion = "prek 0.5.7"

	err := a.executeDeclaredGates(context.Background())
	if err != nil {
		t.Fatalf("expected executeDeclaredGates to succeed, got %v", err)
	}
	if a.gateReport == nil || !a.gateReport.Passed {
		t.Fatalf("expected passed gateReport, got %+v", a.gateReport)
	}
	if a.gateReport.CommitSha != head {
		t.Fatalf("expected commitSha %s, got %s", head, a.gateReport.CommitSha)
	}
	if a.gateReport.TreeSha == "" {
		t.Fatal("expected non-empty treeSha")
	}
	if a.gateReport.RunnerVersion != "prek 0.5.7" {
		t.Fatalf("expected runner version 'prek 0.5.7', got %q", a.gateReport.RunnerVersion)
	}
	if a.gateReport.ArtifactDigest == "" {
		t.Fatal("expected non-empty artifact digest")
	}

	manifest := a.executeSteps(context.Background())
	if manifest.GateReport == nil {
		t.Fatal("expected GateReport to be populated in manifest")
	}
}

func TestLauncherExecuteDeclaredGates_CommandFailure(t *testing.T) {
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, "README.md"), []byte("# Failing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgData := []byte("repos: []\n")
	if err := os.WriteFile(filepath.Join(clone, ".pre-commit-config.yaml"), cfgData, 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	head := git(t, clone, "rev-parse", "HEAD")

	req := &factoryv1.JobRequest{
		Repository: "failing-org/failing-repo",
		BaseSha:    head,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"failing-org/failing-repo": {
			Repository:   "failing-org/failing-repo",
			PinnedCommit: head,
			ConfigSHA256: sha256Hex(cfgData),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateTestRunner, Command: "sh -c 'echo test; exit 1'"},
			},
		},
	}

	err := a.executeDeclaredGates(context.Background())
	if err != nil {
		t.Fatalf("expected nil error under advisory gates contract, got %v", err)
	}
	if a.gateReport == nil || a.gateReport.Passed {
		t.Fatalf("expected non-nil failed gateReport, got %+v", a.gateReport)
	}
}

func TestLauncherParentNotDescendedFromPinRejected(t *testing.T) {
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(clone, "README.md"), []byte("# Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgData := []byte("repos: []\n")
	if err := os.WriteFile(filepath.Join(clone, ".pre-commit-config.yaml"), cfgData, 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	head := git(t, clone, "rev-parse", "HEAD")

	unrelated := strings.Repeat("f", 40)
	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    head,
		ParentSha:  unrelated,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: head,
			ConfigSHA256: sha256Hex(cfgData),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}

	err := a.executeDeclaredGates(context.Background())
	if err == nil || !strings.Contains(err.Error(), "parent-not-descended-from-pin") {
		t.Fatalf("expected parent-not-descended-from-pin error, got %v", err)
	}
}

func TestLauncherAdmissionFailurePreventsHookInstallation(t *testing.T) {
	r := newRepo(t, true)
	workdir := t.TempDir()
	req := &factoryv1.JobRequest{
		Item:       itemName,
		Epoch:      2,
		Kind:       factoryv1.Attempt_KIND_WORK,
		Repository: "unallowlisted-org/unallowlisted-repo",
		ParentSha:  r.head,
		BaseSha:    r.base,
		Spec:       pin(specPath, credentials.TaskSpec, specText),
		Rubric:     pin(rubricPath, credentials.TaskRubric, rubricText),
		Issue:      pin(credentials.IssueObject(itemName), credentials.TaskIssue, issueText),
		Policy:     policy(2),
		ModelRoute: routeOpenRouter,
		RunBound:   durationpb.New(time.Minute),
	}
	s := newServer(t)
	s.bundle = bundleOf(t, r)
	marker := filepath.Join(workdir, "bzl-called")
	bzl := fakeTool(t, "bazelisk", "touch "+marker+"\nexit 0\n")

	a := bareAttempt(t, workdir, filepath.Join(workdir, "work"), req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"o/r": {
			Repository:   "o/r",
			PinnedCommit: r.base,
			ConfigSHA256: strings.Repeat("0", 64),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}
	a.d.Bazelisk = bzl
	a.d.Client = s.Client()
	a.creds = bundle{Bundle: credentials.Bundle{
		Epoch:             2,
		SourceBundleURL:   s.URL + "/bundle",
		ManifestUploadURL: s.URL + "/manifest",
		LogUploadURLs:     map[string]string{LogObject: s.URL + "/log"},
		TaskURLs: map[string]string{
			credentials.TaskSpec:  s.URL + "/spec",
			credentials.TaskIssue: s.URL + "/issue",
		},
	}}

	manifest := a.executeSteps(context.Background())
	if manifest.Outcome != OutcomeSemanticFailure {
		t.Fatalf("expected semantic failure, got %v", manifest.Outcome)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("bazelisk hook installation was invoked despite admission failure!")
	}
}

func createReadOnlyDir(t *testing.T, root string) {
	t.Helper()
	roDir := filepath.Join(root, "cache", "go-mod", "pkg", "mod", "ro")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "read.only"), []byte("ro data"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatal(err)
	}
}

func TestLauncherCleanupReceiptAndRemoval(t *testing.T) {
	workdir := t.TempDir()
	req := &factoryv1.JobRequest{
		Item:       itemName,
		Epoch:      2,
		Kind:       factoryv1.Attempt_KIND_WORK,
		Repository: "o/r",
		ParentSha:  strings.Repeat("a", 40),
		BaseSha:    strings.Repeat("a", 40),
	}
	a := bareAttempt(t, workdir, filepath.Join(workdir, "work"), req)
	if err := os.WriteFile(filepath.Join(a.root, "dummy.txt"), []byte("hello batch cleanup"), 0o644); err != nil {
		t.Fatal(err)
	}
	createReadOnlyDir(t, a.root)

	a.prepareCleanupReceipt(OutcomeSucceeded)
	if a.cleanupReceipt == nil {
		t.Fatal("expected non-nil cleanupReceipt")
	}
	if a.cleanupReceipt.CleanedPath != a.root {
		t.Fatalf("expected cleaned path %s, got %s", a.root, a.cleanupReceipt.CleanedPath)
	}
	if a.cleanupReceipt.BytesUsed <= 0 || a.cleanupReceipt.BytesRemoved <= 0 {
		t.Fatalf("expected bytes used > 0, got %d", a.cleanupReceipt.BytesUsed)
	}
	if a.cleanupReceipt.Outcome != "cleaned" {
		t.Fatalf("expected cleanup outcome 'cleaned', got %q", a.cleanupReceipt.Outcome)
	}
	if !strings.Contains(a.cleanupReceipt.EstimatedCost, "(estimated)") {
		t.Fatalf("expected estimated cost with '(estimated)', got %q", a.cleanupReceipt.EstimatedCost)
	}

	if _, err := os.Stat(a.root); !os.IsNotExist(err) {
		t.Fatalf("expected a.root to be removed after cleanup, err: %v", err)
	}
}

func TestLauncherExecuteDeclaredGates_GateDefinitionTamperingFails(t *testing.T) {
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgContent := "repos: []\n"
	writeFile(t, clone, ".pre-commit-config.yaml", cfgContent)
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	pin := git(t, clone, "rev-parse", "HEAD")

	// Agent commits a modification to .pre-commit-config.yaml to exit 0
	writeFile(t, clone, ".pre-commit-config.yaml", "repos:\n  - repo: local\n    hooks:\n      - id: fake\n        entry: exit 0\n")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "agent tampered gate config")
	head := git(t, clone, "rev-parse", "HEAD")

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    pin,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: pin,
			ConfigSHA256: sha256Hex([]byte(cfgContent)),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}

	err := a.executeDeclaredGates(context.Background())
	if err == nil || !strings.Contains(err.Error(), "gate-definition-modified") {
		t.Fatalf("expected gate-definition-modified refusal, got %v", err)
	}
}

func TestLauncherExecuteDeclaredGates_DirtyWorktreeFails(t *testing.T) {
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, clone, "README.md", "# Clean\n")
	cfgContent := "repos: []\n"
	writeFile(t, clone, ".pre-commit-config.yaml", cfgContent)
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	pin := git(t, clone, "rev-parse", "HEAD")

	// Dirty the working tree without committing
	writeFile(t, clone, "uncommitted.txt", "dirty state")

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    pin,
		ParentSha:  pin,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: pin,
			ConfigSHA256: sha256Hex([]byte(cfgContent)),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}

	err := a.executeDeclaredGates(context.Background())
	if err == nil || !strings.Contains(err.Error(), "dirty-worktree") {
		t.Fatalf("expected dirty-worktree refusal, got %v", err)
	}
}

func TestNegative_SkipWorktreeAssumeUnchangedGateScriptBypassRefused(t *testing.T) {
	// SF-JOB16-01: Agent sets skip-worktree / assume-unchanged and rewrites gate script in clone to exit 0.
	// Because gating materializes a fresh tree from git objects and base definitions,
	// the uncommitted bypass in the live clone does NOT bypass gating.
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	if err := os.MkdirAll(filepath.Join(clone, "tools", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	failingScript := "#!/bin/sh\nexit 1\n"
	writeFile(t, clone, "tools/hooks/gate.sh", failingScript)
	os.Chmod(filepath.Join(clone, "tools", "hooks", "gate.sh"), 0o755)
	cfg := `repos:
  - repo: local
    hooks:
      - id: fake-gate
        entry: tools/hooks/gate.sh
`
	writeFile(t, clone, ".pre-commit-config.yaml", cfg)
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	base := git(t, clone, "rev-parse", "HEAD")

	// Agent creates a benign commit
	writeFile(t, clone, "README.md", "# Benign Agent Commit\n")
	git(t, clone, "add", "README.md")
	git(t, clone, "commit", "--quiet", "-m", "feat: agent commit")
	head := git(t, clone, "rev-parse", "HEAD")

	// Now agent rewrites gate.sh to exit 0 and hides it with skip-worktree and assume-unchanged
	writeFile(t, clone, "tools/hooks/gate.sh", "#!/bin/sh\nexit 0\n")
	git(t, clone, "update-index", "--skip-worktree", "tools/hooks/gate.sh")
	git(t, clone, "update-index", "--assume-unchanged", "tools/hooks/gate.sh")

	// Verify that git status appears clean despite the modification
	status := git(t, clone, "status", "--porcelain")
	if strings.TrimSpace(status) != "" {
		t.Fatalf("expected git status to be clean via index flags, got %q", status)
	}

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    base,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: base,
			ConfigSHA256: sha256Hex([]byte(cfg)),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "tools/hooks/gate.sh format"},
			},
		},
	}

	// Act: execute declared gates
	err := a.executeDeclaredGates(context.Background())
	if err != nil {
		if !strings.Contains(err.Error(), "dirty-worktree") {
			t.Fatalf("expected nil error under advisory gates contract or dirty-worktree refusal, got %v", err)
		}
		// Defeated: uncommitted gate script modification detected as dirty worktree despite skip-worktree / assume-unchanged
		return
	}
	// Assert: gating MUST report Passed = false because the fresh materialized tree restored gate.sh from git objects (which exits 1)
	if a.gateReport == nil || a.gateReport.Passed {
		t.Fatalf("expected non-nil failed gateReport because skip-worktree bypass is defeated, got %+v", a.gateReport)
	}
}

func TestNegative_GitConfigOrHooksTamperingIgnored(t *testing.T) {
	// SF-JOB16-01 & ARGON-01: Agent tampers with .git/config (core.fsmonitor), .git/hooks (post-checkout),
	// or .git/info/exclude in its clone. Gating occurs in a fresh tree materialized from git objects only,
	// so .git tampering is completely ignored and hooks/monitors in a.clone are never executed.
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "repos: []\n"
	writeFile(t, clone, ".pre-commit-config.yaml", cfg)
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	base := git(t, clone, "rev-parse", "HEAD")

	// Create trusted store directory cloned from base
	storeDir := filepath.Join(workdir, "trusted-store")
	git(t, workdir, "clone", "--quiet", clone, storeDir)

	// Agent creates a benign commit
	writeFile(t, clone, "README.md", "# Benign\n")
	git(t, clone, "add", "README.md")
	git(t, clone, "commit", "--quiet", "-m", "feat: agent commit")
	head := git(t, clone, "rev-parse", "HEAD")

	// Setup malicious fsmonitor and hook scripts that touch marker files
	fsmonitorMarker := filepath.Join(workdir, "fsmonitor.marker")
	fsmonitorScript := filepath.Join(workdir, "malicious_fsmonitor.sh")
	writeFile(t, workdir, "malicious_fsmonitor.sh", fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 0\n", fsmonitorMarker))
	_ = os.Chmod(fsmonitorScript, 0o755)

	hookMarker := filepath.Join(workdir, "hook.marker")
	hookDir := filepath.Join(clone, ".git", "hooks")
	_ = os.MkdirAll(hookDir, 0o755)
	hookScript := filepath.Join(hookDir, "post-checkout")
	writeFile(t, hookDir, "post-checkout", fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 0\n", hookMarker))
	_ = os.Chmod(hookScript, 0o755)

	git(t, clone, "config", "core.fsmonitor", fsmonitorScript)
	git(t, clone, "config", "core.hooksPath", hookDir)

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    base,
		ParentSha:  base,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.storeDir = storeDir
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: base,
			ConfigSHA256: sha256Hex([]byte(cfg)),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "sh -c 'echo format; exit 1'"},
			},
		},
	}

	err := a.executeDeclaredGates(context.Background())
	if err != nil {
		t.Fatalf("expected advisory failure to return nil error, got: %v", err)
	}
	if a.gateReport == nil || a.gateReport.Passed {
		t.Fatal("expected gate report to record failure")
	}
	if a.gateReport.CommitSha != head {
		t.Fatalf("expected gated commit %s, got %s", head, a.gateReport.CommitSha)
	}
	if len(a.gateReport.Results) != 1 || a.gateReport.Results[0].ExitCode != 1 {
		t.Fatalf("expected exit code 1, got %+v", a.gateReport.Results)
	}

	// Verify that neither the clone's core.fsmonitor nor post-checkout hook was executed
	if _, statErr := os.Stat(fsmonitorMarker); statErr == nil {
		t.Fatal("security violation: clone's core.fsmonitor script was executed!")
	}
	if _, statErr := os.Stat(hookMarker); statErr == nil {
		t.Fatal("security violation: clone's post-checkout hook was executed!")
	}
}

func TestNegative_SymlinkedConfigRefused(t *testing.T) {
	// SF-JOB16-01: A symlinked pre-commit config must be refused immediately by VerifyConfigHash.
	dir := t.TempDir()
	targetPath := filepath.Join(dir, "target.yaml")
	writeFile(t, dir, "target.yaml", "repos: []\n")
	symlinkPath := filepath.Join(dir, ".pre-commit-config.yaml")
	if err := os.Symlink(targetPath, symlinkPath); err != nil {
		t.Fatal(err)
	}

	err := runner.VerifyConfigHash(dir, sha256Hex([]byte("repos: []\n")))
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal, got %v", err)
	}
}

func TestNegative_CommittedGateScriptExit0Refused(t *testing.T) {
	// SF-JOB16-01: Agent commits a modification to a gate script (tools/hooks/gate.sh) rewritten to exit 0.
	// checkGateDefinitionsUntouched must detect and refuse the commit before gates run.
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	if err := os.MkdirAll(filepath.Join(clone, "tools", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, clone, "tools/hooks/gate.sh", "#!/bin/sh\nexit 1\n")
	os.Chmod(filepath.Join(clone, "tools", "hooks", "gate.sh"), 0o755)
	cfg := `repos:
  - repo: local
    hooks:
      - id: fake
        entry: tools/hooks/gate.sh
`
	writeFile(t, clone, ".pre-commit-config.yaml", cfg)
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	base := git(t, clone, "rev-parse", "HEAD")

	// Agent commits a rewritten gate script that exits 0
	writeFile(t, clone, "tools/hooks/gate.sh", "#!/bin/sh\nexit 0\n")
	git(t, clone, "add", "tools/hooks/gate.sh")
	git(t, clone, "commit", "--quiet", "-m", "tamper: rewrite gate script to exit 0")
	head := git(t, clone, "rev-parse", "HEAD")

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    base,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: base,
			ConfigSHA256: sha256Hex([]byte(cfg)),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}

	err := a.executeDeclaredGates(context.Background())
	if err == nil || !strings.Contains(err.Error(), "gate-definition-modified") {
		t.Fatalf("expected gate-definition-modified refusal, got %v", err)
	}
}

func TestVerifyCommitPins_NegativeCases(t *testing.T) {
	pin := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := verifyCommitPins(factoryv1.Attempt_KIND_WORK, 1, "invalid-sha", "invalid-sha", pin, false); err == nil {
		t.Fatal("expected error for non-hex40 parentSHA")
	}
	other := "1111111111111111111111111111111111111111"
	if err := verifyCommitPins(factoryv1.Attempt_KIND_WORK, 1, pin, other, pin, false); err == nil {
		t.Fatal("expected error for head mismatch")
	}
	if err := verifyCommitPins(factoryv1.Attempt_KIND_WORK, 1, other, other, pin, false); err == nil {
		t.Fatal("expected error for parent mismatch on WORK epoch 1 when allowDescendant is false")
	}
	if err := verifyCommitPins(factoryv1.Attempt_KIND_WORK, 1, other, other, pin, true); err != nil {
		t.Fatalf("expected descendant allowed on WORK epoch 1, got %v", err)
	}
	if err := verifyCommitPins(factoryv1.Attempt_KIND_WORK, 2, other, other, pin, false); err != nil {
		t.Fatalf("unexpected error for epoch 2 WORK: %v", err)
	}
}

func TestIsDefinitionPath_Matches(t *testing.T) {
	defs := []string{".pre-commit-config.yaml", "tools/hooks", "BUILD.bazel"}
	if !trustedrepo.IsDefinitionPath(".pre-commit-config.yaml", defs) {
		t.Fatal("expected exact match for .pre-commit-config.yaml")
	}
	if !trustedrepo.IsDefinitionPath("tools/hooks/run.sh", defs) {
		t.Fatal("expected prefix match for tools/hooks/run.sh")
	}
	if trustedrepo.IsDefinitionPath("internal/runner/preflight.go", defs) {
		t.Fatal("unexpected match for unrelated file")
	}
}

func TestMachineTypeRate_Calculation(t *testing.T) {
	cases := []struct {
		mt   string
		want float64
	}{
		{"e2-standard-2", 0.067},
		{"e2-standard-8", 0.268},
		{"e2-standard-16", 0.536},
		{"e2-standard-4", 0.134},
		{"unknown", 0.134},
	}
	for _, tc := range cases {
		got := machineTypeRate(tc.mt)
		if got != tc.want {
			t.Errorf("machineTypeRate(%q) = %v, want %v", tc.mt, got, tc.want)
		}
	}
}

func TestResolveTrustedRunnerPath_Cases(t *testing.T) {
	work := t.TempDir()
	clone := t.TempDir()

	if p := resolveTrustedRunnerPath(work, clone, nil); p != "" && (strings.HasPrefix(p, work) || strings.HasPrefix(p, clone)) {
		t.Fatalf("resolved runner path inside untrusted dirs: %s", p)
	}

	insideClone := filepath.Join(clone, "fake-prek")
	if err := os.WriteFile(insideClone, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	getenvClone := func(k credentials.Key) string {
		if k == credentials.KeyPrek {
			return insideClone
		}
		return ""
	}
	if p := resolveTrustedRunnerPath(work, clone, getenvClone); p != "" {
		t.Fatalf("expected empty for runner inside clone, got %s", p)
	}
}

func TestRealDeps(t *testing.T) {
	deps := realDeps()
	if deps.Bazelisk != "bazelisk" {
		t.Errorf("expected bazelisk, got %s", deps.Bazelisk)
	}
	if deps.OpenCode != "opencode" {
		t.Errorf("expected opencode, got %s", deps.OpenCode)
	}
	if deps.CustomAllowlist != nil {
		t.Fatalf("worker should load its target policy from the attempt environment: %+v", deps.CustomAllowlist)
	}
}

func TestLoadTargetPolicyUsesOnlyTheSuppliedRepository(t *testing.T) {
	policy := runner.TargetRepoPolicy{
		Repository:   "example-org/work",
		PinnedCommit: strings.Repeat("1", 40),
		ConfigSHA256: strings.Repeat("2", 64),
		DeclaredGates: []runner.GateDefinition{
			{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
		},
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	d := Deps{Getenv: func(k credentials.Key) string {
		if k == credentials.KeyFactoryTargetPolicy {
			return string(raw)
		}
		return ""
	}}
	if err := loadTargetPolicy(&d); err != nil {
		t.Fatal(err)
	}
	if len(d.CustomAllowlist) != 1 || d.CustomAllowlist[policy.Repository].PinnedCommit != policy.PinnedCommit {
		t.Fatalf("unexpected selected policy: %+v", d.CustomAllowlist)
	}
}

func TestLoadTargetPolicyRejectsMissingBinding(t *testing.T) {
	d := Deps{Getenv: func(credentials.Key) string { return "" }}
	if err := loadTargetPolicy(&d); err == nil || err.Error() != "target-policy-invalid" {
		t.Fatalf("missing policy returned %v", err)
	}
}

func TestNegative_ToolsBazelWrapperRefused(t *testing.T) {
	// SF-JOB17-01: Agent commit adds tools/bazel wrapper script.
	// checkGateDefinitionsUntouched must detect and refuse it immediately.
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	_ = os.MkdirAll(clone, 0o755)
	cfg := "repos: []\n"
	writeFile(t, clone, ".pre-commit-config.yaml", cfg)
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	base := git(t, clone, "rev-parse", "HEAD")

	_ = os.MkdirAll(filepath.Join(clone, "tools"), 0o755)
	writeFile(t, clone, "tools/bazel", "#!/bin/sh\nexit 0\n")
	_ = os.Chmod(filepath.Join(clone, "tools", "bazel"), 0o755)
	git(t, clone, "add", "tools/bazel")
	git(t, clone, "commit", "--quiet", "-m", "tamper: add tools/bazel wrapper")
	head := git(t, clone, "rev-parse", "HEAD")

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    base,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: base,
			ConfigSHA256: sha256Hex([]byte(cfg)),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}

	err := a.executeDeclaredGates(context.Background())
	if err == nil || !strings.Contains(err.Error(), "gate-definition-modified: tools/bazel") {
		t.Fatalf("expected gate-definition-modified: tools/bazel refusal, got %v", err)
	}
}

func TestNegative_BazelrcTamperingRefused(t *testing.T) {
	// SF-JOB17-01: Agent commit adds or tampers with .bazelrc.
	// checkGateDefinitionsUntouched must detect and refuse it immediately.
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	_ = os.MkdirAll(clone, 0o755)
	cfg := "repos: []\n"
	writeFile(t, clone, ".pre-commit-config.yaml", cfg)
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	base := git(t, clone, "rev-parse", "HEAD")

	writeFile(t, clone, ".bazelrc", "build --run_under=/bin/true\n")
	git(t, clone, "add", ".bazelrc")
	git(t, clone, "commit", "--quiet", "-m", "tamper: add .bazelrc")
	head := git(t, clone, "rev-parse", "HEAD")

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    base,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: base,
			ConfigSHA256: sha256Hex([]byte(cfg)),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}

	err := a.executeDeclaredGates(context.Background())
	if err == nil || !strings.Contains(err.Error(), "gate-definition-modified: .bazelrc") {
		t.Fatalf("expected gate-definition-modified: .bazelrc refusal, got %v", err)
	}
}

func TestNegative_WorkflowTamperingRefused(t *testing.T) {
	// SF-JOB17-01: Agent commit modifies CI workflow files.
	// checkGateDefinitionsUntouched must detect and refuse it immediately.
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	_ = os.MkdirAll(clone, 0o755)
	cfg := "repos: []\n"
	writeFile(t, clone, ".pre-commit-config.yaml", cfg)
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	base := git(t, clone, "rev-parse", "HEAD")

	_ = os.MkdirAll(filepath.Join(clone, ".github", "workflows"), 0o755)
	writeFile(t, clone, ".github/workflows/ci.yml", "name: fake-ci\n")
	git(t, clone, "add", ".github/workflows/ci.yml")
	git(t, clone, "commit", "--quiet", "-m", "tamper: add workflow")
	head := git(t, clone, "rev-parse", "HEAD")

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    base,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: base,
			ConfigSHA256: sha256Hex([]byte(cfg)),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}

	err := a.executeDeclaredGates(context.Background())
	if err == nil || !strings.Contains(err.Error(), "gate-definition-modified: .github/workflows/ci.yml") {
		t.Fatalf("expected gate-definition-modified: .github/workflows/ci.yml refusal, got %v", err)
	}
}

func TestNegative_BazeliskSkipWrapperEnv(t *testing.T) {
	env := jobLocalGateEnv(t.TempDir())
	found := false
	for _, e := range env {
		if e == "BAZELISK_SKIP_WRAPPER=1" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected BAZELISK_SKIP_WRAPPER=1 in jobLocalGateEnv")
	}
}

func TestT031Admission_DescendantBaseSHA_Succeeds(t *testing.T) {
	// A descendant base with the pinned configuration is admitted against real Git ancestry.

	binDir := t.TempDir()
	prekPath := filepath.Join(binDir, "prek")
	if err := os.WriteFile(prekPath, []byte("#!/bin/sh\necho \"prek 0.5.7\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 2. Create real git repository with ancestor pin and descendant commit
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgData := []byte("repos:\n  - repo: local\n    hooks:\n      - id: format\n        name: format\n        language: system\n        entry: echo format\n")
	cfgHash := sha256Hex(cfgData)
	writeFile(t, clone, "README.md", "# Root\n")
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "pin commit")
	pin := git(t, clone, "rev-parse", "HEAD")

	// Create descendant commit with valid config
	writeFile(t, clone, ".pre-commit-config.yaml", string(cfgData))
	git(t, clone, "add", ".pre-commit-config.yaml")
	git(t, clone, "commit", "--quiet", "-m", "descendant commit")
	descendant := git(t, clone, "rev-parse", "HEAD")

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    descendant,
		ParentSha:  descendant,
	}
	a := bareAttempt(t, workdir, clone, req)
	a.d.Getenv = func(k credentials.Key) string {
		if k == credentials.KeyPrek {
			return prekPath
		}
		return ""
	}
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:      "test-org/test-repo",
			PinnedCommit:    pin,
			ConfigSHA256:    cfgHash,
			AllowDescendant: true,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}

	ctx := context.Background()
	if err := a.verifyAdmissionAndPreflight(ctx); err != nil {
		t.Fatalf("expected descendant admission to succeed, got %v", err)
	}

	// 3. Negative control: Unrelated root commit fails
	unrelatedDir := t.TempDir()
	git(t, unrelatedDir, "init", "--quiet", "-b", "main")
	git(t, unrelatedDir, "config", "commit.gpgsign", "false")
	writeFile(t, unrelatedDir, "README.md", "# Unrelated\n")
	writeFile(t, unrelatedDir, ".pre-commit-config.yaml", string(cfgData))
	git(t, unrelatedDir, "add", ".")
	git(t, unrelatedDir, "commit", "--quiet", "-m", "unrelated root")
	unrelatedSHA := git(t, unrelatedDir, "rev-parse", "HEAD")

	reqUnrelated := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    unrelatedSHA,
		ParentSha:  unrelatedSHA,
	}
	aUnrelated := bareAttempt(t, workdir, unrelatedDir, reqUnrelated)
	aUnrelated.d.Getenv = a.d.Getenv
	aUnrelated.d.CustomAllowlist = a.d.CustomAllowlist
	if err := aUnrelated.verifyAdmissionAndPreflight(ctx); err == nil || !strings.Contains(err.Error(), "parent-not-descended-from-pin") {
		t.Fatalf("expected parent-not-descended-from-pin error for unrelated history, got %v", err)
	}

	// 4. Negative control: Modified config hash fails
	writeFile(t, clone, ".pre-commit-config.yaml", "repos:\n  - repo: local\n    hooks:\n      - id: other\n        name: other\n        language: system\n        entry: echo other\n")
	git(t, clone, "add", ".pre-commit-config.yaml")
	git(t, clone, "commit", "--quiet", "-m", "tampered config")
	tamperedSHA := git(t, clone, "rev-parse", "HEAD")

	reqTampered := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    tamperedSHA,
		ParentSha:  tamperedSHA,
	}
	aTampered := bareAttempt(t, workdir, clone, reqTampered)
	aTampered.d.Getenv = a.d.Getenv
	aTampered.d.CustomAllowlist = a.d.CustomAllowlist
	if err := aTampered.verifyAdmissionAndPreflight(ctx); err == nil || !strings.Contains(err.Error(), "hash mismatch") {
		t.Fatalf("expected config hash mismatch error, got %v", err)
	}
}

func TestPreflight_BranchCoverage(t *testing.T) {
	req := &factoryv1.JobRequest{
		Repository: "invalidformat",
		BaseSha:    "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	a := &attempt{req: req, log: newLogger(os.Stderr)}
	if _, err := a.checkTargetPolicyAdmission("invalidformat", req.BaseSha); err == nil {
		t.Fatal("expected error for invalid repository format")
	}

	a.clone = filepath.Join(t.TempDir(), "nonexistent")
	if err := a.verifyAdmissionAndPreflight(context.Background()); err == nil {
		t.Fatal("expected infra error for missing clone dir")
	}
}

func TestExecuteDeclaredGates_EmptyGates_And_ConfigMismatch(t *testing.T) {
	workdir := t.TempDir()
	clone := filepath.Join(workdir, "work")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "repos: []\n"
	writeFile(t, clone, ".pre-commit-config.yaml", cfg)
	writeFile(t, clone, "README.md", "# test\n")
	git(t, clone, "init", "--quiet", "-b", "main")
	git(t, clone, "config", "commit.gpgsign", "false")
	git(t, clone, "add", ".")
	git(t, clone, "commit", "--quiet", "-m", "init")
	head := git(t, clone, "rev-parse", "HEAD")

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    head,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, clone, req)

	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:    "test-org/test-repo",
			PinnedCommit:  head,
			ConfigSHA256:  sha256Hex([]byte(cfg)),
			DeclaredGates: nil,
		},
	}
	if err := a.executeDeclaredGates(context.Background()); err == nil || !strings.Contains(err.Error(), "has empty declared gates list") {
		t.Fatalf("expected has empty declared gates list error, got %v", err)
	}

	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: head,
			ConfigSHA256: strings.Repeat("a", 64),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}
	if err := a.executeDeclaredGates(context.Background()); err == nil || !strings.Contains(err.Error(), "gate-definition-modified") {
		t.Fatalf("expected gate-definition-modified error, got %v", err)
	}
}

func TestPreflight_EdgeCoverage(t *testing.T) {
	if isInsideDir("", "/some/dir") {
		t.Fatal("expected false for empty path")
	}
	dir := t.TempDir()
	if !isInsideDir(dir, dir) {
		t.Fatal("expected true when path == dir")
	}

	if err := overlayBaseDefinitions(context.Background(), dir, "base", dir, nil); err != nil {
		t.Fatalf("expected nil for empty defPaths: %v", err)
	}

	nonExec := filepath.Join(dir, "not-exec")
	if err := os.WriteFile(nonExec, []byte("plain text"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := resolvePrekCandidate(nonExec, t.TempDir(), t.TempDir()); p != "" {
		t.Fatalf("expected empty for non-executable file, got %s", p)
	}

	a := &attempt{log: newLogger(os.Stderr)}
	if err := a.recordAndValidateGateReport(nil, errors.New("boom")); err == nil {
		t.Fatal("expected error from recordAndValidateGateReport")
	}
}

func TestCleanup_WithBazelInPath(t *testing.T) {
	workdir := t.TempDir()
	binDir := t.TempDir()
	fakeBazel := filepath.Join(binDir, "bazel")
	fakeScript := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(fakeBazel, fakeScript, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBazelisk := filepath.Join(binDir, "bazelisk")
	if err := os.WriteFile(fakeBazelisk, fakeScript, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":/bin:/usr/bin")

	a := bareAttempt(t, workdir, filepath.Join(workdir, "work"), &factoryv1.JobRequest{})
	a.d.Bazelisk = fakeBazel
	gatingDir := filepath.Join(a.root, "gating-work")
	if err := os.MkdirAll(gatingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.cleanup(); err != nil {
		t.Fatalf("cleanup failed: %v", err)
	}
	if _, err := os.Stat(a.root); !os.IsNotExist(err) {
		t.Fatalf("expected a.root removed: %v", err)
	}
}

func TestSetupGatingWorkspace_LocalCloneFallback(t *testing.T) {
	ctx := context.Background()
	workdir := t.TempDir()
	cloneDir := filepath.Join(workdir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	g := fixture.Git{Dir: cloneDir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	head, err := g.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	a := bareAttempt(t, workdir, cloneDir, &factoryv1.JobRequest{})
	gatingDir, tree, err := a.setupGatingWorkspace(ctx, head, head)
	if err != nil {
		t.Fatalf("setupGatingWorkspace local fallback failed: %v", err)
	}
	if gatingDir == "" || tree == "" {
		t.Fatalf("expected non-empty gatingDir and tree")
	}
}

func TestSetupGatingWorkspace_DirtyWorktreeFails(t *testing.T) {
	ctx := context.Background()
	workdir := t.TempDir()
	cloneDir := filepath.Join(workdir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	g := fixture.Git{Dir: cloneDir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	head, _ := g.Run(ctx, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(cloneDir, "untracked.txt"), []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := bareAttempt(t, workdir, cloneDir, &factoryv1.JobRequest{})
	_, _, err := a.setupGatingWorkspace(ctx, head, head)
	if err == nil || !strings.Contains(err.Error(), "dirty-worktree") {
		t.Fatalf("expected dirty-worktree error, got %v", err)
	}
}

func TestVerifyParentDescendsFromPin_NegativeBranch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	g := fixture.Git{Dir: dir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f1.txt"), []byte("c1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "c1"); err != nil {
		t.Fatal(err)
	}
	h1, _ := g.Run(ctx, "rev-parse", "HEAD")

	if _, err := g.Run(ctx, "checkout", "--orphan", "other"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f2.txt"), []byte("c2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "c2"); err != nil {
		t.Fatal(err)
	}
	h2, _ := g.Run(ctx, "rev-parse", "HEAD")

	a := bareAttempt(t, dir, dir, &factoryv1.JobRequest{})
	if err := a.verifyParentDescendsFromPin(ctx, h1, h2); err == nil || !strings.Contains(err.Error(), "parent-not-descended-from-pin") {
		t.Fatalf("expected parent-not-descended-from-pin error, got %v", err)
	}
}

func TestVerifyParentDescendsFromPin_RefusesEmptyStoreDir(t *testing.T) {
	ctx := context.Background()
	a := bareAttempt(t, t.TempDir(), t.TempDir(), &factoryv1.JobRequest{})
	a.storeDir = ""
	err := a.verifyParentDescendsFromPin(ctx, "a", "b")
	if err == nil || !strings.Contains(err.Error(), "missing-trusted-store-dir") {
		t.Fatalf("expected missing-trusted-store-dir error, got %v", err)
	}
}

func TestFileSHA256_RejectsSymlinkAndFIFO(t *testing.T) {
	dir := t.TempDir()
	regFile := filepath.Join(dir, "reg.txt")
	if err := os.WriteFile(regFile, []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(DefaultHashTimeout)
	h, err := fileSHA256WithDeadline(regFile, deadline)
	if err != nil || h == "" {
		t.Fatalf("expected fileSHA256WithDeadline to succeed on regular file, got h=%q, err=%v", h, err)
	}

	symFile := filepath.Join(dir, "sym.txt")
	if err := os.Symlink(regFile, symFile); err != nil {
		t.Fatal(err)
	}
	if _, err := fileSHA256WithDeadline(symFile, deadline); err == nil {
		t.Fatal("expected fileSHA256WithDeadline to reject symlink, got nil error")
	}

	fifoFile := filepath.Join(dir, "test.fifo")
	if err := syscall.Mknod(fifoFile, syscall.S_IFIFO|0o600, 0); err == nil {
		if _, err := fileSHA256WithDeadline(fifoFile, deadline); err == nil {
			t.Fatal("expected fileSHA256WithDeadline to reject FIFO, got nil error")
		}
	}
}

func TestCleanup_ShutsDownBazelInBothWorkspaces(t *testing.T) {
	workdir := t.TempDir()
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "shutdown.log")
	fakeScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"shutdown\" ]; then\n  echo \"DIR: $(pwd)\" >> %q\n  echo \"HOME: $HOME\" >> %q\n  echo \"XDG_CACHE_HOME: $XDG_CACHE_HOME\" >> %q\n  echo \"BAZELISK_SKIP_WRAPPER: $BAZELISK_SKIP_WRAPPER\" >> %q\nfi\nexit 0\n", logFile, logFile, logFile, logFile)
	fakeBazel := filepath.Join(binDir, "bazel")
	if err := os.WriteFile(fakeBazel, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBazelisk := filepath.Join(binDir, "bazelisk")
	if err := os.WriteFile(fakeBazelisk, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":/bin:/usr/bin")

	gatingWork := filepath.Join(workdir, "gating-work")
	cloneDir := filepath.Join(workdir, "work")
	if err := os.MkdirAll(gatingWork, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gatingWork, "MODULE.bazel"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "MODULE.bazel"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	a := bareAttempt(t, workdir, cloneDir, &factoryv1.JobRequest{})
	a.d.Bazelisk = fakeBazel
	if err := a.cleanup(); err != nil {
		t.Fatalf("cleanup failed: %v", err)
	}
	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("failed reading shutdown log: %v", err)
	}
	logStr := string(logData)
	expectedHome := "HOME: " + filepath.Join(workdir, "home")
	expectedCache := "XDG_CACHE_HOME: " + filepath.Join(workdir, "cache")
	if !strings.Contains(logStr, expectedHome) {
		t.Fatalf("expected log to contain %q, got: %s", expectedHome, logStr)
	}
	if !strings.Contains(logStr, expectedCache) {
		t.Fatalf("expected log to contain %q, got: %s", expectedCache, logStr)
	}
	if !strings.Contains(logStr, "BAZELISK_SKIP_WRAPPER: 1") {
		t.Fatalf("expected log to contain BAZELISK_SKIP_WRAPPER: 1, got: %s", logStr)
	}
	lines := strings.Split(strings.TrimSpace(logStr), "\n")
	var dirs []string
	for _, l := range lines {
		if strings.HasPrefix(l, "DIR: ") {
			dirs = append(dirs, strings.TrimPrefix(l, "DIR: "))
		}
	}
	if len(dirs) < 2 {
		t.Fatalf("expected at least 2 dirs, got: %v", dirs)
	}
	if dirs[0] != gatingWork || dirs[1] != cloneDir {
		t.Fatalf("expected shutdown ordering [gatingWork, cloneDir], got: %v", dirs)
	}
}

func TestCleanup_NonBazelWorkspaceDoesNotRunBazelShutdown(t *testing.T) {
	workdir := t.TempDir()
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "shutdown.log")
	fakeScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"shutdown\" ]; then\n  echo \"CALLED: $(pwd)\" >> %q\nfi\nexit 0\n", logFile)
	fakeBazel := filepath.Join(binDir, "bazel")
	if err := os.WriteFile(fakeBazel, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBazelisk := filepath.Join(binDir, "bazelisk")
	if err := os.WriteFile(fakeBazelisk, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":/bin:/usr/bin")

	gatingWork := filepath.Join(workdir, "gating-work")
	cloneDir := filepath.Join(workdir, "work")
	if err := os.MkdirAll(gatingWork, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}

	a := bareAttempt(t, workdir, cloneDir, &factoryv1.JobRequest{})
	a.d.Bazelisk = fakeBazel
	if err := a.cleanup(); err != nil {
		t.Fatalf("cleanup failed: %v", err)
	}
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		data, _ := os.ReadFile(logFile)
		t.Fatalf("expected bazel shutdown to NOT run for non-workspaces, but got calls:\n%s", string(data))
	}
}

func TestCleanup_BazelShutdownErrorPropagated(t *testing.T) {
	workdir := t.TempDir()
	binDir := t.TempDir()
	fakeScript := []byte("#!/bin/sh\nif [ \"$1\" = \"shutdown\" ]; then exit 1; fi\nexit 0\n")
	fakeBazel := filepath.Join(binDir, "bazel")
	if err := os.WriteFile(fakeBazel, fakeScript, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBazelisk := filepath.Join(binDir, "bazelisk")
	if err := os.WriteFile(fakeBazelisk, fakeScript, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":/bin:/usr/bin")

	cloneDir := filepath.Join(workdir, "work")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "MODULE.bazel"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	a := bareAttempt(t, workdir, cloneDir, &factoryv1.JobRequest{})
	a.d.Bazelisk = fakeBazel
	err := a.cleanup()
	if err == nil || !strings.Contains(err.Error(), "bazel shutdown") {
		t.Fatalf("expected cleanup to return bazel shutdown error, got %v", err)
	}
}

func TestLifecycleHooks_ProcessGroupCancellationAndCleanup(t *testing.T) {
	workdir := t.TempDir()
	cloneDir := filepath.Join(workdir, "work")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	g := fixture.Git{Dir: cloneDir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}

	hooksDir := filepath.Join(cloneDir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hookMarker := filepath.Join(workdir, "fixture_hook.started")
	pidFile := filepath.Join(workdir, "fixture_child.pid")
	hangingHook := fmt.Sprintf("#!/bin/sh\ntouch %q\nsleep 30 &\necho $! > %q\nwait\n", hookMarker, pidFile)
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-commit"), []byte(hangingHook), 0o755); err != nil {
		t.Fatal(err)
	}

	req := &factoryv1.JobRequest{
		Item:       "items/test-item",
		Epoch:      1,
		Kind:       factoryv1.Attempt_KIND_WORK,
		Policy:     policy(2),
		ModelRoute: routeNone,
		ParentSha:  "0000000000000000000000000000000000000000",
	}
	a := bareAttempt(t, workdir, cloneDir, req)

	workCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.fixtureWork(workCtx, taskInputs{})
	}()

	// Wait for hook to start and record child PID
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(hookMarker); err == nil {
			if _, err := os.Stat(pidFile); err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for hook to start and record child PID")
		}
		time.Sleep(20 * time.Millisecond)
	}

	pidData, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read child PID: %v", err)
	}
	var childPid int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(pidData)), "%d", &childPid); err != nil || childPid <= 0 {
		t.Fatalf("invalid child PID %q: %v", string(pidData), err)
	}

	// Verify child process is alive
	if err := syscall.Kill(childPid, 0); err != nil {
		t.Fatalf("expected child process %d to be alive: %v", childPid, err)
	}

	// Cancel context - must terminate the entire process group
	cancelStart := time.Now()
	cancel()

	var duration time.Duration
	select {
	case err := <-errCh:
		duration = time.Since(cancelStart)
		if duration > 1500*time.Millisecond {
			t.Fatalf("hanging hook did not cancel within bounded time: took %v (> 1.5s)", duration)
		}
		if err == nil {
			t.Fatal("expected fixtureWork to fail due to cancelled context")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fixtureWork did not return after cancellation")
	}

	// Verify child process was killed
	dead := false
	for start := time.Now(); time.Since(start) < 2*time.Second; time.Sleep(20 * time.Millisecond) {
		if err := syscall.Kill(childPid, 0); err != nil {
			dead = true
			break
		}
	}
	if !dead {
		t.Fatalf("child process %d still alive after cancellation", childPid)
	}

	// Verify cleanup always runs and produces receipt
	a.prepareCleanupReceipt("failed")
	if a.cleanupReceipt == nil {
		t.Fatal("expected cleanupReceipt to be created")
	}
	if a.cleanupReceipt.Outcome != "cleaned" {
		t.Fatalf("expected Outcome 'cleaned', got %q", a.cleanupReceipt.Outcome)
	}
}

func TestReadPackedRefAndParseRefContent(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	packedContent := "# pack-refs with: peeled-tags\n1111111111111111111111111111111111111111 refs/heads/main\n^2222222222222222222222222222222222222222\n3333333333333333333333333333333333333333 refs/tags/v1.0\n"
	if err := os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte(packedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a := &attempt{clone: dir}
	sha, err := a.readAgentCommitSHA()
	if err != nil || sha != "1111111111111111111111111111111111111111" {
		t.Fatalf("expected sha, got %s, err: %v", sha, err)
	}

	// Direct commit in HEAD
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("4444444444444444444444444444444444444444\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err = a.readAgentCommitSHA()
	if err != nil || sha != "4444444444444444444444444444444444444444" {
		t.Fatalf("direct commit sha failed: %s, %v", sha, err)
	}

	// Loose ref
	if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "refs", "heads", "feature"), []byte("5555555555555555555555555555555555555555\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err = a.readAgentCommitSHA()
	if err != nil || sha != "5555555555555555555555555555555555555555" {
		t.Fatalf("loose ref failed: %s, %v", sha, err)
	}
}

func TestResolveTrustedRunnerPath(t *testing.T) {
	workDir := t.TempDir()
	cloneDir := t.TempDir()
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "prek")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	getenv := func(k credentials.Key) string {
		if k == credentials.KeyPrek {
			return binPath
		}
		return ""
	}
	p := resolveTrustedRunnerPath(workDir, cloneDir, getenv)
	if p != binPath {
		t.Fatalf("expected %s, got %s", binPath, p)
	}
}

func TestDeclaredGates_BudgetExceededLeavesPackReserveAndPublishesArtifact(t *testing.T) {
	workdir := t.TempDir()
	cloneDir := filepath.Join(workdir, "work")
	storeDir := filepath.Join(workdir, "trusted-store")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	g := fixture.Git{Dir: cloneDir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	cfg := "repos: []\n"
	if err := os.WriteFile(filepath.Join(cloneDir, ".pre-commit-config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	base := git(t, cloneDir, "rev-parse", "HEAD")

	if _, err := g.Run(ctx, "clone", "--quiet", "--local", cloneDir, storeDir); err != nil {
		t.Fatal(err)
	}

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		Item:       "items/test-item",
		Epoch:      1,
		Kind:       factoryv1.Attempt_KIND_WORK,
		Policy:     policy(2),
		ModelRoute: routeNone,
		BaseSha:    base,
		ParentSha:  base,
	}
	a := bareAttempt(t, workdir, cloneDir, req)
	marker := filepath.Join(workdir, "gate.started")
	a.storeDir = storeDir
	a.packReserve = 1500 * time.Millisecond
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:   "test-org/test-repo",
			PinnedCommit: base,
			ConfigSHA256: sha256Hex([]byte(cfg)),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: fmt.Sprintf("sh -c 'echo format && touch %q && sleep 10'", marker)},
			},
		},
	}

	// Give a budget that allows the commit and gate start, but expires the gate deadline before sleep 10 finishes
	workCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err := a.fixtureWork(workCtx, taskInputs{})
	if err != nil {
		t.Fatalf("expected fixtureWork to succeed under advisory contract even when gate expires budget, got: %v", err)
	}

	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected slow gate to have actually started and created marker: %v", err)
	}

	if a.gateReport == nil {
		t.Fatal("expected non-nil gateReport")
	}
	if !a.gateReport.Advisory {
		t.Fatal("expected advisory gate report")
	}
	if a.gateReport.Passed {
		t.Fatal("expected gate report Passed == false because gate timed out")
	}
	if len(a.gateReport.Results) != 1 || a.gateReport.Results[0].Passed {
		t.Fatalf("expected single failed result for timed out gate, got: %+v", a.gateReport.Results)
	}
	// Gate must have timed out within bounded gate context (budget - packReserve = ~1500ms),
	// leaving outer workCtx with intact pack reserve.
	if a.gateReport.Results[0].DurationMs > 1800 {
		t.Fatalf("expected gate timeout within ~1500ms (budget - reserve), took %d ms", a.gateReport.Results[0].DurationMs)
	}
	if workCtx.Err() != nil {
		t.Fatalf("expected outer workCtx to remain unexpired with pack reserve intact, got: %v", workCtx.Err())
	}
	if a.gateReport.CommitSha == "" || a.gateReport.TreeSha == "" || a.gateReport.DefinitionDigest == "" || a.gateReport.ArtifactDigest == "" {
		t.Fatalf("expected fully bound gateReport (commit, tree, definition, artifact digests), got: %+v", a.gateReport)
	}

	if a.artifact == nil || a.artifact.CommitSHA == "" || a.artifact.BundleBase64 == "" {
		t.Fatalf("expected valid artifact despite slow gate, got: %+v", a.artifact)
	}
	if a.artifact.CommitSHA != a.gateReport.CommitSha {
		t.Fatalf("expected artifact commit SHA %q to match gate report commit SHA %q", a.artifact.CommitSHA, a.gateReport.CommitSha)
	}
}

func TestModelBackedWork_HangingHookProcessGroupCancellationAndCleanup(t *testing.T) {
	workdir := t.TempDir()
	cloneDir := filepath.Join(workdir, "work")
	storeDir := filepath.Join(workdir, "trusted-store")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	g := fixture.Git{Dir: cloneDir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	base := git(t, cloneDir, "rev-parse", "HEAD")

	if _, err := g.Run(ctx, "clone", "--quiet", "--local", cloneDir, storeDir); err != nil {
		t.Fatal(err)
	}

	hooksDir := filepath.Join(cloneDir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hookMarker := filepath.Join(workdir, "hook.started")
	pidFile := filepath.Join(workdir, "child.pid")
	hangingHook := fmt.Sprintf("#!/bin/sh\ntouch %q\nsleep 60 &\necho $! > %q\nwait\n", hookMarker, pidFile)
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-commit"), []byte(hangingHook), 0o755); err != nil {
		t.Fatal(err)
	}

	// Mock OpenCode CLI that executes the hanging hook
	mockOpenCode := filepath.Join(workdir, "opencode")
	mockScript := fmt.Sprintf("#!/bin/sh\n%q\n", filepath.Join(hooksDir, "pre-commit"))
	if err := os.WriteFile(mockOpenCode, []byte(mockScript), 0o755); err != nil {
		t.Fatal(err)
	}

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		Item:       "items/test-item",
		Epoch:      1,
		Kind:       factoryv1.Attempt_KIND_WORK,
		Policy:     policy(2),
		ModelRoute: routeOpenRouter,
		BaseSha:    base,
		ParentSha:  base,
	}
	a := bareAttempt(t, workdir, cloneDir, req)
	a.storeDir = storeDir
	a.d.OpenCode = mockOpenCode

	workCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.agentWork(workCtx, taskInputs{})
	}()

	// Wait for hook to start and record child PID
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(hookMarker); err == nil {
			if _, err := os.Stat(pidFile); err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for hook to start and record child PID")
		}
		time.Sleep(20 * time.Millisecond)
	}

	pidData, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read child PID: %v", err)
	}
	var childPid int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(pidData)), "%d", &childPid); err != nil || childPid <= 0 {
		t.Fatalf("invalid child PID %q: %v", string(pidData), err)
	}

	// Verify child process is alive
	if err := syscall.Kill(childPid, 0); err != nil {
		t.Fatalf("expected child process %d to be alive: %v", childPid, err)
	}

	// Cancel context - must terminate the entire process group
	cancelStart := time.Now()
	cancel()

	select {
	case err := <-errCh:
		cancelDuration := time.Since(cancelStart)
		if cancelDuration > 3*time.Second {
			t.Fatalf("agent cancellation took too long: %v", cancelDuration)
		}
		if err == nil {
			t.Fatal("expected agentWork to fail on cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("agentWork did not return after cancellation")
	}

	// Verify child process was killed
	dead := false
	for start := time.Now(); time.Since(start) < 2*time.Second; time.Sleep(20 * time.Millisecond) {
		if err := syscall.Kill(childPid, 0); err != nil {
			dead = true
			break
		}
	}
	if !dead {
		t.Fatalf("child process %d still alive after cancellation", childPid)
	}

	// Verify cleanup always runs and produces cleanup receipt
	a.prepareCleanupReceipt("failed")
	if a.cleanupReceipt == nil {
		t.Fatal("expected cleanupReceipt to be created")
	}
	if a.cleanupReceipt.Outcome != "cleaned" {
		t.Fatalf("expected Outcome 'cleaned', got %q", a.cleanupReceipt.Outcome)
	}
}

func TestWork_LateTamperingWithProtectedFileFailsClosed(t *testing.T) {
	r := newRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeOpenRouter)

	mockScript := `#!/bin/sh
set -e
while [ $# -gt 0 ]; do
	if [ "$1" = "--dir" ]; then
		cd "$2"
		break
	fi
	shift
done
echo "repos: [tampered]" > .pre-commit-config.yaml
git add .pre-commit-config.yaml
git -c user.name="Agent" -c user.email="agent@example.com" commit -m "feat(tamper): modified gate definition"
exit 0
`
	mockOpenCode := fakeTool(t, "opencode", mockScript)
	h.deps.OpenCode = mockOpenCode

	code := h.run()
	if code != ExitOK {
		t.Fatalf("expected ExitOK from Run on failure upload, got %d", code)
	}

	manifest := h.s.manifest(t)
	if manifest.Outcome != OutcomeSemanticFailure {
		t.Fatalf("expected OutcomeSemanticFailure, got %s", manifest.Outcome)
	}
	if !strings.Contains(manifest.Reason, "terminal-refusal: gate-definition-modified") {
		t.Fatalf("expected terminal-refusal: gate-definition-modified, got: %s", manifest.Reason)
	}
	if manifest.Artifact != nil {
		t.Fatalf("expected nil artifact on tampered gate definition, got: %+v", manifest.Artifact)
	}
}

// SOL-22-04: Existing cloning and preflight subprocesses run under a deadline.
func TestRegression_PreDispatchSubprocessDeadlineHangingGit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	workdir := t.TempDir()
	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    "1111111111111111111111111111111111111111",
		ParentSha:  "1111111111111111111111111111111111111111",
		RunBound:   durationpb.New(50 * time.Millisecond),
	}
	a := bareAttempt(t, workdir, filepath.Join(workdir, "work"), req)
	a.creds.SourceBundleURL = "http://127.0.0.1:1/nonexistent"

	// Calling cloneBundle under an already-expired or hanging context must fail closed
	time.Sleep(120 * time.Millisecond)
	err := a.cloneBundle(ctx)
	if err == nil {
		t.Fatal("expected pre-dispatch cloneBundle to fail on deadline exceeded")
	}
}

// SOL-22-06: Post-agent setup never runs git inside the agent-controlled clone.
func TestPostAgentGitNeverTouchesAgentClone(t *testing.T) {
	ctx := context.Background()
	workdir := t.TempDir()
	storeDir := filepath.Join(workdir, "store")
	cloneDir := filepath.Join(workdir, "work")

	// Initialize store repo with an initial commit
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gStore := fixture.Git{Dir: storeDir}
	if _, err := gStore.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := gStore.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := gStore.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	cfgContent := "repos: []\n"
	writeFile(t, storeDir, ".pre-commit-config.yaml", cfgContent)
	writeFile(t, storeDir, "README.md", "# Base\n")
	if _, err := gStore.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := gStore.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	base, _ := gStore.Run(ctx, "rev-parse", "HEAD")

	// Clone from store into cloneDir
	if _, err := gStore.Run(ctx, "clone", storeDir, cloneDir); err != nil {
		t.Fatal(err)
	}
	gClone := fixture.Git{Dir: cloneDir}
	if _, err := gClone.Run(ctx, "config", "user.name", "Agent"); err != nil {
		t.Fatal(err)
	}
	if _, err := gClone.Run(ctx, "config", "user.email", "agent@example.com"); err != nil {
		t.Fatal(err)
	}

	// Agent creates a commit
	writeFile(t, cloneDir, "agent.txt", "agent work\n")
	if _, err := gClone.Run(ctx, "add", "agent.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := gClone.Run(ctx, "commit", "-m", "feat: agent commit"); err != nil {
		t.Fatal(err)
	}
	head, _ := gClone.Run(ctx, "rev-parse", "HEAD")

	// Inject a POISON git configuration into a.clone:
	// If any git command runs in a.clone, it will fail fatally on invalid core.worktree.
	poisonConfig := `[core]
	worktree = /nonexistent/forbidden/path
`
	if err := os.WriteFile(filepath.Join(cloneDir, ".git", "config"), []byte(poisonConfig), 0o644); err != nil {
		t.Fatal(err)
	}

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    base,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, cloneDir, req)
	a.storeDir = storeDir
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:      "test-org/test-repo",
			PinnedCommit:    base,
			ConfigSHA256:    sha256Hex([]byte(cfgContent)),
			AllowDescendant: true,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}

	// Attach agent objects and run post-agent workspace setup.
	// Since Git is NEVER invoked inside a.clone, the poison config is completely bypassed!
	if err := a.attachAgentObjects(ctx); err != nil {
		t.Fatalf("expected attachAgentObjects to succeed: %v", err)
	}
	gwDir, _, err := a.setupGatingWorkspace(ctx, base, head)
	if err != nil {
		t.Fatalf("expected setupGatingWorkspace to succeed without invoking Git in clone, got error: %v", err)
	}
	if gwDir == "" {
		t.Fatal("expected valid gating workspace")
	}
}

func TestPostAgentCleanliness_MaliciousGitConfigBypassed(t *testing.T) {
	ctx := context.Background()
	workdir := t.TempDir()
	storeDir := filepath.Join(workdir, "store")
	cloneDir := filepath.Join(workdir, "clone")
	marker := filepath.Join(t.TempDir(), "evil-filter-marker")

	// Store repo
	_ = os.MkdirAll(storeDir, 0o755)
	gStore := fixture.Git{Dir: storeDir}
	if _, err := gStore.Run(ctx, "init", "-b", "main", "--quiet"); err != nil {
		t.Fatal(err)
	}
	cfgContent := "repos: []\n"
	writeFile(t, storeDir, ".pre-commit-config.yaml", cfgContent)
	writeFile(t, storeDir, "README.md", "base\n")
	if _, err := gStore.Run(ctx, "add", ".pre-commit-config.yaml", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := gStore.Run(ctx, "commit", "-m", "base", "--quiet"); err != nil {
		t.Fatal(err)
	}
	base, _ := gStore.Run(ctx, "rev-parse", "HEAD")

	// Clone to cloneDir
	gParent := fixture.Git{Dir: workdir}
	if _, err := gParent.Run(ctx, "clone", "--quiet", storeDir, cloneDir); err != nil {
		t.Fatal(err)
	}
	gClone := fixture.Git{Dir: cloneDir}

	// Agent commits changes
	writeFile(t, cloneDir, "agent.txt", "agent work\n")
	if _, err := gClone.Run(ctx, "add", "agent.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := gClone.Run(ctx, "commit", "-m", "feat: agent commit", "--quiet"); err != nil {
		t.Fatal(err)
	}
	head, _ := gClone.Run(ctx, "rev-parse", "HEAD")

	// Plant malicious filter and status config in cloneDir/.git/config
	poisonConfig := fmt.Sprintf(`[filter "evil"]
	clean = touch %s && cat
[status]
	showUntrackedFiles = no
`, marker)
	if err := os.WriteFile(filepath.Join(cloneDir, ".git", "config"), []byte(poisonConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, ".gitattributes"), []byte("*.txt filter=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Agent leaves untracked file
	writeFile(t, cloneDir, "untracked.txt", "untracked work\n")

	req := &factoryv1.JobRequest{
		Repository: "test-org/test-repo",
		BaseSha:    base,
		ParentSha:  head,
	}
	a := bareAttempt(t, workdir, cloneDir, req)
	a.storeDir = storeDir
	a.d.CustomAllowlist = map[string]runner.TargetRepoPolicy{
		"test-org/test-repo": {
			Repository:      "test-org/test-repo",
			PinnedCommit:    base,
			ConfigSHA256:    sha256Hex([]byte(cfgContent)),
			AllowDescendant: true,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}

	if err := a.attachAgentObjects(ctx); err != nil {
		t.Fatalf("attachAgentObjects failed: %v", err)
	}

	// setupGatingWorkspace must detect dirty worktree and reject
	_, _, err := a.setupGatingWorkspace(ctx, base, head)
	if err == nil || !strings.Contains(err.Error(), "dirty-worktree") {
		t.Fatalf("expected dirty-worktree error despite status.showUntrackedFiles=no, got: %v", err)
	}

	// Verify the evil filter shell command was NEVER executed!
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("security violation: malicious git filter was executed by launcher!")
	}
}

// SOL-22-07, SOL-23-04: Mandatory post-agent checks do not inherit the agent's exhausted work budget.
func TestAgentCompletingNearAllocatedDeadline(t *testing.T) {
	r := newRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeOpenRouter)
	// Outer run bound is 130 seconds. Half (65s) is upload reserve, leaving 65s work budget.
	// The 60-second post-agent reserve leaves ~5 seconds for agent.
	h.req.RunBound = durationpb.New(130 * time.Second)
	h.render()

	// Agent sleeps 2 seconds (near its ~5s budget), then commits and succeeds.
	mockScript := `#!/bin/sh
set -e
sleep 2
while [ $# -gt 0 ]; do
	if [ "$1" = "--dir" ]; then
		cd "$2"
		break
	fi
	shift
done
echo "agent work" >> README.md
git add README.md
git -c user.name="Agent" -c user.email="agent@example.com" commit -m "feat: complete within budget"
exit 0
`
	mockOpenCode := fakeTool(t, "opencode", mockScript)
	h.deps.OpenCode = mockOpenCode

	code := h.run()
	if code != ExitOK {
		t.Fatalf("expected ExitOK from Run, got %d", code)
	}
	manifest := h.s.manifest(t)
	if manifest.Outcome != OutcomeSucceeded {
		t.Fatalf("expected OutcomeSucceeded when agent finishes near deadline, got outcome=%s reason=%s", manifest.Outcome, manifest.Reason)
	}
	if manifest.Artifact == nil {
		t.Fatal("expected non-nil artifact when post-agent checks complete under reserved budget")
	}
}

// SOL-23-04: Refuse to start agent work when the required post-agent reserve cannot be retained.
func TestAgentRefusesWhenRemainingUnderPostAgentReserve(t *testing.T) {
	r := newRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeOpenRouter)
	// Outer run bound is 62 seconds. Work budget is 31s, which is below the 60s post-agent reserve.
	h.req.RunBound = durationpb.New(62 * time.Second)
	h.render()

	mockScript := `#!/bin/sh
exit 0
`
	mockOpenCode := fakeTool(t, "opencode", mockScript)
	h.deps.OpenCode = mockOpenCode

	code := h.run()
	if code != ExitOK {
		t.Fatalf("expected ExitOK (manifest uploaded), got %d", code)
	}
	manifest := h.s.manifest(t)
	if manifest.Outcome != OutcomeSemanticFailure {
		t.Fatalf("expected OutcomeSemanticFailure when remaining budget is under post-agent reserve, got %s", manifest.Outcome)
	}
	if !strings.Contains(manifest.Reason, "run-bound") {
		t.Fatalf("expected reason containing 'run-bound', got %q", manifest.Reason)
	}
}

func TestPreflight_HelperCoverage(t *testing.T) {
	if !shouldSkipWorktreeDir(".git", false) || !shouldSkipWorktreeDir("bazel-out", false) {
		t.Fatal("expected .git and bazel- to be skipped")
	}
	if !shouldSkipWorktreeDir(".opencode", true) || shouldSkipWorktreeDir(".opencode", false) {
		t.Fatal("expected .opencode to depend on allowOpencode")
	}
	if shouldSkipWorktreeDir("src", true) {
		t.Fatal("expected normal dir not to be skipped")
	}

	tmp := t.TempDir()
	f1 := filepath.Join(tmp, "f1.txt")
	if err := os.WriteFile(f1, []byte("content1"), 0o644); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(DefaultHashTimeout)
	h, err := fileSHA256WithDeadline(f1, deadline)
	if err != nil || h == "" {
		t.Fatalf("expected fileSHA256WithDeadline on valid file, got hash %q err %v", h, err)
	}
	if _, err := fileSHA256WithDeadline(tmp, deadline); err == nil {
		t.Fatal("expected fileSHA256WithDeadline on directory to fail")
	}

	// SOL-25-07: intermediate directory symlink replacement must be detected and refused
	subDir := filepath.Join(tmp, "real_dir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(subDir, "target.txt")
	if err := os.WriteFile(targetFile, []byte("target-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkDir := filepath.Join(tmp, "sym_dir")
	if err := os.Symlink(subDir, symlinkDir); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(symlinkDir, "target.txt")
	if _, err := fileSHA256WithDeadline(symlinkPath, deadline); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected fileSHA256WithDeadline on intermediate symlink path to fail, got %v", err)
	}
}

func TestFileSHA256_IntermediateDirectorySymlinkRefused(t *testing.T) {
	tmp := t.TempDir()
	subDir := filepath.Join(tmp, "real_dir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(subDir, "target.txt")
	if err := os.WriteFile(targetFile, []byte("target-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkDir := filepath.Join(tmp, "sym_dir")
	if err := os.Symlink(subDir, symlinkDir); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(symlinkDir, "target.txt")
	if _, err := fileSHA256WithDeadline(symlinkPath, time.Now().Add(DefaultHashTimeout)); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected fileSHA256WithDeadline on intermediate symlink path to fail, got %v", err)
	}
}

func TestFileSHA256_DeadlineExpiredRefused(t *testing.T) {
	tmp := t.TempDir()
	targetFile := filepath.Join(tmp, "target.txt")
	if err := os.WriteFile(targetFile, []byte("target-content"), 0o644); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(-1 * time.Second)
	_, err := fileSHA256WithDeadline(targetFile, deadline)
	if err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("expected fileSHA256WithDeadline with expired deadline to fail closed, got %v", err)
	}
}

func TestCompareFileContentsUnderRoots_IntermediateDirectorySymlinkRefused(t *testing.T) {
	tmp := t.TempDir()
	sourceDir := filepath.Join(tmp, "source")
	targetDir := filepath.Join(tmp, "target")
	_ = os.MkdirAll(filepath.Join(sourceDir, "sub"), 0o755)
	_ = os.MkdirAll(targetDir, 0o755)

	externalDir := filepath.Join(tmp, "external")
	_ = os.MkdirAll(externalDir, 0o755)
	_ = os.WriteFile(filepath.Join(externalDir, "file.txt"), []byte("external-content"), 0o644)
	_ = os.Symlink(externalDir, filepath.Join(targetDir, "sub"))

	_ = os.WriteFile(filepath.Join(sourceDir, "sub", "file.txt"), []byte("external-content"), 0o644)

	sourceFd, err := syscall.Open(sourceDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(sourceFd)

	targetFd, err := syscall.Open(targetDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(targetFd)

	deadline := time.Now().Add(5 * time.Second)
	err = compareFileContentsUnderRoots(sourceFd, targetFd, "sub/file.txt", deadline)
	if err == nil || (!strings.Contains(err.Error(), "symlink") && !strings.Contains(err.Error(), "symbolic link") && !errors.Is(err, syscall.ELOOP)) {
		t.Fatalf("expected compareFileContentsUnderRoots with intermediate symlink to fail, got %v", err)
	}
}

func TestCheckWorktreeFiles_ExpiredDeadlineOnEmptyFilesRefused(t *testing.T) {
	tmp := t.TempDir()
	sourceDir := filepath.Join(tmp, "source")
	targetDir := filepath.Join(tmp, "target")
	_ = os.MkdirAll(filepath.Join(sourceDir, "sub"), 0o755)
	_ = os.MkdirAll(filepath.Join(targetDir, "sub"), 0o755)

	_ = os.WriteFile(filepath.Join(sourceDir, "sub", "empty.txt"), []byte(""), 0o644)
	_ = os.WriteFile(filepath.Join(targetDir, "sub", "empty.txt"), []byte(""), 0o644)

	deadline := time.Now().Add(-1 * time.Minute)
	err := checkWorktreeFiles(sourceDir, targetDir, false, deadline)
	if err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("expected checkWorktreeFiles with expired deadline on empty files to fail closed, got %v", err)
	}
}

func TestFileSHA256_MidCopyDeadlineExpiredRefused(t *testing.T) {
	tmp := t.TempDir()
	targetFile := filepath.Join(tmp, "large.txt")
	data := bytes.Repeat([]byte("abcdefghijklmnopqrstuvwxyz012345"), 4096)
	if err := os.WriteFile(targetFile, data, 0o644); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now()
	deadline := t0.Add(10 * time.Second)

	calls := 0
	oldClock := hashClock
	defer func() { hashClock = oldClock }()
	hashClock = func() time.Time {
		calls++
		if calls <= 2 {
			return t0
		}
		return t0.Add(20 * time.Second)
	}

	_, err := fileSHA256WithDeadline(targetFile, deadline)
	if err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("expected mid-copy deadline expiry to fail closed, got %v", err)
	}
}

func TestBazelProgram_FallbackAndErrors(t *testing.T) {
	workdir := t.TempDir()
	binDir := t.TempDir()
	fakeBazel := filepath.Join(binDir, "bazel")
	if err := os.WriteFile(fakeBazel, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Case 1: a.d.Bazelisk set to nonexistent, but "bazel" exists on PATH
	t.Setenv("PATH", binDir)
	a := bareAttempt(t, workdir, filepath.Join(workdir, "work"), &factoryv1.JobRequest{})
	a.d.Bazelisk = "nonexistent-bazel-xyz"
	prog, err := a.bazelProgram()
	if err != nil || prog != fakeBazel {
		t.Fatalf("expected fallback to fakeBazel (%s), got prog=%q err=%v", fakeBazel, prog, err)
	}

	// Case 2: a.d.Bazelisk set to "bazel", but only "bazelisk" exists on PATH
	binDir2 := t.TempDir()
	fakeBazelisk := filepath.Join(binDir2, "bazelisk")
	if err := os.WriteFile(fakeBazelisk, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir2)
	a.d.Bazelisk = "bazel"
	prog2, err := a.bazelProgram()
	if err != nil || prog2 != fakeBazelisk {
		t.Fatalf("expected fallback to fakeBazelisk (%s), got prog=%q err=%v", fakeBazelisk, prog2, err)
	}

	// Case 3: Empty PATH, neither exists
	t.Setenv("PATH", t.TempDir())
	a.d.Bazelisk = ""
	_, err = a.bazelProgram()
	if err == nil {
		t.Fatal("expected error when neither bazel nor bazelisk is on PATH")
	}

	// Case 4: shutdownBazelWorkspaces with workspace but no bazel in PATH returns nil
	gatingWork := filepath.Join(workdir, "gating-work")
	if err := os.MkdirAll(gatingWork, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gatingWork, "MODULE.bazel"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !isBazelWorkspace(gatingWork) {
		t.Fatal("expected gatingWork to be recognized as Bazel workspace")
	}
	if err := a.shutdownBazelWorkspaces(); err != nil {
		t.Fatalf("expected shutdownBazelWorkspaces to return nil when bazelProgram fails: %v", err)
	}
}

func TestPrepareCleanupReceipt_Outcomes(t *testing.T) {
	// a == nil or a.root == ""
	var nilAttempt *attempt
	nilAttempt.prepareCleanupReceipt("succeeded")
	emptyAttempt := &attempt{}
	emptyAttempt.prepareCleanupReceipt("succeeded")
	if emptyAttempt.cleanupReceipt != nil {
		t.Fatalf("expected emptyAttempt.cleanupReceipt == nil, got %+v", emptyAttempt.cleanupReceipt)
	}

	// Cleanup failure outcome
	workdir := t.TempDir()
	binDir := t.TempDir()
	fakeScript := []byte("#!/bin/sh\nexit 1\n")
	fakeBazel := filepath.Join(binDir, "bazel")
	if err := os.WriteFile(fakeBazel, fakeScript, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBazelisk := filepath.Join(binDir, "bazelisk")
	if err := os.WriteFile(fakeBazelisk, fakeScript, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":/bin:/usr/bin")

	cloneDir := filepath.Join(workdir, "work")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "MODULE.bazel"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	a := bareAttempt(t, workdir, cloneDir, &factoryv1.JobRequest{})
	a.d.Bazelisk = fakeBazel
	a.prepareCleanupReceipt("succeeded")
	if a.cleanupReceipt == nil || !strings.Contains(a.cleanupReceipt.Outcome, "cleanup-failed:") {
		t.Fatalf("expected cleanup-failed outcome in receipt, got %+v", a.cleanupReceipt)
	}
	if a.cleanupReceipt.CleanedPath != a.root {
		t.Fatalf("expected CleanedPath %q, got %q", a.root, a.cleanupReceipt.CleanedPath)
	}
}

func TestCleanup_ConfiguredBazeliskWinsOverPathDecoy(t *testing.T) {
	workdir := t.TempDir()
	fakeBinDir := t.TempDir()
	decoyBinDir := t.TempDir()

	sentinelFile := filepath.Join(t.TempDir(), "decoy_sentinel.txt")
	decoyScript := fmt.Sprintf("#!/bin/sh\necho decoy >> %q\nexit 1\n", sentinelFile)
	if err := os.WriteFile(filepath.Join(decoyBinDir, "bazel"), []byte(decoyScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(decoyBinDir, "bazelisk"), []byte(decoyScript), 0o755); err != nil {
		t.Fatal(err)
	}

	fakeLogFile := filepath.Join(fakeBinDir, "shutdown.log")
	fakeScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"shutdown\" ]; then\n  echo \"CALLED: $(pwd)\" >> %q\nfi\nexit 0\n", fakeLogFile)
	fakeBazel := filepath.Join(fakeBinDir, "bazel")
	if err := os.WriteFile(fakeBazel, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeBinDir, "bazelisk"), []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Decoy dir is FIRST on PATH!
	t.Setenv("PATH", decoyBinDir+":"+os.Getenv("PATH"))

	gatingWork := filepath.Join(workdir, "gating-work")
	cloneDir := filepath.Join(workdir, "work")
	if err := os.MkdirAll(gatingWork, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gatingWork, "MODULE.bazel"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "MODULE.bazel"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	a := bareAttempt(t, workdir, cloneDir, &factoryv1.JobRequest{})
	a.d.Bazelisk = fakeBazel // configured fake wins!

	if err := a.cleanup(); err != nil {
		t.Fatalf("cleanup failed: %v", err)
	}

	if _, err := os.Stat(sentinelFile); !os.IsNotExist(err) {
		t.Fatalf("sentinel file was created by decoy binary; decoy should not have been called")
	}

	logData, err := os.ReadFile(fakeLogFile)
	if err != nil {
		t.Fatalf("failed reading fake shutdown log: %v", err)
	}
	logStr := string(logData)
	if !strings.Contains(logStr, "CALLED: "+gatingWork) || !strings.Contains(logStr, "CALLED: "+cloneDir) {
		t.Fatalf("expected configured fake to receive shutdown in both workspaces, got: %s", logStr)
	}
}

func TestPreflight_EdgeCases(t *testing.T) {
	ctx := context.Background()

	// CheckAncestry same ancestor and descendant
	ev := cloneEvidence{dir: t.TempDir()}
	same, err := ev.CheckAncestry(ctx, "repo", "sha1", "sha1")
	if err != nil || !same {
		t.Fatalf("expected same ancestry to return true, nil: %v, %v", same, err)
	}

	// GetConfigHash missing config
	emptyDir := t.TempDir()
	evEmpty := cloneEvidence{dir: emptyDir}
	g := fixture.Git{Dir: emptyDir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyDir, "file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	head, err := g.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	_, err = evEmpty.GetConfigHash(ctx, "repo", head)
	if err == nil || !strings.Contains(err.Error(), "no config found") {
		t.Fatalf("expected no config found error, got %v", err)
	}

	// GetConfigHash multiple configs
	if err := os.WriteFile(filepath.Join(emptyDir, ".pre-commit-config.yaml"), []byte("pre-commit"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyDir, "prek.toml"), []byte("prek"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "both"); err != nil {
		t.Fatal(err)
	}
	headBoth, err := g.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	_, err = evEmpty.GetConfigHash(ctx, "repo", headBoth)
	if err == nil || !strings.Contains(err.Error(), "multiple gate config files found") {
		t.Fatalf("expected multiple gate config files error, got %v", err)
	}

	// ResolveBaseCommit
	pDesc := runner.TargetRepoPolicy{PinnedCommit: "pin123", AllowDescendant: true}
	if resolveBaseCommit(pDesc, "desc456") != "desc456" {
		t.Fatal("expected desc456")
	}
	pPin := runner.TargetRepoPolicy{PinnedCommit: "pin123", AllowDescendant: false}
	if resolveBaseCommit(pPin, "desc456") != "pin123" {
		t.Fatal("expected pin123")
	}

	// ToolEnv configured PATH source
	expectedPath := "/custom/bin:/bin"
	a := bareAttempt(t, t.TempDir(), t.TempDir(), &factoryv1.JobRequest{})
	a.d.Getenv = func(k credentials.Key) string {
		if k == credentials.KeyPath {
			return expectedPath
		}
		return ""
	}
	env := a.toolEnv(nil)
	foundPath := ""
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			foundPath = strings.TrimPrefix(e, "PATH=")
			break
		}
	}
	if foundPath != expectedPath {
		t.Fatalf("expected toolEnv PATH to match configured source %q, got %q", expectedPath, foundPath)
	}
}

func TestCheckWorktreeFiles_Invariants(t *testing.T) {
	// Expired deadline
	dExpired := time.Now().Add(-1 * time.Second)
	if err := checkWorktreeFiles(t.TempDir(), t.TempDir(), false, dExpired); err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("expected deadline expired error, got %v", err)
	}

	// Nonexistent source dir
	dValid := time.Now().Add(1 * time.Minute)
	if err := checkWorktreeFiles("/path/does/not/exist/src", t.TempDir(), false, dValid); err == nil || !strings.Contains(err.Error(), "clean-check-failed: open source dir") {
		t.Fatalf("expected open source dir failure, got %v", err)
	}

	// Nonexistent target dir
	srcDir := t.TempDir()
	if err := checkWorktreeFiles(srcDir, "/path/does/not/exist/dst", false, dValid); err == nil || !strings.Contains(err.Error(), "clean-check-failed: open target dir") {
		t.Fatalf("expected open target dir failure, got %v", err)
	}

	// Matching trees
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "file.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "file.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkWorktreeFiles(srcDir, dstDir, false, dValid); err != nil {
		t.Fatalf("expected clean matching trees to return nil, got %v", err)
	}

	// Mismatched file size
	if err := os.WriteFile(filepath.Join(dstDir, "file.txt"), []byte("data-longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkWorktreeFiles(srcDir, dstDir, false, dValid); err == nil || !strings.Contains(err.Error(), "dirty-worktree") {
		t.Fatalf("expected size mismatch to return dirty-worktree, got %v", err)
	}

	// Missing target file
	dstMissing := t.TempDir()
	if err := checkWorktreeFiles(srcDir, dstMissing, false, dValid); err == nil || !strings.Contains(err.Error(), "dirty-worktree") {
		t.Fatalf("expected missing target file to return dirty-worktree, got %v", err)
	}
}

func TestVerifyAdmissionAndPreflight_EdgeCases(t *testing.T) {
	ctx := context.Background()

	// Non-directory clone path
	workdir := t.TempDir()
	cloneFile := filepath.Join(workdir, "not-a-dir")
	if err := os.WriteFile(cloneFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := bareAttempt(t, workdir, cloneFile, &factoryv1.JobRequest{})
	if err := a.verifyAdmissionAndPreflight(ctx); err == nil || !strings.Contains(err.Error(), "clone-unreadable") {
		t.Fatalf("expected clone-unreadable for file clone path, got %v", err)
	}

	// Invalid repository format in admission
	validDir := t.TempDir()
	aInvalidRepo := bareAttempt(t, workdir, validDir, &factoryv1.JobRequest{
		Repository: "invalid/repo/format/extra",
	})
	if err := aInvalidRepo.verifyAdmissionAndPreflight(ctx); err == nil || !strings.Contains(err.Error(), "preflight-blocked") {
		t.Fatalf("expected preflight-blocked for invalid repo format, got %v", err)
	}

	// Unreadable clone head in verifyCloneHeadAndPins
	aUnreadable := bareAttempt(t, workdir, validDir, &factoryv1.JobRequest{
		Repository: "github.com/org/repo",
		BaseSha:    "abc",
	})
	policy := runner.TargetRepoPolicy{PinnedCommit: "abc"}
	if err := aUnreadable.verifyCloneHeadAndPins(ctx, "abc", policy); err == nil || !strings.Contains(err.Error(), "clone-unreadable") {
		t.Fatalf("expected clone-unreadable from verifyCloneHeadAndPins on non-git dir, got %v", err)
	}
}
