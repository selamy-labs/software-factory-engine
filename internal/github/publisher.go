package github

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Errors the Publisher port returns. Each is a durable fact the caller acts
// on, never a transport failure (those are wrapped as they come).
var (
	// ErrBranchMoved is returned by PushFastForward and SquashMerge when
	// the branch head is not the expected one. The returned error is a
	// *BranchMovedError carrying the observed head.
	ErrBranchMoved = errors.New("github: branch head is not the expected one")
	// ErrNotFastForward is returned by PushFastForward when the new commit
	// does not descend from the current head (ruleset A).
	ErrNotFastForward = errors.New("github: non-fast-forward update refused")
	// ErrForbidden is returned when the acting identity may not create,
	// update or delete the branch (ruleset B), or may not merge.
	ErrForbidden = errors.New("github: update refused for this identity")
	// ErrPullRequestNotFound is returned when the repository has no pull
	// request with the number.
	ErrPullRequestNotFound = errors.New("github: pull request not found")
	// ErrObjectNotFound is returned by Tree when the commit is unknown.
	ErrObjectNotFound = errors.New("github: object not found")
	// ErrPackInvalid is returned by PushFastForward when the pack cannot
	// be read or does not contain the new commit.
	ErrPackInvalid = errors.New("github: pack is not a usable packfile")
)

// BranchMovedError is the ErrBranchMoved returned by PushFastForward and
// SquashMerge. Observed is the head at the time of the call, empty when the
// branch does not exist.
type BranchMovedError struct {
	Branch   string
	Expected string
	Observed string
}

func (e *BranchMovedError) Error() string {
	return fmt.Sprintf("%v: %s expected %q observed %q", ErrBranchMoved, e.Branch, e.Expected, e.Observed)
}

// Unwrap makes errors.Is(err, ErrBranchMoved) true.
func (e *BranchMovedError) Unwrap() error { return ErrBranchMoved }

// ObservedHead returns the head a BranchMovedError observed. ok is false
// when err is not one.
func ObservedHead(err error) (observed string, ok bool) {
	var bm *BranchMovedError
	if !errors.As(err, &bm) {
		return "", false
	}
	return bm.Observed, true
}

// Tree entry types and modes as GitHub's tree API reports them.
const (
	TreeTypeBlob   = "blob"
	TreeTypeTree   = "tree"
	TreeTypeCommit = "commit"

	ModeFile       = "100644"
	ModeExecutable = "100755"
	ModeSymlink    = "120000"
	ModeGitlink    = "160000"
	ModeTree       = "040000"
)

// TreeEntry is one entry of a commit's recursive tree listing.
type TreeEntry struct {
	// Path from the repository root, `/`-separated.
	Path string
	// Mode is the octal mode string (ModeFile, ...).
	Mode string
	// Type is TreeTypeBlob, TreeTypeTree or TreeTypeCommit (a gitlink).
	Type string
	// SHA is the object hash.
	SHA string
}

// PullRequest is the part of a pull request the publisher reads.
type PullRequest struct {
	// Number within the repository.
	Number int64
	// Open is false once the pull request is closed or merged.
	Open bool
	// HeadSHA is the current head of the pull request's branch.
	HeadSHA string
	// Draft reports whether the pull request is a draft.
	Draft bool
	// Merged is GitHub's merged flag. A pull request that is not Open and
	// not Merged was closed without a merge (the operator's non-merge exit).
	Merged bool
	// MergeSHA is the merge commit once the pull request was merged.
	MergeSHA string
}

// ReadyLabel is the label SetReady adds (ready) or removes (draft).
const ReadyLabel = "factory-ready"

// Publisher is the writing GitHub port the publisher uses
// (specs/002-single-worker-batch-pilot/contracts/publication.md). It holds
// no credential of its own; the adapter mints installation tokens from the
// App key it reads by SecretReference.
type Publisher interface {
	// BranchHead returns the branch's head. exists is false, with an empty
	// sha and a nil error, when the branch does not exist.
	BranchHead(ctx context.Context, owner, repo, branch string) (sha string, exists bool, err error)

	// Tree returns the recursive tree listing of a commit, or
	// ErrObjectNotFound. A listing GitHub truncates is an error, never a
	// partial result.
	Tree(ctx context.Context, owner, repo, sha string) ([]TreeEntry, error)

	// PushFastForward updates branch from expectedOldSHA to newSHA with the
	// objects in pack, as the publisher App. expectedOldSHA empty creates
	// the branch. The update is refused with ErrBranchMoved when the head
	// is not expectedOldSHA (checked by the server, never by the client),
	// with ErrNotFastForward when newSHA does not descend from it, and
	// with ErrForbidden when the identity may not write the branch. It
	// never forces.
	PushFastForward(ctx context.Context, owner, repo, branch, expectedOldSHA, newSHA string, pack []byte) error

	// CreateDraftPR opens a draft pull request from head onto base.
	CreateDraftPR(ctx context.Context, owner, repo, head, base, title, body string) (number int64, err error)

	// FindPullRequest returns the number of the open or closed pull
	// request whose head is headBranch, if one exists; the newest when
	// several do.
	FindPullRequest(ctx context.Context, owner, repo, headBranch string) (number int64, found bool, err error)

	// PRState returns the pull request, or ErrPullRequestNotFound.
	PRState(ctx context.Context, owner, repo string, number int64) (PullRequest, error)

	// SetReady marks the pull request ready (draft off, ReadyLabel added)
	// or back to a draft (draft on, ReadyLabel removed). Idempotent.
	SetReady(ctx context.Context, owner, repo string, number int64, ready bool) error

	// UpsertConsolidatedComment writes body as the one comment on the pull
	// request that contains marker, creating it the first time and editing
	// it afterwards.
	UpsertConsolidatedComment(ctx context.Context, owner, repo string, number int64, marker, body string) error

	// ListFeedbackEvents returns the conversation comments, review comments
	// and reviews on the pull request created or updated at or after
	// since, and the check runs on its current head.
	ListFeedbackEvents(ctx context.Context, owner, repo string, number int64, since time.Time) ([]feedback.Event, error)

	// CheckRun returns the conclusion of the check run named checkName
	// owned by the App appID on sha, read from the check-run itself. nil
	// with a nil error when no such check run exists; CONCLUSION_UNSPECIFIED
	// while it has not concluded.
	CheckRun(ctx context.Context, owner, repo, sha, checkName string, appID int64) (*factoryv1.CiResult, error)

	// SquashMerge merges the pull request through the merge API with its
	// head required to equal expectedHead (ErrBranchMoved otherwise) and
	// returns the merge commit. It is the only write to the default branch.
	SquashMerge(ctx context.Context, owner, repo string, number int64, expectedHead string) (mergeSHA string, err error)
}

// Secrets reads one secret payload by its SecretReference resource name.
// internal/gcp's SecretManager satisfies it; FakeSecrets is the test
// double.
type Secrets interface {
	Read(ctx context.Context, name string) ([]byte, error)
}

// FakeSecrets is the in-memory Secrets.
type FakeSecrets map[string][]byte

// Read implements Secrets. An absent name is an error.
func (f FakeSecrets) Read(_ context.Context, name string) ([]byte, error) {
	data, ok := f[name]
	if !ok {
		return nil, fmt.Errorf("fake secrets: %q not found", name)
	}
	return append([]byte(nil), data...), nil
}
