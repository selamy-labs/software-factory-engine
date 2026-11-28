package github

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Method names FakePublisher.Errors is keyed by.
const (
	MethodBranchHead                = "BranchHead"
	MethodTree                      = "Tree"
	MethodPushFastForward           = "PushFastForward"
	MethodCreateDraftPR             = "CreateDraftPR"
	MethodFindPullRequest           = "FindPullRequest"
	MethodPRState                   = "PRState"
	MethodSetReady                  = "SetReady"
	MethodUpsertConsolidatedComment = "UpsertConsolidatedComment"
	MethodListFeedbackEvents        = "ListFeedbackEvents"
	MethodCheckRun                  = "CheckRun"
	MethodSquashMerge               = "SquashMerge"
)

// ProtectedPrefix is the branch namespace the two rulesets cover
// (contracts/publication.md, *Branch namespace and rulesets*).
const ProtectedPrefix = "factory/"

// Protected reports whether branch is under the rulesets.
func Protected(branch string) bool { return strings.HasPrefix(branch, ProtectedPrefix) }

// RefUpdate is one successful update of a branch, as the fake records it.
type RefUpdate struct {
	Branch string
	Old    string
	New    string
}

// CheckRunRecord is a check run the fake reports for a commit.
type CheckRunRecord struct {
	ID         int64
	Name       string
	AppID      int64
	Conclusion factoryv1.CiResult_Conclusion
}

// Comment is a consolidated comment the fake holds per pull request.
type Comment struct {
	Marker string
	Body   string
}

// fakePR is one pull request of the fake.
type fakePR struct {
	PullRequest
	Head     string
	Base     string
	Title    string
	Body     string
	Labels   map[string]bool
	Comments []Comment
	MergeSHA string
	// staleHead, when set, is the head the pulls API reports instead of
	// the branch ref, as GitHub does while a synchronize is pending.
	staleHead string
}

type fakeRepo struct {
	objects   *memory.Storage
	branches  map[string]string
	history   []RefUpdate
	prs       map[int64]*fakePR
	nextPR    int64
	events    []feedback.Event
	checkRuns map[string][]CheckRunRecord
	// readyCalls counts SetReady(true) calls, for tests asserting that
	// readiness is marked once.
	readyCalls int
}

// FakePublisher is the in-memory Publisher. Its branch state mirrors the
// two rulesets exactly: on ProtectedPrefix branches no update is ever a
// non-fast-forward or a deletion, for anyone (ruleset A), and creation or
// update is only allowed to the publisher identity (ruleset B). Objects are
// real git objects in a go-git memory store, so a push carries a real pack
// and Tree walks real trees.
//
// Tests seed repositories through Objects and SetBranch, simulate the
// operator or a stranger through MoveBranch and DeleteBranch with
// asPublisher false, and inject failures per method through Errors.
type FakePublisher struct {
	mu    sync.Mutex
	repos map[string]*fakeRepo
	// Errors maps a Method* name to the error that method returns instead
	// of acting.
	Errors map[string]error
	// AsPublisher is the identity PushFastForward acts under; true unless
	// a test turns it off to play a non-publisher App.
	AsPublisher bool
}

// NewFakePublisher returns an empty FakePublisher acting as the publisher.
func NewFakePublisher() *FakePublisher {
	return &FakePublisher{repos: map[string]*fakeRepo{}, Errors: map[string]error{}, AsPublisher: true}
}

func (f *FakePublisher) repo(owner, repo string) *fakeRepo {
	key := RepositoryKey(owner, repo)
	r, ok := f.repos[key]
	if !ok {
		r = &fakeRepo{
			objects: memory.NewStorage(), branches: map[string]string{},
			prs: map[int64]*fakePR{}, checkRuns: map[string][]CheckRunRecord{},
		}
		f.repos[key] = r
	}
	return r
}

// Objects returns the repository's object store, creating the repository.
// Tests write the base commit into it.
func (f *FakePublisher) Objects(owner, repo string) *memory.Storage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.repo(owner, repo).objects
}

// SetBranch seeds a branch head without a ruleset check or a history
// entry: the state before the factory arrives.
func (f *FakePublisher) SetBranch(owner, repo, branch, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repo(owner, repo).branches[branch] = sha
}

// History returns every update the branch received through MoveBranch or
// PushFastForward, oldest first.
func (f *FakePublisher) History(owner, repo, branch string) []RefUpdate {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []RefUpdate
	for _, u := range f.repo(owner, repo).history {
		if u.Branch == branch {
			out = append(out, u)
		}
	}
	return out
}

// AddEvent records a feedback event ListFeedbackEvents returns.
func (f *FakePublisher) AddEvent(owner, repo string, ev feedback.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.repo(owner, repo)
	r.events = append(r.events, ev)
}

// AddCheckRun records a check run for a commit; a later record with the
// same ID replaces the earlier one (a run that concluded).
func (f *FakePublisher) AddCheckRun(owner, repo, sha string, run CheckRunRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.repo(owner, repo)
	runs := r.checkRuns[sha]
	for i, existing := range runs {
		if existing.ID == run.ID {
			runs[i] = run
			r.checkRuns[sha] = runs
			return
		}
	}
	r.checkRuns[sha] = append(runs, run)
}

// PR returns a copy of the pull request's fake state and whether it
// exists: the labels, the comments, the merge commit.
func (f *FakePublisher) PR(owner, repo string, number int64) (pr PullRequest, labels []string, comments []Comment, mergeSHA string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.repo(owner, repo).prs[number]
	if !ok {
		return PullRequest{}, nil, nil, "", false
	}
	for l := range p.Labels {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	return f.prState(owner, repo, p), labels, append([]Comment(nil), p.Comments...), p.MergeSHA, true
}

// ClosePR closes the pull request without merging it, as an operator
// closing it on GitHub would. A merged or absent pull request is an error.
func (f *FakePublisher) ClosePR(owner, repo string, number int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.pr(owner, repo, number)
	if err != nil {
		return err
	}
	if p.MergeSHA != "" {
		return fmt.Errorf("%w: #%d is merged", ErrForbidden, number)
	}
	p.Open = false
	return nil
}

// SetStalePRHead makes the pulls API report sha as the pull request's head
// while the branch ref is unchanged, the window GitHub leaves between a push
// and the pull request's synchronize. An empty sha clears it.
func (f *FakePublisher) SetStalePRHead(owner, repo string, number int64, sha string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.pr(owner, repo, number)
	if err != nil {
		return err
	}
	p.staleHead = sha
	return nil
}

// ReadyCalls returns how many times SetReady(true) was called on the
// repository.
func (f *FakePublisher) ReadyCalls(owner, repo string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.repo(owner, repo).readyCalls
}

// MoveBranch updates (or creates) a branch head to sha under the rulesets:
// a protected branch may only be created or updated by the publisher
// (ErrForbidden), and never moved to a commit that does not descend from
// its head (ErrNotFastForward). sha must name a commit in the object store.
func (f *FakePublisher) MoveBranch(owner, repo, branch, sha string, asPublisher bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.repo(owner, repo).update(branch, sha, asPublisher)
}

// DeleteBranch deletes a branch. A protected branch is never deleted, by
// anyone (ErrForbidden); an absent branch is ErrObjectNotFound.
func (f *FakePublisher) DeleteBranch(owner, repo, branch string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.repo(owner, repo)
	if Protected(branch) {
		return fmt.Errorf("%w: delete %s", ErrForbidden, branch)
	}
	if _, ok := r.branches[branch]; !ok {
		return fmt.Errorf("%w: branch %s", ErrObjectNotFound, branch)
	}
	delete(r.branches, branch)
	return nil
}

// update applies the rulesets and moves the branch.
func (r *fakeRepo) update(branch, sha string, asPublisher bool) error {
	if Protected(branch) && !asPublisher {
		return fmt.Errorf("%w: %s", ErrForbidden, branch)
	}
	old, exists := r.branches[branch]
	if _, err := object.GetCommit(r.objects, plumbing.NewHash(sha)); err != nil {
		return fmt.Errorf("%w: commit %s", ErrObjectNotFound, sha)
	}
	if exists && !r.descends(sha, old) {
		return fmt.Errorf("%w: %s from %s to %s", ErrNotFastForward, branch, old, sha)
	}
	r.branches[branch] = sha
	r.history = append(r.history, RefUpdate{Branch: branch, Old: old, New: sha})
	return nil
}

// descends reports whether ancestor is reachable from sha (or equal).
func (r *fakeRepo) descends(sha, ancestor string) bool {
	seen := map[plumbing.Hash]bool{}
	queue := []plumbing.Hash{plumbing.NewHash(sha)}
	target := plumbing.NewHash(ancestor)
	for len(queue) > 0 {
		h := queue[0]
		queue = queue[1:]
		if h == target {
			return true
		}
		if seen[h] {
			continue
		}
		seen[h] = true
		c, err := object.GetCommit(r.objects, h)
		if err != nil {
			continue
		}
		queue = append(queue, c.ParentHashes...)
	}
	return false
}

// BranchHead implements Publisher.
func (f *FakePublisher) BranchHead(_ context.Context, owner, repo, branch string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodBranchHead]; err != nil {
		return "", false, err
	}
	sha, ok := f.repo(owner, repo).branches[branch]
	return sha, ok, nil
}

// Tree implements Publisher.
func (f *FakePublisher) Tree(_ context.Context, owner, repo, sha string) ([]TreeEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodTree]; err != nil {
		return nil, err
	}
	s := f.repo(owner, repo).objects
	commit, err := object.GetCommit(s, plumbing.NewHash(sha))
	if err != nil {
		return nil, fmt.Errorf("%w: commit %s", ErrObjectNotFound, sha)
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, fmt.Errorf("%w: tree of %s", ErrObjectNotFound, sha)
	}
	return ListTree(s, tree, "")
}

// ListTree walks tree recursively and returns its entries in path order,
// as GitHub's recursive tree API lists them. A subtree missing from s is
// ErrObjectNotFound.
func ListTree(s storer.EncodedObjectStorer, tree *object.Tree, prefix string) ([]TreeEntry, error) {
	var out []TreeEntry
	for _, e := range tree.Entries {
		path := prefix + e.Name
		out = append(out, TreeEntry{Path: path, Mode: ModeString(e.Mode), Type: typeOf(e.Mode), SHA: e.Hash.String()})
		if e.Mode != filemode.Dir {
			continue
		}
		sub, err := object.GetTree(s, e.Hash)
		if err != nil {
			return nil, fmt.Errorf("%w: tree %s at %s", ErrObjectNotFound, e.Hash, path)
		}
		entries, err := ListTree(s, sub, path+"/")
		if err != nil {
			return nil, err
		}
		out = append(out, entries...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// ModeString renders a go-git file mode as GitHub does (`100644`,
// `100755`, `120000`, `160000`, `040000`).
func ModeString(m filemode.FileMode) string {
	return fmt.Sprintf("%06o", uint32(m))
}

func typeOf(m filemode.FileMode) string {
	switch m {
	case filemode.Dir:
		return TreeTypeTree
	case filemode.Submodule:
		return TreeTypeCommit
	}
	return TreeTypeBlob
}

// PushFastForward implements Publisher. The pack is read into the
// repository's object store first, so a later Tree sees the new commit;
// an unreadable or thin pack is ErrPackInvalid and changes nothing.
func (f *FakePublisher) PushFastForward(_ context.Context, owner, repo, branch, expectedOldSHA, newSHA string, pack []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodPushFastForward]; err != nil {
		return err
	}
	r := f.repo(owner, repo)
	if Protected(branch) && !f.AsPublisher {
		return fmt.Errorf("%w: %s", ErrForbidden, branch)
	}
	if err := packfile.UpdateObjectStorage(r.objects, bytes.NewReader(pack)); err != nil {
		return fmt.Errorf("%w: %v", ErrPackInvalid, err)
	}
	old, exists := r.branches[branch]
	if old != expectedOldSHA || exists != (expectedOldSHA != "") {
		return &BranchMovedError{Branch: branch, Expected: expectedOldSHA, Observed: old}
	}
	return r.update(branch, newSHA, true)
}

// CreateDraftPR implements Publisher.
func (f *FakePublisher) CreateDraftPR(_ context.Context, owner, repo, head, base, title, body string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodCreateDraftPR]; err != nil {
		return 0, err
	}
	r := f.repo(owner, repo)
	if _, ok := r.branches[head]; !ok {
		return 0, fmt.Errorf("%w: head branch %s", ErrObjectNotFound, head)
	}
	r.nextPR++
	r.prs[r.nextPR] = &fakePR{
		PullRequest: PullRequest{Number: r.nextPR, Open: true, Draft: true},
		Head:        head, Base: base, Title: title, Body: body, Labels: map[string]bool{},
	}
	return r.nextPR, nil
}

// FindPullRequest implements Publisher.
func (f *FakePublisher) FindPullRequest(_ context.Context, owner, repo, headBranch string) (int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodFindPullRequest]; err != nil {
		return 0, false, err
	}
	var best int64
	for n, p := range f.repo(owner, repo).prs {
		if p.Head == headBranch && n > best {
			best = n
		}
	}
	return best, best != 0, nil
}

func (f *FakePublisher) prState(owner, repo string, p *fakePR) PullRequest {
	state := p.PullRequest
	state.HeadSHA = f.repo(owner, repo).branches[p.Head]
	if p.staleHead != "" {
		state.HeadSHA = p.staleHead
	}
	if p.MergeSHA != "" {
		state.HeadSHA = p.HeadSHA
		state.MergeSHA = p.MergeSHA
		state.Merged = true
	}
	return state
}

func (f *FakePublisher) pr(owner, repo string, number int64) (*fakePR, error) {
	p, ok := f.repo(owner, repo).prs[number]
	if !ok {
		return nil, fmt.Errorf("%w: #%d", ErrPullRequestNotFound, number)
	}
	return p, nil
}

// PRState implements Publisher. The head is the live branch head.
func (f *FakePublisher) PRState(_ context.Context, owner, repo string, number int64) (PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodPRState]; err != nil {
		return PullRequest{}, err
	}
	p, err := f.pr(owner, repo, number)
	if err != nil {
		return PullRequest{}, err
	}
	return f.prState(owner, repo, p), nil
}

// SetReady implements Publisher.
func (f *FakePublisher) SetReady(_ context.Context, owner, repo string, number int64, ready bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodSetReady]; err != nil {
		return err
	}
	p, err := f.pr(owner, repo, number)
	if err != nil {
		return err
	}
	p.Draft = !ready
	if ready {
		p.Labels[ReadyLabel] = true
		f.repo(owner, repo).readyCalls++
	} else {
		delete(p.Labels, ReadyLabel)
	}
	return nil
}

// UpsertConsolidatedComment implements Publisher.
func (f *FakePublisher) UpsertConsolidatedComment(_ context.Context, owner, repo string, number int64, marker, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodUpsertConsolidatedComment]; err != nil {
		return err
	}
	p, err := f.pr(owner, repo, number)
	if err != nil {
		return err
	}
	for i := range p.Comments {
		if p.Comments[i].Marker == marker {
			p.Comments[i].Body = body
			return nil
		}
	}
	p.Comments = append(p.Comments, Comment{Marker: marker, Body: body})
	return nil
}

// ListFeedbackEvents implements Publisher: every recorded event plus one
// KindCheckRun event per check run on the pull request's current head.
func (f *FakePublisher) ListFeedbackEvents(_ context.Context, owner, repo string, number int64, _ time.Time) ([]feedback.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodListFeedbackEvents]; err != nil {
		return nil, err
	}
	p, err := f.pr(owner, repo, number)
	if err != nil {
		return nil, err
	}
	r := f.repo(owner, repo)
	out := append([]feedback.Event(nil), r.events...)
	head := f.prState(owner, repo, p).HeadSHA
	for _, run := range r.checkRuns[head] {
		out = append(out, checkRunEvent(head, run))
	}
	return out, nil
}

func checkRunEvent(head string, run CheckRunRecord) feedback.Event {
	return feedback.Event{
		Kind: feedback.KindCheckRun, ID: run.ID, Body: conclusionString(run.Conclusion),
		CheckName: run.Name, AppID: run.AppID, HeadSHA: head,
	}
}

func conclusionString(c factoryv1.CiResult_Conclusion) string {
	switch c {
	case factoryv1.CiResult_CONCLUSION_SUCCESS:
		return "success"
	case factoryv1.CiResult_CONCLUSION_FAILURE:
		return "failure"
	case factoryv1.CiResult_CONCLUSION_OTHER:
		return "other"
	}
	return ""
}

// CheckRun implements Publisher: the newest run with the name and App,
// as GitHub lists check runs newest first.
func (f *FakePublisher) CheckRun(_ context.Context, owner, repo, sha, checkName string, appID int64) (*factoryv1.CiResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodCheckRun]; err != nil {
		return nil, err
	}
	runs := f.repo(owner, repo).checkRuns[sha]
	for i := len(runs) - 1; i >= 0; i-- {
		if run := runs[i]; run.Name == checkName && run.AppID == appID {
			return &factoryv1.CiResult{CheckRunId: run.ID, HeadSha: sha, Conclusion: run.Conclusion}, nil
		}
	}
	return nil, nil
}

// SquashMerge implements Publisher. The merge commit is synthetic; the head
// branch is left where it is (F34).
func (f *FakePublisher) SquashMerge(_ context.Context, owner, repo string, number int64, expectedHead string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Errors[MethodSquashMerge]; err != nil {
		return "", err
	}
	p, err := f.pr(owner, repo, number)
	if err != nil {
		return "", err
	}
	state := f.prState(owner, repo, p)
	switch {
	case !state.Open:
		return "", fmt.Errorf("%w: #%d is closed", ErrForbidden, number)
	case state.HeadSHA != expectedHead:
		return "", &BranchMovedError{Branch: p.Head, Expected: expectedHead, Observed: state.HeadSHA}
	}
	sum := sha1.Sum([]byte("merge:" + expectedHead))
	p.MergeSHA = hex.EncodeToString(sum[:])
	p.HeadSHA = expectedHead
	p.Open = false
	f.repo(owner, repo).branches[p.Base] = p.MergeSHA
	return p.MergeSHA, nil
}
