package github

import (
	"context"
	"fmt"
)

// Method names FakeReader.Errors is keyed by.
const (
	MethodInstallationForRepository = "InstallationForRepository"
	MethodIssue                     = "Issue"
	MethodBranchExists              = "BranchExists"
	MethodDefaultBranchHead         = "DefaultBranchHead"
	MethodCheckAncestry             = "CheckAncestry"
	MethodGetConfigHash             = "GetConfigHash"
)

// FakeReader is the in-memory Reader every unit test uses. Tests populate
// the exported maps directly; the key helpers (RepositoryKey, IssueKey,
// BranchKey) build the keys. A nil map behaves as empty. Errors injects a
// failure per method so callers can test their error paths.
type FakeReader struct {
	// Installations maps RepositoryKey to the installation ID.
	Installations map[string]int64
	// Issues maps IssueKey to the issue.
	Issues map[string]Issue
	// Branches maps BranchKey to true for every existing branch.
	Branches map[string]bool
	// Heads maps RepositoryKey to the default branch head SHA.
	Heads map[string]string
	// Ancestry maps "repo:ancestor:descendant" to whether descendant descends from ancestor.
	Ancestry map[string]bool
	// ConfigHashes maps "repo:commit" to config sha256.
	ConfigHashes map[string]string
	// Errors maps a Method* name to the error that method returns instead
	// of consulting the maps.
	Errors map[string]error
}

// NewFakeReader returns a FakeReader with every map allocated.
func NewFakeReader() *FakeReader {
	return &FakeReader{
		Installations: map[string]int64{},
		Issues:        map[string]Issue{},
		Branches:      map[string]bool{},
		Heads:         map[string]string{},
		Ancestry:      map[string]bool{},
		ConfigHashes:  map[string]string{},
		Errors:        map[string]error{},
	}
}

// InstallationForRepository implements Reader.
func (f *FakeReader) InstallationForRepository(_ context.Context, owner, repo string) (int64, error) {
	if err := f.Errors[MethodInstallationForRepository]; err != nil {
		return 0, err
	}
	id, ok := f.Installations[RepositoryKey(owner, repo)]
	if !ok {
		return 0, ErrNotInstalled
	}
	return id, nil
}

// Issue implements Reader.
func (f *FakeReader) Issue(_ context.Context, owner, repo string, number int64) (Issue, error) {
	if err := f.Errors[MethodIssue]; err != nil {
		return Issue{}, err
	}
	issue, ok := f.Issues[IssueKey(owner, repo, number)]
	if !ok {
		return Issue{}, ErrIssueNotFound
	}
	issue.Labels = append([]string(nil), issue.Labels...)
	return issue, nil
}

// BranchExists implements Reader.
func (f *FakeReader) BranchExists(_ context.Context, owner, repo, branch string) (bool, error) {
	if err := f.Errors[MethodBranchExists]; err != nil {
		return false, err
	}
	return f.Branches[BranchKey(owner, repo, branch)], nil
}

// DefaultBranchHead implements Reader.
func (f *FakeReader) DefaultBranchHead(_ context.Context, owner, repo string) (string, error) {
	if err := f.Errors[MethodDefaultBranchHead]; err != nil {
		return "", err
	}
	sha, ok := f.Heads[RepositoryKey(owner, repo)]
	if !ok {
		return "", ErrRepositoryNotFound
	}
	return sha, nil
}

// CheckAncestry implements runner.TargetRepoEvidence.
func (f *FakeReader) CheckAncestry(_ context.Context, repo, ancestor, descendant string) (bool, error) {
	if err := f.Errors[MethodCheckAncestry]; err != nil {
		return false, err
	}
	if ancestor == descendant {
		return true, nil
	}
	key := repo + ":" + ancestor + ":" + descendant
	return f.Ancestry[key], nil
}

// GetConfigHash implements runner.TargetRepoEvidence.
func (f *FakeReader) GetConfigHash(_ context.Context, repo, commit string) (string, error) {
	if err := f.Errors[MethodGetConfigHash]; err != nil {
		return "", err
	}
	key := repo + ":" + commit
	hash, ok := f.ConfigHashes[key]
	if !ok {
		return "", fmt.Errorf("config evidence missing for commit %q of %s", commit, repo)
	}
	return hash, nil
}
