// Package runner implements target repository admission, table-stakes preflight checks,
// and containerized declared gate execution for the single-worker Cloud Batch pilot.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
)

var (
	hex40Pattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	repoPattern  = regexp.MustCompile(`^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$`)
)

// GateDefinition defines a mandatory or optional verification gate.
type GateDefinition struct {
	Gate        string `json:"gate"`
	Description string `json:"description"`
	Command     string `json:"command"`
}

// TargetRepoPolicy represents the factory-owned configuration for an admitted target repository.
type TargetRepoPolicy struct {
	Repository      string           `json:"repository"`
	PinnedCommit    string           `json:"pinned_commit"`
	ConfigSHA256    string           `json:"config_sha256,omitempty"`
	DeclaredGates   []GateDefinition `json:"declared_gates"`
	AllowDescendant bool             `json:"allow_descendant,omitempty"`
}

// LoadTargetAllowlist reads the operator-supplied policy file. Every target
// is validated before any allowlist is returned.
func LoadTargetAllowlist(path string) (map[string]TargetRepoPolicy, error) {
	if path == "" {
		return nil, errors.New("target allowlist path is required")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("target allowlist: %w", err)
	}
	defer file.Close()
	var config struct {
		Targets []TargetRepoPolicy `json:"targets"`
	}
	if err := decodePolicyJSON(file, &config); err != nil {
		return nil, fmt.Errorf("target allowlist: %w", err)
	}
	if len(config.Targets) == 0 {
		return nil, errors.New("target allowlist is empty")
	}
	return indexTargetPolicies(config.Targets)
}

func indexTargetPolicies(targets []TargetRepoPolicy) (map[string]TargetRepoPolicy, error) {
	allowlist := make(map[string]TargetRepoPolicy, len(targets))
	for _, policy := range targets {
		if _, exists := allowlist[policy.Repository]; exists {
			return nil, fmt.Errorf("target allowlist: duplicate repository %q", policy.Repository)
		}
		if err := validateTargetPolicy(policy); err != nil {
			return nil, fmt.Errorf("target allowlist: %w", err)
		}
		allowlist[policy.Repository] = policy
	}
	return allowlist, nil
}

// ParseTargetPolicy reads the selected policy supplied to a worker by its
// trusted executor. JobRequest still identifies the repository and base commit.
func ParseTargetPolicy(raw string) (TargetRepoPolicy, error) {
	var policy TargetRepoPolicy
	if err := decodePolicyJSON(strings.NewReader(raw), &policy); err != nil {
		return TargetRepoPolicy{}, err
	}
	if err := validateTargetPolicy(policy); err != nil {
		return TargetRepoPolicy{}, err
	}
	return policy, nil
}

func decodePolicyJSON(r io.Reader, dst any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("expected exactly one JSON value")
	}
	return nil
}

func validateTargetPolicy(policy TargetRepoPolicy) error {
	if err := validateAdmissionRepoAndSHA(policy.Repository, policy.PinnedCommit); err != nil {
		return err
	}
	switch {
	case len(policy.DeclaredGates) == 0:
		return fmt.Errorf("target repository %q has empty declared gates list", policy.Repository)
	case !hex64Pattern.MatchString(policy.ConfigSHA256):
		return fmt.Errorf("target repository %q ConfigSHA256 must be a 64-character lowercase hex string", policy.Repository)
	}
	if err := ValidateGateClassMapping(policy.DeclaredGates); err != nil {
		return fmt.Errorf("target repository %q gate mapping invalid: %w", policy.Repository, err)
	}
	return validateGateDefinitions(policy.DeclaredGates)
}

func validateGateDefinitions(gates []GateDefinition) error {
	seen := make(map[string]bool, len(gates))
	for _, gate := range gates {
		if strings.TrimSpace(gate.Gate) == "" || strings.TrimSpace(gate.Command) == "" {
			return errors.New("each declared gate requires a name and command")
		}
		if seen[gate.Gate] {
			return fmt.Errorf("duplicate declared gate %q", gate.Gate)
		}
		seen[gate.Gate] = true
	}
	return nil
}

// IsHex40 reports whether s is a lowercase 40-character hex string.
func IsHex40(s string) bool {
	return hex40Pattern.MatchString(s)
}

// IsValidRepoFormat reports whether s is a valid repository string (owner/repo).
func IsValidRepoFormat(s string) bool {
	return repoPattern.MatchString(s)
}

func validateAdmissionRepoAndSHA(repo, sha string) error {
	if repo == "" || !IsValidRepoFormat(repo) {
		return fmt.Errorf("target repository %q is invalid", repo)
	}
	if sha == "" || !hex40Pattern.MatchString(sha) {
		return fmt.Errorf("commit SHA %q must be a 40-character lowercase hex string", sha)
	}
	return nil
}

var gateKnownHookIDs = map[string][]string{
	GateComplexityGate: {"complexity", "gocognit"},
	GateFormatting:     {"go-format", "fast-presubmit", "shfmt", "buildifier", "format"},
	GateLinter:         {"shell-lint", "changed-code-check", "check", "lint"},
	GateTestRunner:     {"affected-tests", "bazel-test", "test"},
	GateSuppressions:   {"suppressions", "suppression"},
	GateCommitIdentity: {"pushed-commit-identity", "commit-identity", "identity"},
}

func parseHookIDFromCommand(cmd string) string {
	fields := strings.Fields(cmd)
	skipNext := false
	for _, f := range fields {
		if skipNext {
			skipNext = false
			continue
		}
		if f == "--hook-stage" {
			skipNext = true
			continue
		}
		if strings.HasPrefix(f, "-") || f == "prek" || f == "run" {
			continue
		}
		return f
	}
	return ""
}

// ParseHookIDFromCommand extracts the hook ID token from a gate command.
func ParseHookIDFromCommand(cmd string) string {
	return parseHookIDFromCommand(cmd)
}

func validateSingleGateMapping(g GateDefinition) error {
	known, ok := gateKnownHookIDs[g.Gate]
	if !ok {
		return nil
	}
	hookID := parseHookIDFromCommand(g.Command)
	cmdLower := strings.ToLower(g.Command)
	for _, kw := range known {
		if hookID == kw || strings.Contains(cmdLower, kw) {
			return nil
		}
	}
	return fmt.Errorf("gate %q with command %q does not match required hook IDs %v", g.Gate, g.Command, known)
}

// ValidateGateClassMapping verifies that each gate definition maps to a legitimate
// check of its declared class (e.g., complexity_gate is not credited by suppressions
// or merge-conflict checks).
func ValidateGateClassMapping(gates []GateDefinition) error {
	for _, g := range gates {
		if err := validateSingleGateMapping(g); err != nil {
			return err
		}
	}
	return nil
}

// TargetRepoEvidence provides ancestry and configuration evidence for admitting a descendant commit.
type TargetRepoEvidence interface {
	// CheckAncestry reports whether descendant descends from ancestor in repo.
	CheckAncestry(ctx context.Context, repo, ancestor, descendant string) (bool, error)
	// GetConfigHash returns the sha256 hash of the gate configuration in repo at commit.
	GetConfigHash(ctx context.Context, repo, commit string) (string, error)
}

func verifyDescendantAdmission(repo, sha string, policy TargetRepoPolicy, evidence []TargetRepoEvidence) error {
	if !policy.AllowDescendant {
		return fmt.Errorf("checkout commit %q does not match factory-pinned commit %q for %s", sha, policy.PinnedCommit, repo)
	}
	var ev TargetRepoEvidence
	if len(evidence) > 0 {
		ev = evidence[0]
	}
	if ev == nil {
		return fmt.Errorf("ancestry and configuration evidence required for descendant commit %q of %s", sha, repo)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ancestorOK, err := ev.CheckAncestry(ctx, repo, policy.PinnedCommit, sha)
	if err != nil || !ancestorOK {
		return fmt.Errorf("orphan-history: parent-not-descended-from-pin: commit %q is not descended from pinned commit %q for %s", sha, policy.PinnedCommit, repo)
	}
	gotHash, err := ev.GetConfigHash(ctx, repo, sha)
	if err != nil {
		return fmt.Errorf("config evidence missing for commit %q of %s: %w", sha, repo, err)
	}
	if gotHash != policy.ConfigSHA256 {
		return fmt.Errorf("changed-config: hash mismatch: config sha256 %q does not match policy %q for %s", gotHash, policy.ConfigSHA256, repo)
	}
	return nil
}

// AdmitTargetRepo validates admission of a repository and commit against the target policy allowlist.
// It is the single admission choke point called by controller and intake before Batch job creation.
// AdmitTargetRepo is the sole admission API for target repositories and commits.
// When sha differs from the pinned commit, required ancestry and configuration evidence must be provided.
func AdmitTargetRepo(repo, sha string, allowlist map[string]TargetRepoPolicy, evidence ...TargetRepoEvidence) (TargetRepoPolicy, error) {
	policy, err := checkTargetAdmission(repo, sha, allowlist)
	if err != nil {
		return TargetRepoPolicy{}, err
	}
	if sha != policy.PinnedCommit {
		if err := verifyDescendantAdmission(repo, sha, policy, evidence); err != nil {
			return TargetRepoPolicy{}, err
		}
	}
	return policy, nil
}

// checkTargetAdmission verifies that the repository and commit are allowlisted.
// Fails closed if repository or sha is empty, malformed, unallowlisted, or mismatched.
// Requires a non-nil, non-empty allowlist (no default substitution).
func checkTargetAdmission(repo, sha string, allowlist map[string]TargetRepoPolicy) (TargetRepoPolicy, error) {
	if err := validateAdmissionRepoAndSHA(repo, sha); err != nil {
		return TargetRepoPolicy{}, err
	}
	if len(allowlist) == 0 {
		return TargetRepoPolicy{}, fmt.Errorf("target allowlist is nil or empty")
	}
	policy, ok := allowlist[repo]
	if !ok {
		return TargetRepoPolicy{}, fmt.Errorf("target repository %q is not in the factory-owned allowlist", repo)
	}
	if sha != policy.PinnedCommit {
		if !policy.AllowDescendant {
			return TargetRepoPolicy{}, fmt.Errorf("checkout commit %q does not match factory-pinned commit %q for %s", sha, policy.PinnedCommit, repo)
		}
	}
	if policy.Repository != repo {
		return TargetRepoPolicy{}, fmt.Errorf("target repository %q has mismatched policy for %q", repo, policy.Repository)
	}
	if err := validateTargetPolicy(policy); err != nil {
		return TargetRepoPolicy{}, err
	}
	return policy, nil
}
