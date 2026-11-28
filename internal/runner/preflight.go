package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
	"gopkg.in/yaml.v3"
)

// PreflightStatus defines the outcome state of table-stakes preflight verification.
type PreflightStatus string

const (
	StatusPass                      PreflightStatus = "PASS"
	StatusBlockedMissingTableStakes PreflightStatus = "BLOCKED_MISSING_TABLE_STAKES"
)

// Standard gate identifier constants.
const (
	GatePrekConfig     = "prek_config"
	GateRunnerRunnable = "hook_runner_runnable"
	GateFormatting     = "formatting"
	GateLinter         = "linter"
	GateTestRunner     = "test_runner"
	GateComplexityGate = "complexity_gate"
	GateSuppressions   = "suppressions"
	GateCommitIdentity = "commit_identity"
)

// PreflightBlockerReport represents the structured report emitted by preflight verification.
type PreflightBlockerReport struct {
	Status            PreflightStatus `json:"status"`
	Passed            bool            `json:"passed"`
	MissingGates      []string        `json:"missing_gates,omitempty"`
	DetectedGates     []string        `json:"detected_gates,omitempty"`
	RunnerVersion     string          `json:"runner_version,omitempty"`
	RemediationAction string          `json:"remediation_action,omitempty"`
	Details           string          `json:"details,omitempty"`
}

func (r *PreflightBlockerReport) Error() string {
	if r == nil || r.Passed {
		return ""
	}
	return fmt.Sprintf("preflight blocked: status=%s, missing=%v, action=%s", r.Status, r.MissingGates, r.RemediationAction)
}

// PreflightOptions parameterizes repository table-stakes preflight verification.
type PreflightOptions struct {
	TargetRepository   string                           `json:"target_repository,omitempty"`
	BaseSHA            string                           `json:"base_sha,omitempty"`
	HookRunnerCmd      string                           `json:"hook_runner_cmd,omitempty"`
	TrustedRunnerPath  string                           `json:"trusted_runner_path,omitempty"`
	CustomAllowlist    map[string]TargetRepoPolicy      `json:"-"`
	TargetEvidence     TargetRepoEvidence               `json:"-"`
	CheckRunnerVersion func(cmd string) (string, error) `json:"-"`
}

type tableStakesInventory struct {
	hasPrekConfig  bool
	runnerRunnable bool
	runnerVersion  string
	detected       []string
}

// ScrubbedToolEnv returns a sanitized execution environment that strips all
// credentials, tokens, FACTORY_*, GIT_AUTHOR_*, and GITHUB_* variables, and
// enforces BAZELISK_SKIP_WRAPPER=1 to prevent workspace wrapper execution.
func ScrubbedToolEnv() []string {
	pathVal := credentials.Getenv(credentials.KeyPath)
	homeVal := credentials.Getenv(credentials.KeyHome)
	if homeVal == "" {
		homeVal = "/tmp"
	}
	env := []string{
		"PATH=" + pathVal,
		"HOME=" + homeVal,
		"LC_ALL=C",
		"GIT_TERMINAL_PROMPT=0",
		"BAZELISK_SKIP_WRAPPER=1",
	}
	if tmp := credentials.Getenv(credentials.KeyTmpdir); tmp != "" {
		env = append(env, "TMPDIR="+tmp)
	}
	return env
}

func verifyAdmissionAndConfigHash(opts PreflightOptions, repoDir, runnerVersion string) (*PreflightBlockerReport, error) {
	if opts.TargetRepository == "" {
		report := &PreflightBlockerReport{
			Status:            StatusBlockedMissingTableStakes,
			Passed:            false,
			MissingGates:      []string{GatePrekConfig, GateRunnerRunnable},
			RunnerVersion:     runnerVersion,
			RemediationAction: "Target repository must not be empty",
			Details:           "empty target repository",
		}
		return report, fmt.Errorf("target repository admission refused: empty target repository")
	}
	allowlist := opts.CustomAllowlist
	policy, err := AdmitTargetRepo(opts.TargetRepository, opts.BaseSHA, allowlist, opts.TargetEvidence)
	if err != nil {
		report := &PreflightBlockerReport{
			Status:            StatusBlockedMissingTableStakes,
			Passed:            false,
			MissingGates:      []string{GatePrekConfig, GateRunnerRunnable},
			RunnerVersion:     runnerVersion,
			RemediationAction: "Target repository or commit is not allowlisted in factory configuration: " + err.Error(),
			Details:           err.Error(),
		}
		return report, fmt.Errorf("target repository admission refused: %w", err)
	}
	if policy.ConfigSHA256 != "" {
		if err := VerifyConfigHash(repoDir, policy.ConfigSHA256); err != nil {
			report := &PreflightBlockerReport{
				Status:            StatusBlockedMissingTableStakes,
				Passed:            false,
				MissingGates:      []string{GatePrekConfig},
				RunnerVersion:     runnerVersion,
				RemediationAction: ".pre-commit-config.yaml hash mismatch: " + err.Error(),
				Details:           err.Error(),
			}
			return report, fmt.Errorf("preflight config hash verification failed: %w", err)
		}
	}
	return nil, nil
}

// VerifyTargetRepoPreflightContext verifies table stakes and hook runner on a target repository checkout with context.
func VerifyTargetRepoPreflightContext(ctx context.Context, repoDir string, opts PreflightOptions) (*PreflightBlockerReport, error) {
	info, err := os.Stat(repoDir)
	if err != nil {
		return nil, fmt.Errorf("target repository directory inaccessible: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("target repository path is not a directory: %s", repoDir)
	}

	inv := collectInventory(ctx, repoDir, opts)

	if rep, err := verifyAdmissionAndConfigHash(opts, repoDir, inv.runnerVersion); err != nil {
		return rep, err
	}

	missing := findMissingGates(&inv)
	if len(missing) > 0 {
		report := &PreflightBlockerReport{
			Status:            StatusBlockedMissingTableStakes,
			Passed:            false,
			MissingGates:      missing,
			DetectedGates:     inv.detected,
			RunnerVersion:     inv.runnerVersion,
			RemediationAction: buildRemediationAction(missing),
			Details:           fmt.Sprintf("missing table-stakes preflight checks: %v", missing),
		}
		return report, fmt.Errorf("table-stakes preflight blocked: missing %v", missing)
	}

	return &PreflightBlockerReport{
		Status:        StatusPass,
		Passed:        true,
		DetectedGates: inv.detected,
		RunnerVersion: inv.runnerVersion,
	}, nil
}

func validateCandidateConfigFile(path, name string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("gate config %s is a symlink; symlinked gate configs are forbidden", name)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("gate config %s is not a regular file", name)
	}
	return nil
}

func findSingleGateConfigFile(repoDir string) (string, error) {
	candidates := []string{".pre-commit-config.yaml", ".pre-commit-config.yml", "prek.toml"}
	var foundPath string
	for _, name := range candidates {
		p := filepath.Join(repoDir, name)
		if err := validateCandidateConfigFile(p, name); err == nil {
			if foundPath != "" {
				return "", fmt.Errorf("multiple gate config files found: %s and %s", filepath.Base(foundPath), name)
			}
			foundPath = p
		} else if !os.IsNotExist(err) && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	if foundPath == "" {
		return "", fmt.Errorf("read gate config: no config found (.pre-commit-config.yaml or prek.toml)")
	}
	return foundPath, nil
}

// VerifyConfigHash verifies that the pre-commit configuration in repoDir matches wantSHA256.
func VerifyConfigHash(repoDir, wantSHA256 string) error {
	foundPath, err := findSingleGateConfigFile(repoDir)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(foundPath)
	if err != nil {
		return fmt.Errorf("read gate config: %w", err)
	}
	h := sha256.Sum256(data)
	got := hex.EncodeToString(h[:])
	if got != wantSHA256 {
		return fmt.Errorf("config sha256 %q does not match policy %q", got, wantSHA256)
	}
	return nil
}

func collectInventory(_ context.Context, repoDir string, opts PreflightOptions) tableStakesInventory {
	inv := tableStakesInventory{}
	inv.hasPrekConfig = inspectPrekConfig(repoDir)
	if inv.hasPrekConfig {
		inv.detected = append(inv.detected, GatePrekConfig)
	}

	runnable, ver := isRunnerRunnable(repoDir, opts)
	inv.runnerRunnable = runnable
	inv.runnerVersion = ver
	if inv.runnerRunnable {
		inv.detected = append(inv.detected, GateRunnerRunnable)
	}

	return inv
}

func isRegularCandidate(cand string) bool {
	info, err := os.Lstat(cand)
	return err == nil && info.Mode().IsRegular()
}

func inspectCandidateFile(cand string) bool {
	if strings.HasSuffix(cand, ".toml") {
		return inspectPrekTOML(cand)
	}
	return inspectPrekYAML(cand)
}

func inspectPrekConfig(repoDir string) bool {
	candidates := []string{
		filepath.Join(repoDir, ".pre-commit-config.yaml"),
		filepath.Join(repoDir, ".pre-commit-config.yml"),
		filepath.Join(repoDir, "prek.toml"),
	}
	for _, cand := range candidates {
		if isRegularCandidate(cand) && inspectCandidateFile(cand) {
			return true
		}
	}
	return false
}

type yamlPrekConfig struct {
	Repos []yamlRepoEntry `yaml:"repos"`
}

type yamlRepoEntry struct {
	Repo  string          `yaml:"repo"`
	Hooks []yamlHookEntry `yaml:"hooks"`
}

type yamlHookEntry struct {
	ID    string `yaml:"id"`
	Entry string `yaml:"entry"`
}

func isValidHook(id, entry string) bool {
	return strings.TrimSpace(id) != "" && strings.TrimSpace(entry) != ""
}

func hasValidHook(hooks []yamlHookEntry) bool {
	for _, h := range hooks {
		if isValidHook(h.ID, h.Entry) {
			return true
		}
	}
	return false
}

func inspectPrekYAML(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var cfg yamlPrekConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return false
	}
	for _, r := range cfg.Repos {
		if hasValidHook(r.Hooks) {
			return true
		}
	}
	return false
}

type prekTOMLConfig struct {
	Repos []prekTOMLRepo `toml:"repos"`
}

type prekTOMLRepo struct {
	Repo  string         `toml:"repo"`
	Hooks []prekTOMLHook `toml:"hooks"`
}

type prekTOMLHook struct {
	ID    string `toml:"id"`
	Entry string `toml:"entry"`
}

func hasValidTOMLHook(hooks []prekTOMLHook) bool {
	for _, h := range hooks {
		if isValidHook(h.ID, h.Entry) {
			return true
		}
	}
	return false
}

func inspectPrekTOML(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var cfg prekTOMLConfig
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return false
	}
	for _, r := range cfg.Repos {
		if hasValidTOMLHook(r.Hooks) {
			return true
		}
	}
	return false
}

func resolveRunnerExecutable(opts PreflightOptions) (string, error) {
	runnerPath := opts.TrustedRunnerPath
	if runnerPath == "" {
		if opts.HookRunnerCmd != "" && filepath.IsAbs(opts.HookRunnerCmd) {
			runnerPath = opts.HookRunnerCmd
		} else {
			return "", errors.New("no absolute trusted runner path")
		}
	}
	info, err := os.Stat(runnerPath)
	if err != nil || !info.Mode().IsRegular() || (info.Mode()&0o111 == 0) {
		return "", errors.New("runner path not a regular executable file")
	}
	return runnerPath, nil
}

func isRunnerRunnable(repoDir string, opts PreflightOptions) (bool, string) {
	if opts.CheckRunnerVersion != nil {
		ver, err := opts.CheckRunnerVersion(opts.HookRunnerCmd)
		if err == nil && ver != "" {
			return true, ver
		}
		return false, ""
	}

	runnerPath, err := resolveRunnerExecutable(opts)
	if err != nil {
		return false, ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	opt := procrun.Options{
		Env: ScrubbedToolEnv(),
	}
	out, err := procrun.Output(ctx, opt, procrun.NewRunnerProgram(runnerPath), "--version")
	if err != nil {
		return false, ""
	}
	ver := strings.TrimSpace(string(out))
	if ver == "" {
		return false, ""
	}
	return true, ver
}

func findMissingGates(inv *tableStakesInventory) []string {
	var missing []string
	if !inv.hasPrekConfig {
		missing = append(missing, GatePrekConfig)
	}
	if !inv.runnerRunnable {
		missing = append(missing, GateRunnerRunnable)
	}
	return missing
}

func buildRemediationAction(missing []string) string {
	var actions []string
	for _, m := range missing {
		switch m {
		case GatePrekConfig:
			actions = append(actions, "Add valid .pre-commit-config.yaml or prek.toml with configured hooks to repository root.")
		case GateRunnerRunnable:
			actions = append(actions, "Ensure trusted hook runner binary (prek) is available and executable.")
		}
	}
	return strings.Join(actions, " ")
}

// GitRunner executes git commands in a repository.
type GitRunner interface {
	Run(ctx context.Context, args ...string) (string, error)
}

func findBaseConfigPath(ctx context.Context, g GitRunner, baseSHA string) (string, error) {
	candidates := []string{".pre-commit-config.yaml", ".pre-commit-config.yml", "prek.toml"}
	var found string
	for _, cand := range candidates {
		if _, err := g.Run(ctx, "--no-replace-objects", "cat-file", "-e", baseSHA+":"+cand); err == nil {
			if found != "" {
				return "", fmt.Errorf("multiple gate config files found at base commit %s: %s and %s", baseSHA, found, cand)
			}
			found = cand
		}
	}
	if found == "" {
		return "", fmt.Errorf("no gate config found at base commit %s", baseSHA)
	}
	return found, nil
}

var protectedBaseFiles = map[string]bool{
	".bazelrc": true, ".bazeliskrc": true, ".bazelversion": true, ".bazelignore": true,
	"WORKSPACE": true, "WORKSPACE.bazel": true, "REPO.bazel": true, "MODULE.bazel": true,
	"MODULE.bazel.lock": true, "multitool.lock.json": true, ".pre-commit-config.yaml": true,
	".pre-commit-config.yml": true, "prek.toml": true, ".gitleaks.toml": true,
	"_typos.toml": true, "buf.yaml": true, "api-linter.yaml": true, "go.mod": true, "go.sum": true,
}

var protectedPrefixes = []string{
	"tools/bazel",
	".github/workflows",
	".github",
	"tools/hooks",
	"tools/quality",
	"scripts",
	"ci",
}

func isProtectedPrefix(clean string) bool {
	for _, p := range protectedPrefixes {
		if clean == p || strings.HasPrefix(clean, p+"/") {
			return true
		}
	}
	return false
}

// IsProtectedToolchainPath reports whether file touches the protected
// toolchain-configuration or gate-definition set.
func IsProtectedToolchainPath(file string) bool {
	clean := filepath.Clean(filepath.ToSlash(file))
	if clean == "." || clean == "/" {
		return false
	}
	base := filepath.Base(clean)
	if protectedBaseFiles[base] || strings.HasPrefix(base, ".bazelrc.") {
		return true
	}
	return isProtectedPrefix(clean)
}

func extractEntryLine(line string) string {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "entry:") {
		return strings.TrimSpace(strings.TrimPrefix(trimmed, "entry:"))
	}
	if strings.HasPrefix(trimmed, "entry =") {
		return strings.TrimSpace(strings.TrimPrefix(trimmed, "entry ="))
	}
	return ""
}

func appendHookTokens(entries []string, val string) []string {
	cleanVal := strings.Trim(val, `"'`)
	for _, f := range strings.Fields(cleanVal) {
		token := strings.Trim(f, `"'`)
		if token != "" && !strings.HasPrefix(token, "-") {
			entries = append(entries, token)
		}
	}
	return entries
}

func parseHookEntries(content string) []string {
	var entries []string
	for _, line := range strings.Split(content, "\n") {
		val := extractEntryLine(line)
		if val != "" {
			entries = appendHookTokens(entries, val)
		}
	}
	return entries
}

func addKnownToolPaths(ctx context.Context, g GitRunner, baseSHA string, paths *[]string) {
	known := []string{
		"tools/bazel",
		".bazelrc",
		".bazelversion",
		".bazeliskrc",
		".bazelignore",
		"WORKSPACE",
		"WORKSPACE.bazel",
		"REPO.bazel",
		"tools/hooks",
		"tools/quality",
		"scripts",
		"ci",
		".github/workflows",
		"BUILD.bazel",
		"MODULE.bazel",
		"MODULE.bazel.lock",
		"multitool.lock.json",
		"go.mod",
		"go.sum",
		".gitleaks.toml",
		"_typos.toml",
		"buf.yaml",
		"api-linter.yaml",
	}
	for _, p := range known {
		if _, err := g.Run(ctx, "--no-replace-objects", "cat-file", "-e", baseSHA+":"+p); err == nil {
			*paths = append(*paths, p)
		}
	}
}

// DeriveGateDefinitionPaths discovers all gate definition files from the base commit.
func DeriveGateDefinitionPaths(ctx context.Context, g GitRunner, baseSHA string) ([]string, error) {
	cfg, err := findBaseConfigPath(ctx, g, baseSHA)
	if err != nil {
		return nil, err
	}
	paths := []string{cfg}

	content, err := g.Run(ctx, "--no-replace-objects", "show", baseSHA+":"+cfg)
	if err == nil {
		for _, entry := range parseHookEntries(content) {
			if _, catErr := g.Run(ctx, "--no-replace-objects", "cat-file", "-e", baseSHA+":"+entry); catErr == nil {
				paths = append(paths, entry)
			}
		}
	}

	addKnownToolPaths(ctx, g, baseSHA, &paths)

	seen := make(map[string]bool)
	var deduped []string
	for _, p := range paths {
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			deduped = append(deduped, clean)
		}
	}
	sort.Strings(deduped)
	return deduped, nil
}
