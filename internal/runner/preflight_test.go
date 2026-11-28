package runner_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"gopkg.in/yaml.v3"
)

const sampleValidPrecommit = `repos:
  - repo: local
    hooks:
      - id: formatting
        name: formatting
        language: system
        entry: echo fmt
      - id: linter
        name: linter
        language: system
        entry: echo lint
      - id: test_runner
        name: test_runner
        language: system
        entry: echo test
      - id: complexity_gate
        name: complexity_gate
        language: system
        entry: echo complexity
`

const sampleValidPrekTOML = `[[repos]]
repo = "local"
[[repos.hooks]]
id = "formatting"
name = "formatting"
entry = "echo fmt"
[[repos.hooks]]
id = "linter"
name = "linter"
entry = "echo lint"
[[repos.hooks]]
id = "test_runner"
name = "test_runner"
entry = "echo test"
[[repos.hooks]]
id = "complexity_gate"
name = "complexity_gate"
entry = "echo complexity"
`

func setupRepo(t *testing.T, precommitContent string) string {
	t.Helper()
	dir := t.TempDir()
	if precommitContent != "" {
		if err := os.WriteFile(filepath.Join(dir, ".pre-commit-config.yaml"), []byte(precommitContent), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func mockVersion(ver string) func(string) (string, error) {
	return func(string) (string, error) {
		return ver, nil
	}
}

type preflightTestCase struct {
	name          string
	setup         func(t *testing.T) (string, runner.PreflightOptions)
	wantPass      bool
	wantStatus    runner.PreflightStatus
	wantMissing   []string
	wantDetected  []string
	wantRunnerVer string
}

func TestTableDrivenPreflight(t *testing.T) {
	tests := []preflightTestCase{
		{
			name: "valid pre-commit config and runnable runner passes",
			setup: func(t *testing.T) (string, runner.PreflightOptions) {
				return setupRepo(t, sampleValidPrecommit), runner.PreflightOptions{
					CheckRunnerVersion: mockVersion("prek 0.5.7"),
				}
			},
			wantPass:      true,
			wantStatus:    runner.StatusPass,
			wantRunnerVer: "prek 0.5.7",
			wantDetected:  []string{runner.GatePrekConfig, runner.GateRunnerRunnable},
		},
		{
			name: "valid prek.toml config passes",
			setup: func(t *testing.T) (string, runner.PreflightOptions) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "prek.toml"), []byte(sampleValidPrekTOML), 0o644); err != nil {
					t.Fatal(err)
				}
				return dir, runner.PreflightOptions{
					CheckRunnerVersion: mockVersion("prek 0.5.7"),
				}
			},
			wantPass:      true,
			wantStatus:    runner.StatusPass,
			wantRunnerVer: "prek 0.5.7",
			wantDetected:  []string{runner.GatePrekConfig, runner.GateRunnerRunnable},
		},
		{
			name: "missing config file fails closed",
			setup: func(t *testing.T) (string, runner.PreflightOptions) {
				return setupRepo(t, ""), runner.PreflightOptions{
					CheckRunnerVersion: mockVersion("prek 0.5.7"),
				}
			},
			wantPass:    false,
			wantStatus:  runner.StatusBlockedMissingTableStakes,
			wantMissing: []string{runner.GatePrekConfig},
		},
		{
			name: "corrupted config file fails closed",
			setup: func(t *testing.T) (string, runner.PreflightOptions) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, ".pre-commit-config.yaml"), []byte("invalid: yaml: ["), 0o644); err != nil {
					t.Fatal(err)
				}
				return dir, runner.PreflightOptions{
					CheckRunnerVersion: mockVersion("prek 0.5.7"),
				}
			},
			wantPass:    false,
			wantStatus:  runner.StatusBlockedMissingTableStakes,
			wantMissing: []string{runner.GatePrekConfig},
		},
		{
			name: "unrunnable runner fails closed",
			setup: func(t *testing.T) (string, runner.PreflightOptions) {
				return setupRepo(t, sampleValidPrecommit), runner.PreflightOptions{
					CheckRunnerVersion: func(string) (string, error) {
						return "", fmt.Errorf("runner crashed")
					},
				}
			},
			wantPass:    false,
			wantStatus:  runner.StatusBlockedMissingTableStakes,
			wantMissing: []string{runner.GateRunnerRunnable},
		},
		{
			name: "trusted runner path nonexistent fails closed",
			setup: func(t *testing.T) (string, runner.PreflightOptions) {
				return setupRepo(t, sampleValidPrecommit), runner.PreflightOptions{
					TrustedRunnerPath: "/nonexistent/bin/prek",
				}
			},
			wantPass:    false,
			wantStatus:  runner.StatusBlockedMissingTableStakes,
			wantMissing: []string{runner.GateRunnerRunnable},
		},
		{
			name: "real executable hook runner path via HookRunnerCmd passes",
			setup: func(t *testing.T) (string, runner.PreflightOptions) {
				dir := setupRepo(t, sampleValidPrecommit)
				runnerScript := filepath.Join(t.TempDir(), "runner")
				if err := os.WriteFile(runnerScript, []byte("#!/bin/sh\necho 'prek 0.5.7'\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				return dir, runner.PreflightOptions{
					HookRunnerCmd: runnerScript,
				}
			},
			wantPass:      true,
			wantStatus:    runner.StatusPass,
			wantRunnerVer: "prek 0.5.7",
			wantDetected:  []string{runner.GatePrekConfig, runner.GateRunnerRunnable},
		},
		{
			name: "empty output from runner binary fails closed",
			setup: func(t *testing.T) (string, runner.PreflightOptions) {
				dir := setupRepo(t, sampleValidPrecommit)
				runnerScript := filepath.Join(t.TempDir(), "runner")
				if err := os.WriteFile(runnerScript, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				return dir, runner.PreflightOptions{
					HookRunnerCmd: runnerScript,
				}
			},
			wantPass:    false,
			wantStatus:  runner.StatusBlockedMissingTableStakes,
			wantMissing: []string{runner.GateRunnerRunnable},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runPreflightTableCase(t, tc)
		})
	}
}

func runPreflightTableCase(t *testing.T, tc preflightTestCase) {
	dir, opts := tc.setup(t)
	if opts.TargetRepository == "" {
		opts.TargetRepository = "test-org/test-repo"
		opts.BaseSHA = "1111111111111111111111111111111111111111"
		var cfgSHA string
		if data, err := os.ReadFile(filepath.Join(dir, ".pre-commit-config.yaml")); err == nil {
			h := sha256.Sum256(data)
			cfgSHA = hex.EncodeToString(h[:])
		} else if data, err := os.ReadFile(filepath.Join(dir, "prek.toml")); err == nil {
			h := sha256.Sum256(data)
			cfgSHA = hex.EncodeToString(h[:])
		} else {
			cfgSHA = strings.Repeat("0", 64)
		}
		opts.CustomAllowlist = map[string]runner.TargetRepoPolicy{
			"test-org/test-repo": {
				Repository:   "test-org/test-repo",
				PinnedCommit: "1111111111111111111111111111111111111111",
				ConfigSHA256: cfgSHA,
				DeclaredGates: []runner.GateDefinition{
					{Gate: runner.GateFormatting, Command: "echo format"},
				},
			},
		}
	}
	rep, err := runner.VerifyTargetRepoPreflightContext(context.Background(), dir, opts)
	if tc.wantPass {
		assertPreflightPass(t, rep, err, tc)
	} else {
		assertPreflightFailure(t, rep, err, tc)
	}
}

func assertPreflightPass(t *testing.T, rep *runner.PreflightBlockerReport, err error, tc preflightTestCase) {
	t.Helper()
	if err != nil {
		t.Fatalf("expected pass, got err=%v report=%+v", err, rep)
	}
	if !rep.Passed || rep.Status != tc.wantStatus {
		t.Fatalf("expected status %s, got %+v", tc.wantStatus, rep)
	}
	if tc.wantRunnerVer != "" && rep.RunnerVersion != tc.wantRunnerVer {
		t.Fatalf("expected runner version %q, got %q", tc.wantRunnerVer, rep.RunnerVersion)
	}
	for _, g := range tc.wantDetected {
		if !contains(rep.DetectedGates, g) {
			t.Errorf("expected detected gate %s, got %v", g, rep.DetectedGates)
		}
	}
}

func assertPreflightFailure(t *testing.T, rep *runner.PreflightBlockerReport, err error, tc preflightTestCase) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected failure, got nil report=%+v", rep)
	}
	if rep.Passed || rep.Status != tc.wantStatus {
		t.Fatalf("expected status %s, got %+v", tc.wantStatus, rep)
	}
	for _, g := range tc.wantMissing {
		if !contains(rep.MissingGates, g) {
			t.Errorf("expected missing gate %s, got %v", g, rep.MissingGates)
		}
	}
}

func TestPreflightInaccessibleAndNonDirectoryPaths(t *testing.T) {
	opts := runner.PreflightOptions{}
	_, err := runner.VerifyTargetRepoPreflightContext(context.Background(), "/nonexistent/repo/dir", opts)
	if err == nil {
		t.Fatal("expected error on nonexistent directory")
	}

	tmpFile := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(tmpFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = runner.VerifyTargetRepoPreflightContext(context.Background(), tmpFile, opts)
	if err == nil {
		t.Fatal("expected error when path is regular file, not directory")
	}
}

func TestTargetAdmission_NilAllowlistRefused(t *testing.T) {
	_, err := runner.AdmitTargetRepo("example-partner/demo-platform", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil)
	if err == nil {
		t.Fatal("expected nil allowlist to be refused")
	}
	if !strings.Contains(err.Error(), "target allowlist is nil or empty") {
		t.Fatalf("expected nil/empty error, got %v", err)
	}
}

func TestTargetAdmission_ExactPin(t *testing.T) {
	policy, err := runner.AdmitTargetRepo("example-partner/demo-platform", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", fixtureAllowlist)
	if err != nil {
		t.Fatalf("expected admission, got %v", err)
	}
	if policy.Repository != "example-partner/demo-platform" {
		t.Fatalf("expected repository example-partner/demo-platform, got %s", policy.Repository)
	}
	if len(policy.DeclaredGates) != 4 {
		t.Fatalf("expected 4 declared gates, got %d", len(policy.DeclaredGates))
	}
}

func TestTargetAdmission_AncestryPin(t *testing.T) {
	policy, err := runner.AdmitTargetRepo("example-org/software-factory", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", fixtureAllowlist)
	if err != nil {
		t.Fatalf("expected admission for pinned commit, got %v", err)
	}
	if len(policy.DeclaredGates) != 4 {
		t.Fatalf("expected 4 declared gates, got %d", len(policy.DeclaredGates))
	}
}

func TestTargetAdmission_FailClosed(t *testing.T) {
	cases := []struct {
		name    string
		repo    string
		sha     string
		wantErr string
	}{
		{"empty repo", "", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "invalid"},
		{"malformed repo no slash", "software-factory", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "invalid"},
		{"malformed repo extra slash", "a/b/c", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "invalid"},
		{"empty sha", "example-org/software-factory", "", "must be a 40-character"},
		{"short sha", "example-org/software-factory", "bbbbbbbb", "must be a 40-character"},
		{"long sha", "example-org/software-factory", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb12", "must be a 40-character"},
		{"uppercase sha", "example-org/software-factory", "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", "must be a 40-character"},
		{"non-hex sha", "example-org/software-factory", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz", "must be a 40-character"},
		{"unallowlisted alternate commit", "example-partner/demo-platform", "dddddddddddddddddddddddddddddddddddddddd", "does not match factory-pinned commit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runner.AdmitTargetRepo(tc.repo, tc.sha, fixtureAllowlist)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestTargetAdmission_EmptyGateListFailsClosed(t *testing.T) {
	custom := map[string]runner.TargetRepoPolicy{
		"custom-org/custom-repo": {
			Repository:    "custom-org/custom-repo",
			PinnedCommit:  "2222222222222222222222222222222222222222",
			DeclaredGates: []runner.GateDefinition{},
		},
	}
	_, err := runner.AdmitTargetRepo("custom-org/custom-repo", "2222222222222222222222222222222222222222", custom)
	if err == nil {
		t.Fatal("expected failure on policy with zero declared gates")
	}
	if !strings.Contains(err.Error(), "empty declared gates list") {
		t.Fatalf("expected error mentioning empty declared gates list, got %v", err)
	}
}

func TestTargetAdmission_UnknownRepository(t *testing.T) {
	_, err := runner.AdmitTargetRepo("evil-org/evil-repo", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", fixtureAllowlist)
	if err == nil {
		t.Fatal("expected error for unallowlisted repository")
	}
	if !strings.Contains(err.Error(), "not in the factory-owned allowlist") {
		t.Fatalf("expected allowlist error, got %v", err)
	}
}

func TestTargetAdmission_MismatchedCommitSHA(t *testing.T) {
	_, err := runner.AdmitTargetRepo("example-partner/demo-platform", "1111111111111111111111111111111111111111", fixtureAllowlist)
	if err == nil {
		t.Fatal("expected error for mismatched commit")
	}
	if !strings.Contains(err.Error(), "does not match factory-pinned commit") {
		t.Fatalf("expected commit mismatch error, got %v", err)
	}
}

func TestTargetAdmission_CustomAllowlist(t *testing.T) {
	custom := map[string]runner.TargetRepoPolicy{
		"custom-org/custom-repo": {
			Repository:   "custom-org/custom-repo",
			PinnedCommit: "2222222222222222222222222222222222222222",
			ConfigSHA256: strings.Repeat("0", 64),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "echo format"},
			},
		},
	}
	p, err := runner.AdmitTargetRepo("custom-org/custom-repo", "2222222222222222222222222222222222222222", custom)
	if err != nil {
		t.Fatalf("expected custom admission, got %v", err)
	}
	if p.Repository != "custom-org/custom-repo" {
		t.Fatalf("expected custom-org/custom-repo, got %s", p.Repository)
	}
}

func verifyPolicyDistinctGates(t *testing.T, policy runner.TargetRepoPolicy) {
	t.Helper()
	if len(policy.DeclaredGates) != 4 {
		t.Fatalf("expected 4 declared gates, got %d", len(policy.DeclaredGates))
	}
	seenGates := make(map[string]bool)
	seenCmds := make(map[string]bool)
	for _, g := range policy.DeclaredGates {
		if seenGates[g.Gate] {
			t.Fatalf("duplicate gate type %s", g.Gate)
		}
		seenGates[g.Gate] = true
		if seenCmds[g.Command] {
			t.Fatalf("duplicate command %s across gates", g.Command)
		}
		seenCmds[g.Command] = true
	}
}

const fixtureTargetConfig = `repos:
  - repo: local
    hooks:
      - id: go-format
        name: go-format
        entry: tools/hooks/run.sh gate go-format
        language: system
      - id: shell-lint
        name: shell-lint
        entry: tools/hooks/run.sh gate shell-lint
        language: system
      - id: affected-tests
        name: affected-tests
        entry: tools/hooks/run.sh affected-tests
        language: system
        stages: [pre-push]
      - id: suppressions
        name: suppressions
        entry: tools/hooks/run.sh gate suppressions
        language: system
`

func fixtureTargetPolicy(repo, pin string, descendants bool) runner.TargetRepoPolicy {
	sum := sha256.Sum256([]byte(fixtureTargetConfig))
	return runner.TargetRepoPolicy{
		Repository: repo, PinnedCommit: pin, ConfigSHA256: hex.EncodeToString(sum[:]), AllowDescendant: descendants,
		DeclaredGates: []runner.GateDefinition{
			{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			{Gate: runner.GateLinter, Command: "prek run --all-files shell-lint"},
			{Gate: runner.GateTestRunner, Command: "prek run --all-files affected-tests --hook-stage pre-push"},
			{Gate: runner.GateSuppressions, Command: "prek run --all-files suppressions"},
		},
	}
}

var fixtureAllowlist = map[string]runner.TargetRepoPolicy{
	"example-org/software-factory":  fixtureTargetPolicy("example-org/software-factory", strings.Repeat("b", 40), true),
	"example-org/e2e-target":        fixtureTargetPolicy("example-org/e2e-target", strings.Repeat("c", 40), true),
	"example-partner/demo-platform": fixtureTargetPolicy("example-partner/demo-platform", strings.Repeat("a", 40), false),
}

type rawHookSpec struct {
	ID     string   `yaml:"id"`
	Stages []string `yaml:"stages"`
}

func parseHookSpecsFromConfig(t *testing.T, data []byte) map[string]rawHookSpec {
	t.Helper()
	var cfg struct {
		Repos []struct {
			Hooks []rawHookSpec `yaml:"hooks"`
		} `yaml:"repos"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("failed to parse config: %v", err)
	}
	specs := make(map[string]rawHookSpec)
	for _, r := range cfg.Repos {
		for _, h := range r.Hooks {
			specs[h.ID] = h
		}
	}
	return specs
}

func parseCommandHookAndStage(cmd string) (string, string) {
	fields := strings.Fields(cmd)
	var hookID string
	stage := "pre-commit"
	for i := 0; i < len(fields); i++ {
		if fields[i] == "--hook-stage" && i+1 < len(fields) {
			stage = fields[i+1]
			i++
		} else if !strings.HasPrefix(fields[i], "-") && fields[i] != "prek" && fields[i] != "run" {
			hookID = fields[i]
		}
	}
	return hookID, stage
}

func verifyHookStageMatch(t *testing.T, hookID, cmdStage string, hook rawHookSpec) {
	t.Helper()
	if len(hook.Stages) == 0 {
		return
	}
	matched := false
	for _, st := range hook.Stages {
		if st == cmdStage {
			matched = true
			break
		}
	}
	if !matched {
		t.Errorf("hook %s configured stages %v do not match command stage %s", hookID, hook.Stages, cmdStage)
	}
}

func verifyPolicyGatesAgainstSpecs(t *testing.T, repo string, policy runner.TargetRepoPolicy, specs map[string]rawHookSpec) {
	t.Helper()
	for _, g := range policy.DeclaredGates {
		hookID, cmdStage := parseCommandHookAndStage(g.Command)
		hook, ok := specs[hookID]
		if !ok {
			t.Fatalf("parsed hook ID %q from command %q does not exist in %s config", hookID, g.Command, repo)
		}
		verifyHookStageMatch(t, hookID, cmdStage, hook)
	}
}

func TestTargetPolicyGateCommandsResolveInRepo(t *testing.T) {
	// SF-JOB15-02 & ARGON-05: Test that for every allowlisted target repository,
	// declared gate commands parse hook IDs and stages directly and resolve against
	// the target's pinned pre-commit config.
	for repo, policy := range fixtureAllowlist {
		t.Run(repo, func(t *testing.T) {
			verifyPolicyDistinctGates(t, policy)
			data := []byte(fixtureTargetConfig)
			h := sha256.Sum256(data)
			gotHash := hex.EncodeToString(h[:])
			if gotHash != policy.ConfigSHA256 {
				t.Fatalf("config hash %s does not match policy %s", gotHash, policy.ConfigSHA256)
			}
			specs := parseHookSpecsFromConfig(t, data)
			verifyPolicyGatesAgainstSpecs(t, repo, policy, specs)
		})
	}
}

func TestValidateGateClassMapping(t *testing.T) {
	// SF-JOB16-03: Validate that declared gate classes map to legitimate checks.
	for repo, policy := range fixtureAllowlist {
		if err := runner.ValidateGateClassMapping(policy.DeclaredGates); err != nil {
			t.Fatalf("repo %s has invalid gate mapping: %v", repo, err)
		}
	}

	negCases := []struct {
		name string
		gate string
		cmd  string
	}{
		{"complexity credited by suppressions", runner.GateComplexityGate, "prek run --all-files suppressions"},
		{"complexity credited by merge-conflict", runner.GateComplexityGate, "prek run --all-files check-merge-conflict"},
		{"formatting credited by test", runner.GateFormatting, "prek run --all-files pytest"},
		{"linter credited by format", runner.GateLinter, "prek run --all-files go-format"},
		{"test_runner credited by lint", runner.GateTestRunner, "prek run --all-files shell-lint"},
		{"suppressions credited by test", runner.GateSuppressions, "prek run --all-files affected-tests"},
		{"commit_identity credited by lint", runner.GateCommitIdentity, "prek run --all-files shell-lint"},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			gates := []runner.GateDefinition{
				{Gate: tc.gate, Command: tc.cmd},
			}
			if err := runner.ValidateGateClassMapping(gates); err == nil {
				t.Fatalf("expected error for miscredited gate %s with %s, got nil", tc.gate, tc.cmd)
			}
		})
	}
}

type mockGitRunner struct {
	files map[string]string
}

func (m *mockGitRunner) handleCatFile(args []string) (string, error) {
	target := args[len(args)-1]
	parts := strings.SplitN(target, ":", 2)
	if len(parts) == 2 {
		if _, ok := m.files[parts[1]]; ok {
			return "", nil
		}
	}
	return "", fmt.Errorf("not found")
}

func (m *mockGitRunner) handleShow(args []string) (string, error) {
	target := args[len(args)-1]
	parts := strings.SplitN(target, ":", 2)
	if len(parts) == 2 {
		if content, ok := m.files[parts[1]]; ok {
			return content, nil
		}
	}
	return "", fmt.Errorf("not found")
}

func (m *mockGitRunner) Run(_ context.Context, args ...string) (string, error) {
	if len(args) < 2 {
		return "", fmt.Errorf("too few args")
	}
	if args[len(args)-3] == "cat-file" && args[len(args)-2] == "-e" {
		return m.handleCatFile(args)
	}
	if args[len(args)-2] == "show" {
		return m.handleShow(args)
	}
	return "", fmt.Errorf("unhandled mock git cmd: %v", args)
}

func TestDeriveGateDefinitionPaths(t *testing.T) {
	// SF-JOB16-01: Verify gate definition paths derived from base commit objects.
	mockGit := &mockGitRunner{
		files: map[string]string{
			".pre-commit-config.yaml": "repos:\n  - repo: local\n    hooks:\n      - id: go-format\n        entry: tools/hooks/run.sh gate go-format\n",
			"tools/hooks/run.sh":      "#!/bin/sh\n",
			"tools/hooks":             "dir",
			"tools/quality":           "dir",
			"BUILD.bazel":             "# root build",
		},
	}
	paths, err := runner.DeriveGateDefinitionPaths(context.Background(), mockGit, "1111111111111111111111111111111111111111")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	expected := []string{".pre-commit-config.yaml", "BUILD.bazel", "tools/hooks", "tools/hooks/run.sh", "tools/quality"}
	if len(paths) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, paths)
	}
	for i, exp := range expected {
		if paths[i] != exp {
			t.Errorf("at index %d: expected %s, got %s", i, exp, paths[i])
		}
	}
}

func TestTargetAdmission_ConfigSHA256Mismatch(t *testing.T) {
	// SF-JOB14-02: Policy ConfigSHA256 ensures hook configuration cannot be replaced with 'entry: true'.
	dir := setupRepo(t, sampleValidPrecommit)
	opts := runner.PreflightOptions{
		TargetRepository:   "example-org/software-factory",
		BaseSHA:            "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		CustomAllowlist:    fixtureAllowlist,
		CheckRunnerVersion: mockVersion("prek 0.5.7"),
	}
	rep, err := runner.VerifyTargetRepoPreflightContext(context.Background(), dir, opts)
	if err == nil {
		t.Fatal("expected error due to ConfigSHA256 mismatch")
	}
	if !strings.Contains(err.Error(), "does not match policy") {
		t.Fatalf("expected hash mismatch error, got %v", err)
	}
	if rep.Passed {
		t.Fatal("expected report to not pass on config hash mismatch")
	}
}

func TestVerifyTargetRepoPreflightContext_AllowlistedPasses(t *testing.T) {
	dir := setupRepo(t, fixtureTargetConfig)
	opts := runner.PreflightOptions{
		TargetRepository:   "example-partner/demo-platform",
		BaseSHA:            "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		CustomAllowlist:    fixtureAllowlist,
		CheckRunnerVersion: mockVersion("prek 0.5.7"),
	}
	rep, err := runner.VerifyTargetRepoPreflightContext(context.Background(), dir, opts)
	if err != nil || !rep.Passed {
		t.Fatalf("expected pass, got err=%v rep=%+v", err, rep)
	}
}

func TestVerifyTargetRepoPreflightContext_UnallowlistedFailsClosed(t *testing.T) {
	dir := setupRepo(t, sampleValidPrecommit)
	opts := runner.PreflightOptions{
		TargetRepository:   "untrusted/repo",
		BaseSHA:            "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		CustomAllowlist:    fixtureAllowlist,
		CheckRunnerVersion: mockVersion("prek 0.5.7"),
	}
	rep, err := runner.VerifyTargetRepoPreflightContext(context.Background(), dir, opts)
	if err == nil {
		t.Fatal("expected preflight to fail closed on unallowlisted repo")
	}
	if rep.Status != runner.StatusBlockedMissingTableStakes {
		t.Fatalf("expected BLOCKED_MISSING_TABLE_STAKES, got %s", rep.Status)
	}
}

func TestVerifyTargetRepoPreflightContext_CommitMismatchFailsClosed(t *testing.T) {
	dir := setupRepo(t, sampleValidPrecommit)
	opts := runner.PreflightOptions{
		TargetRepository:   "example-partner/demo-platform",
		BaseSHA:            "4444444444444444444444444444444444444444",
		CustomAllowlist:    fixtureAllowlist,
		CheckRunnerVersion: mockVersion("prek 0.5.7"),
	}
	rep, err := runner.VerifyTargetRepoPreflightContext(context.Background(), dir, opts)
	if err == nil {
		t.Fatal("expected preflight to fail closed on commit mismatch")
	}
	if rep.Status != runner.StatusBlockedMissingTableStakes {
		t.Fatalf("expected BLOCKED_MISSING_TABLE_STAKES, got %s", rep.Status)
	}
}

func TestExecuteDeclaredGates_Success(t *testing.T) {
	dir := setupRepo(t, sampleValidPrecommit)
	mockGates := []runner.GateDefinition{
		{Gate: runner.GateFormatting, Description: "fmt", Command: "echo 'formatting passed'"},
		{Gate: runner.GateLinter, Description: "lint", Command: "echo 'linter passed'"},
		{Gate: runner.GateTestRunner, Description: "test", Command: "echo 'tests passed'"},
		{Gate: runner.GateComplexityGate, Description: "complexity", Command: "echo 'complexity passed'"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	commitSHA := "1111111111111111111111111111111111111111"
	parentSHA := "1111111111111111111111111111111111111111"
	treeSHA := "2222222222222222222222222222222222222222"

	rep, err := runner.ExecuteDeclaredGates(ctx, dir, mockGates, "/usr/local/bin/prek", commitSHA, parentSHA, treeSHA, "b1", "d1")
	if err != nil || !rep.Passed || len(rep.Results) != 4 || rep.ArtifactDigest == "" {
		t.Fatalf("expected declared gates to pass, got rep=%+v err=%v", rep, err)
	}
	if rep.CommitSha != commitSHA || rep.ParentSha != parentSHA || rep.TreeSha != treeSHA || rep.BaseSha != "b1" || rep.DefinitionDigest != "d1" {
		t.Fatalf("expected SHAs and definition digest bound to report, got %+v", rep)
	}
	for _, r := range rep.Results {
		if !r.Passed || r.ExitCode != 0 {
			t.Errorf("gate %s failed: %+v", r.Gate, r)
		}
	}
}

func TestExecuteDeclaredGates_CommandFailure(t *testing.T) {
	dir := setupRepo(t, sampleValidPrecommit)
	failingGates := []runner.GateDefinition{
		{Gate: runner.GateTestRunner, Description: "failing", Command: "exit 42"},
	}
	failRep, err := runner.ExecuteDeclaredGates(context.Background(), dir, failingGates, "", "c1", "p1", "t1", "b1", "d1")
	if err != nil {
		t.Fatalf("unexpected err from ExecuteDeclaredGates: %v", err)
	}
	if failRep.Passed || len(failRep.Results) != 1 || failRep.Results[0].ExitCode != 42 {
		t.Fatalf("expected exit code 42, got %+v", failRep.Results)
	}
}

func TestExecuteDeclaredGates_CapsOversizedOutput(t *testing.T) {
	// SF-JOB14-06: Cap captured stdout/stderr to prevent manifest bloat.
	dir := setupRepo(t, sampleValidPrecommit)
	gates := []runner.GateDefinition{
		{Gate: runner.GateTestRunner, Description: "big-output", Command: "python3 -c 'print(\"A\" * 100000)' || perl -e 'print \"A\" x 100000'"},
	}
	rep, err := runner.ExecuteDeclaredGates(context.Background(), dir, gates, "", "c1", "p1", "t1", "b1", "d1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rep.Results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(rep.Results))
	}
	out := rep.Results[0].Stdout
	if len(out) > 65536 {
		t.Fatalf("expected stdout to be capped, got %d bytes", len(out))
	}
	if !strings.Contains(out, "truncated") {
		t.Fatalf("expected truncation marker in stdout, got %q", out)
	}
}

func TestBlockerReportFormatting(t *testing.T) {
	rep := &runner.PreflightBlockerReport{
		Status:            runner.StatusBlockedMissingTableStakes,
		Passed:            false,
		MissingGates:      []string{runner.GatePrekConfig, runner.GateRunnerRunnable},
		RemediationAction: "Add .pre-commit-config.yaml",
	}

	msg := rep.Error()
	if !strings.Contains(msg, "BLOCKED_MISSING_TABLE_STAKES") {
		t.Errorf("Error() string does not contain status: %s", msg)
	}

	var nilReport *runner.PreflightBlockerReport
	if nilReport.Error() != "" {
		t.Errorf("expected empty string from nil report Error(), got %q", nilReport.Error())
	}

	passedReport := &runner.PreflightBlockerReport{Passed: true}
	if passedReport.Error() != "" {
		t.Errorf("expected empty string from passed report Error(), got %q", passedReport.Error())
	}
}

func hasPrefixEntry(env []string, prefix string) bool {
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

func assertStandardScrubbedEnv(t *testing.T, env []string) {
	t.Helper()
	for _, prefix := range []string{"PATH=", "HOME=", "LC_ALL=C", "TMPDIR=/custom/tmp"} {
		if !hasPrefixEntry(env, prefix) {
			t.Errorf("missing standard scrubbed environment prefix %q in %v", prefix, env)
		}
	}
}

func assertNoForbiddenEnv(t *testing.T, env []string) {
	t.Helper()
	for _, e := range env {
		if strings.HasPrefix(e, "GIT_AUTHOR_") || strings.HasPrefix(e, "GITHUB_") || strings.HasPrefix(e, "FACTORY_") {
			t.Errorf("env carries forbidden variable: %s", e)
		}
	}
}

func TestScrubbedToolEnv(t *testing.T) {
	t.Setenv("TMPDIR", "/custom/tmp")
	env := runner.ScrubbedToolEnv()
	assertStandardScrubbedEnv(t, env)
	assertNoForbiddenEnv(t, env)
}

type vacuousTestCase struct {
	name       string
	file       string
	content    string
	isSymlink  bool
	wantErrMsg string
}

func setupVacuousCase(t *testing.T, tc vacuousTestCase) string {
	t.Helper()
	dir := t.TempDir()
	if tc.isSymlink {
		outside := filepath.Join(t.TempDir(), "target.yaml")
		_ = os.WriteFile(outside, []byte("repos:\n  - repo: local\n    hooks:\n      - id: fast-presubmit\n"), 0o644)
		_ = os.Symlink(outside, filepath.Join(dir, tc.file))
		return dir
	}
	_ = os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.content), 0o644)
	return dir
}

func TestVacuousConfigRejection(t *testing.T) {
	cases := []vacuousTestCase{
		{name: "empty pre-commit config", file: ".pre-commit-config.yaml", content: "", wantErrMsg: "empty"},
		{name: "pre-commit config with no hooks", file: ".pre-commit-config.yaml", content: "repos:\n  - repo: https://github.com/foo/bar\n    hooks: []\n", wantErrMsg: "no hooks"},
		{name: "empty prek toml", file: "prek.toml", content: "", wantErrMsg: "empty"},
		{name: "prek toml with no hooks", file: "prek.toml", content: "[repos]\nfoo = \"bar\"\n", wantErrMsg: "no hooks"},
		{name: "symlink config pointing outside", file: ".pre-commit-config.yaml", isSymlink: true, wantErrMsg: "not regular"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupVacuousCase(t, tc)
			opts := runner.PreflightOptions{
				CheckRunnerVersion: mockVersion("prek 0.5.7"),
			}
			rep, err := runner.VerifyTargetRepoPreflightContext(context.Background(), dir, opts)
			if err == nil && rep.Passed {
				t.Fatalf("expected preflight to fail on %s, got passed", tc.name)
			}
		})
	}
}

func TestDirectoryDigest_FramedCollisionFree(t *testing.T) {
	// SF-JOB14-06: Prove framed directory digest prevents collision {a: "bc"} vs {ab: "c"}.
	dir1 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir1, "a"), []byte("bc"), 0o644); err != nil {
		t.Fatal(err)
	}

	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, "ab"), []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}

	gates := []runner.GateDefinition{
		{Gate: runner.GateFormatting, Command: "echo ok"},
	}

	rep1, err := runner.ExecuteDeclaredGates(context.Background(), dir1, gates, "", "c1", "p1", "t1", "b1", "d1")
	if err != nil {
		t.Fatal(err)
	}
	rep2, err := runner.ExecuteDeclaredGates(context.Background(), dir2, gates, "", "c1", "p1", "t1", "b1", "d1")
	if err != nil {
		t.Fatal(err)
	}

	if rep1.ArtifactDigest == rep2.ArtifactDigest {
		t.Fatalf("expected collision-free digests, but got identical digest %q", rep1.ArtifactDigest)
	}
	if len(rep1.ArtifactDigest) != 64 {
		t.Fatalf("expected 64-char sha256 hex digest, got %q", rep1.ArtifactDigest)
	}
}

func TestDirectoryDigest_UnreadableFileFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping unreadable file test as root")
	}
	dir := t.TempDir()
	secret := filepath.Join(dir, "unreadable.txt")
	if err := os.WriteFile(secret, []byte("hidden"), 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(secret, 0o644)

	gates := []runner.GateDefinition{
		{Gate: runner.GateFormatting, Command: "echo ok"},
	}
	rep, err := runner.ExecuteDeclaredGates(context.Background(), dir, gates, "", "c1", "p1", "t1", "b1", "d1")
	if err == nil {
		t.Fatal("expected ExecuteDeclaredGates to fail closed on unreadable file")
	}
	if rep != nil && rep.Passed {
		t.Fatal("expected report.Passed to be false on digest failure")
	}
}

func TestIsHex40AndIsValidRepoFormat(t *testing.T) {
	if !runner.IsHex40("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb") {
		t.Fatal("expected valid hex40")
	}
	if runner.IsHex40("BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB") {
		t.Fatal("expected uppercase hex40 to be rejected")
	}
	if runner.IsHex40("short") || runner.IsHex40("") {
		t.Fatal("expected short/empty to be rejected")
	}

	if !runner.IsValidRepoFormat("example-org/software-factory") {
		t.Fatal("expected valid repo format")
	}
	if runner.IsValidRepoFormat("invalid-no-slash") || runner.IsValidRepoFormat("a/b/c") || runner.IsValidRepoFormat("") {
		t.Fatal("expected invalid repo format to be rejected")
	}
}

func TestVerifyTargetRepoPreflight_EmptyTargetRepo(t *testing.T) {
	opts := runner.PreflightOptions{
		TargetRepository: "",
		BaseSHA:          "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	rep, err := runner.VerifyTargetRepoPreflightContext(context.Background(), t.TempDir(), opts)
	if err == nil {
		t.Fatal("expected empty target repository to be refused")
	}
	if rep == nil || rep.Status != runner.StatusBlockedMissingTableStakes {
		t.Fatalf("expected StatusBlockedMissingTableStakes, got %+v", rep)
	}
}

func contains(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}

func TestIsProtectedToolchainPath(t *testing.T) {
	protected := []string{
		"tools/bazel",
		"tools/bazel/wrapper.sh",
		".bazelrc",
		".bazelrc.local",
		".bazelversion",
		".bazeliskrc",
		".bazelignore",
		"WORKSPACE",
		"WORKSPACE.bazel",
		"REPO.bazel",
		"MODULE.bazel",
		"MODULE.bazel.lock",
		"multitool.lock.json",
		".pre-commit-config.yaml",
		".pre-commit-config.yml",
		"prek.toml",
		".gitleaks.toml",
		"_typos.toml",
		"buf.yaml",
		"api-linter.yaml",
		"go.mod",
		"go.sum",
		".github/workflows/ci.yml",
		".github/dependabot.yml",
		"tools/hooks/run.sh",
		"tools/quality/check.sh",
		"scripts/deploy.sh",
		"ci/check.sh",
	}
	for _, p := range protected {
		if !runner.IsProtectedToolchainPath(p) {
			t.Errorf("expected %q to be protected", p)
		}
	}

	unprotected := []string{
		"cmd/main.go",
		"internal/pkg/foo.go",
		"README.md",
		"docs/spec.md",
		".",
		"/",
	}
	for _, u := range unprotected {
		if runner.IsProtectedToolchainPath(u) {
			t.Errorf("expected %q to be unprotected", u)
		}
	}
}

func TestParseHookIDFromCommand(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
	}{
		{"prek run --all-files go-format", "go-format"},
		{"prek run --all-files shell-lint", "shell-lint"},
		{"prek run --all-files affected-tests --hook-stage pre-push", "affected-tests"},
		{"prek run --hook-stage pre-push changed-code-check", "changed-code-check"},
		{"prek run", ""},
	}
	for _, c := range cases {
		got := runner.ParseHookIDFromCommand(c.cmd)
		if got != c.want {
			t.Errorf("cmd %q: got %q, want %q", c.cmd, got, c.want)
		}
	}
}

type fakeTargetEvidence struct {
	isAncestor bool
	configHash string
}

func (f fakeTargetEvidence) CheckAncestry(_ context.Context, _, _, _ string) (bool, error) {
	return f.isAncestor, nil
}

func (f fakeTargetEvidence) GetConfigHash(_ context.Context, _, _ string) (string, error) {
	return f.configHash, nil
}

func TestAdmitTargetRepo_FullPolicyEnforcement(t *testing.T) {
	pin := "1111111111111111111111111111111111111111"
	descendant := "2222222222222222222222222222222222222222"
	cfgSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	allowlist := map[string]runner.TargetRepoPolicy{
		"owner/descendant-allowed": {
			Repository:      "owner/descendant-allowed",
			PinnedCommit:    pin,
			ConfigSHA256:    cfgSHA,
			AllowDescendant: true,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
		"owner/exact-only": {
			Repository:      "owner/exact-only",
			PinnedCommit:    pin,
			ConfigSHA256:    cfgSHA,
			AllowDescendant: false,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}

	// 1. Exact pin matches without evidence
	if _, err := runner.AdmitTargetRepo("owner/descendant-allowed", pin, allowlist); err != nil {
		t.Fatalf("expected exact pin to pass, got: %v", err)
	}

	// 2. Exact-only repo rejects descendant
	if _, err := runner.AdmitTargetRepo("owner/exact-only", descendant, allowlist); err == nil {
		t.Fatal("expected exact-only repo to reject descendant commit")
	}

	// 3. Descendant without evidence fails
	if _, err := runner.AdmitTargetRepo("owner/descendant-allowed", descendant, allowlist); err == nil || !strings.Contains(err.Error(), "evidence required") {
		t.Fatalf("expected evidence required error, got: %v", err)
	}

	// 4. Descendant with orphan history (not ancestor) fails with orphan-history
	orphanEv := fakeTargetEvidence{isAncestor: false, configHash: cfgSHA}
	if _, err := runner.AdmitTargetRepo("owner/descendant-allowed", descendant, allowlist, orphanEv); err == nil || !strings.Contains(err.Error(), "orphan-history") {
		t.Fatalf("expected orphan-history error, got: %v", err)
	}

	// 5. Descendant with changed config fails with changed-config
	changedCfgEv := fakeTargetEvidence{isAncestor: true, configHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	if _, err := runner.AdmitTargetRepo("owner/descendant-allowed", descendant, allowlist, changedCfgEv); err == nil || !strings.Contains(err.Error(), "changed-config") {
		t.Fatalf("expected changed-config error, got: %v", err)
	}

	// 6. Descendant with valid ancestry and matching config passes
	validEv := fakeTargetEvidence{isAncestor: true, configHash: cfgSHA}
	pol, err := runner.AdmitTargetRepo("owner/descendant-allowed", descendant, allowlist, validEv)
	if err != nil {
		t.Fatalf("expected valid descendant to pass, got: %v", err)
	}
	if pol.Repository != "owner/descendant-allowed" {
		t.Fatalf("unexpected policy: %+v", pol)
	}
}

func TestVerifyTargetRepoPreflight_NilAllowlistRefused(t *testing.T) {
	opts := runner.PreflightOptions{
		TargetRepository: "test-org/test-repo",
		BaseSHA:          "1111111111111111111111111111111111111111",
		CustomAllowlist:  nil,
	}
	_, err := runner.VerifyTargetRepoPreflightContext(context.Background(), t.TempDir(), opts)
	if err == nil || !strings.Contains(err.Error(), "nil or empty") {
		t.Fatalf("expected nil/empty allowlist error, got %v", err)
	}
}

func TestLoadTargetAllowlist(t *testing.T) {
	policy := fixtureAllowlist["example-org/e2e-target"]
	data, err := json.Marshal(map[string][]runner.TargetRepoPolicy{"targets": {policy}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "target-policies.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	policies, err := runner.LoadTargetAllowlist(path)

	if err != nil || len(policies) != 1 {
		t.Fatalf("policies=%v error=%v", policies, err)
	}
	if _, err := runner.AdmitTargetRepo(policy.Repository, policy.PinnedCommit, policies); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.LoadTargetAllowlist(""); err == nil {
		t.Fatal("missing policy path was accepted")
	}
}

func TestTargetPolicyFilesRejectInvalidContent(t *testing.T) {
	policy, err := json.Marshal(fixtureAllowlist["example-org/e2e-target"])
	if err != nil {
		t.Fatal(err)
	}
	valid := string(policy)
	cases := map[string]string{
		"empty list":           `{"targets":[]}`,
		"duplicate repository": `{"targets":[` + valid + "," + valid + `]}`,
		"trailing value":       `{"targets":[` + valid + `]}{}`,
		"unknown field":        `{"targets":[` + valid + `],"typo":true}`,
		"invalid digest":       `{"targets":[` + strings.Replace(valid, `"config_sha256":"`, `"config_sha256":"g`, 1) + `]}`,
		"duplicate gate":       `{"targets":[` + strings.Replace(valid, `"linter"`, `"formatting"`, 1) + `]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "target-policies.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			if policies, err := runner.LoadTargetAllowlist(path); err == nil || policies != nil {
				t.Fatalf("invalid file produced policies=%v error=%v", policies, err)
			}
		})
	}
}
