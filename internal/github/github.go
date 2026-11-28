// Package github is the read-only GitHub port the factory's intake uses.
//
// Intake needs four facts about a repository: whether the factory App is
// installed on it, the state and body of one issue, whether a branch exists,
// and the head of the default branch (specs/002-single-worker-batch-pilot/
// contracts/intake.md). The port exposes exactly those and nothing that
// writes. The adapter over the GitHub API is a later task; until then every
// caller is tested against FakeReader.
package github

import (
	"context"
	"errors"
	"fmt"
)

// ErrNotInstalled is returned by InstallationForRepository when the factory
// App has no installation covering the repository (FR-001).
var ErrNotInstalled = errors.New("github: app not installed on repository")

// ErrIssueNotFound is returned by Issue when the repository has no issue
// with the number.
var ErrIssueNotFound = errors.New("github: issue not found")

// ErrRepositoryNotFound is returned by DefaultBranchHead when the reader
// knows nothing about the repository.
var ErrRepositoryNotFound = errors.New("github: repository not found")

// Issue state values as GitHub reports them.
const (
	IssueStateOpen   = "open"
	IssueStateClosed = "closed"
)

// Issue is the part of a GitHub issue intake reads.
type Issue struct {
	// Number is the issue number within the repository.
	Number int64
	// State is IssueStateOpen or IssueStateClosed.
	State string
	// IsPullRequest is true when the issue number names a pull request.
	IsPullRequest bool
	// Title is the issue title, untrusted text; the publisher names the
	// pull request after it.
	Title string
	// Body is the issue body, Markdown, untrusted text.
	Body string
	// Labels are the label names on the issue.
	Labels []string
}

// Reader is the read-only GitHub port.
type Reader interface {
	// InstallationForRepository returns the factory App's installation ID
	// for the repository, or ErrNotInstalled.
	InstallationForRepository(ctx context.Context, owner, repo string) (installationID int64, err error)

	// Issue returns one issue, or ErrIssueNotFound.
	Issue(ctx context.Context, owner, repo string, number int64) (Issue, error)

	// BranchExists reports whether the branch exists on the repository.
	BranchExists(ctx context.Context, owner, repo, branch string) (bool, error)

	// DefaultBranchHead returns the commit SHA at the head of the default
	// branch, or ErrRepositoryNotFound.
	DefaultBranchHead(ctx context.Context, owner, repo string) (sha string, err error)
}

// RepositoryKey is the FakeReader map key for a repository, `owner/repo`.
func RepositoryKey(owner, repo string) string { return owner + "/" + repo }

// IssueKey is the FakeReader map key for an issue, `owner/repo#number`.
func IssueKey(owner, repo string, number int64) string {
	return fmt.Sprintf("%s/%s#%d", owner, repo, number)
}

// BranchKey is the FakeReader map key for a branch, `owner/repo@branch`.
func BranchKey(owner, repo, branch string) string { return owner + "/" + repo + "@" + branch }
