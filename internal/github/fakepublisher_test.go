package github_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/storage/memory"
	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const (
	owner  = "example-org"
	repo   = "pilot"
	branch = "factory/item-a"
)

// repoFixture is a seeded fake: a base commit on main.
type repoFixture struct {
	t    *testing.T
	f    *github.FakePublisher
	s    *memory.Storage
	base plumbing.Hash
}

func seed(t *testing.T) *repoFixture {
	t.Helper()
	f := github.NewFakePublisher()
	s := f.Objects(owner, repo)
	base, err := github.Commit(s, plumbing.ZeroHash, map[string]github.File{"README.md": {Content: "hello\n"}, "pkg/a.go": {Content: "package pkg\n"}}, "base\n")
	if err != nil {
		t.Fatal(err)
	}
	f.SetBranch(owner, repo, "main", base.String())
	return &repoFixture{t: t, f: f, s: s, base: base}
}

// commitOn builds a child of parent changing files and returns its hash and
// the pack a worker would upload.
func (r *repoFixture) commitOn(parent plumbing.Hash, files map[string]github.File, message string) (plumbing.Hash, []byte) {
	r.t.Helper()
	c, err := github.Commit(r.s, parent, files, message)
	if err != nil {
		r.t.Fatal(err)
	}
	pack, err := github.Pack(r.s, c, parent)
	if err != nil {
		r.t.Fatal(err)
	}
	return c, pack
}

func TestF21RulesetsOnTheFake(t *testing.T) {
	// Arrange: a seeded repository and a child commit of main.
	r := seed(t)
	ctx := context.Background()
	c1, pack1 := r.commitOn(r.base, map[string]github.File{"README.md": {Content: "hello\n"}, "pkg/a.go": {Content: "package pkg // v1\n"}}, "one\n")

	// Act / Assert: a non-publisher cannot create factory/*.
	r.f.AsPublisher = false
	if err := r.f.PushFastForward(ctx, owner, repo, branch, "", c1.String(), pack1); !errors.Is(err, github.ErrForbidden) {
		t.Fatalf("non-publisher creation: got %v, want ErrForbidden", err)
	}
	if err := r.f.MoveBranch(owner, repo, branch, c1.String(), false); !errors.Is(err, github.ErrForbidden) {
		t.Fatalf("non-publisher move: got %v, want ErrForbidden", err)
	}
	// The publisher creates it.
	r.f.AsPublisher = true
	if err := r.f.PushFastForward(ctx, owner, repo, branch, "", c1.String(), pack1); err != nil {
		t.Fatalf("publisher creation: %v", err)
	}
	// A non-publisher cannot update it even fast-forward.
	c2, _ := r.commitOn(c1, map[string]github.File{"README.md": {Content: "hello\n"}, "pkg/a.go": {Content: "package pkg // v2\n"}}, "two\n")
	if err := r.f.MoveBranch(owner, repo, branch, c2.String(), false); !errors.Is(err, github.ErrForbidden) {
		t.Fatalf("non-publisher update: got %v, want ErrForbidden", err)
	}
	// The publisher cannot move it non-fast-forward (back to base).
	if err := r.f.MoveBranch(owner, repo, branch, r.base.String(), true); !errors.Is(err, github.ErrNotFastForward) {
		t.Fatalf("publisher non-fast-forward: got %v, want ErrNotFastForward", err)
	}
	// Nobody deletes it.
	if err := r.f.DeleteBranch(owner, repo, branch); !errors.Is(err, github.ErrForbidden) {
		t.Fatalf("deletion: got %v, want ErrForbidden", err)
	}
	// An unprotected branch is deletable and movable by anyone.
	if err := r.f.MoveBranch(owner, repo, "topic", c1.String(), false); err != nil {
		t.Fatalf("unprotected move: %v", err)
	}
	if err := r.f.DeleteBranch(owner, repo, "topic"); err != nil {
		t.Fatalf("unprotected delete: %v", err)
	}
	if err := r.f.DeleteBranch(owner, repo, "topic"); !errors.Is(err, github.ErrObjectNotFound) {
		t.Fatalf("second delete: got %v", err)
	}
	if err := r.f.MoveBranch(owner, repo, "topic", "0000000000000000000000000000000000000000", false); !errors.Is(err, github.ErrObjectNotFound) {
		t.Fatalf("move to unknown commit: got %v", err)
	}
	// The history records only the publisher's successful updates.
	if h := r.f.History(owner, repo, branch); len(h) != 1 || h[0].New != c1.String() || h[0].Old != "" {
		t.Fatalf("history %+v", h)
	}
}

func TestPushRefusesAMovedHeadAndBadPacks(t *testing.T) {
	// Arrange: the branch at c1.
	r := seed(t)
	ctx := context.Background()
	c1, pack1 := r.commitOn(r.base, map[string]github.File{"README.md": {Content: "a\n"}}, "one\n")
	if err := r.f.PushFastForward(ctx, owner, repo, branch, "", c1.String(), pack1); err != nil {
		t.Fatal(err)
	}
	c2, pack2 := r.commitOn(c1, map[string]github.File{"README.md": {Content: "b\n"}}, "two\n")

	// Act / Assert: an expected old head that is not the head is refused
	// with the observed head; the branch does not move.
	err := r.f.PushFastForward(ctx, owner, repo, branch, r.base.String(), c2.String(), pack2)
	if observed, ok := github.ObservedHead(err); !ok || observed != c1.String() {
		t.Fatalf("got %v, want BranchMovedError observing %s", err, c1)
	}
	if err := r.f.PushFastForward(ctx, owner, repo, branch, "", c2.String(), pack2); !errors.Is(err, github.ErrBranchMoved) {
		t.Fatalf("creation of an existing branch: got %v", err)
	}
	if err := r.f.PushFastForward(ctx, owner, repo, branch, c1.String(), c2.String(), []byte("not a pack")); !errors.Is(err, github.ErrPackInvalid) {
		t.Fatalf("bad pack: got %v", err)
	}
	if sha, _, _ := r.f.BranchHead(ctx, owner, repo, branch); sha != c1.String() {
		t.Fatalf("head moved to %s", sha)
	}
	if err := r.f.PushFastForward(ctx, owner, repo, branch, c1.String(), c2.String(), pack2); err != nil {
		t.Fatalf("fast-forward: %v", err)
	}
	if _, ok := github.ObservedHead(errors.New("other")); ok {
		t.Fatal("ObservedHead on a plain error")
	}
}

func TestTreeListsTheCommitRecursively(t *testing.T) {
	// Arrange: a commit with a file, a directory, a symlink and a gitlink.
	r := seed(t)
	files := map[string]github.File{
		"README.md": {Content: "a\n"}, "pkg/a.go": {Content: "x\n", Mode: filemode.Executable},
		"link": {Content: "README.md", Mode: filemode.Symlink}, "sub": {Mode: filemode.Submodule, Gitlink: r.base},
	}
	c, _ := r.commitOn(r.base, files, "tree\n")

	// Act.
	entries, err := r.f.Tree(context.Background(), owner, repo, c.String())
	if err != nil {
		t.Fatal(err)
	}

	// Assert: path order with GitHub's modes and types.
	want := []struct{ path, mode, typ string }{
		{"README.md", github.ModeFile, github.TreeTypeBlob}, {"link", github.ModeSymlink, github.TreeTypeBlob},
		{"pkg", github.ModeTree, github.TreeTypeTree}, {"pkg/a.go", github.ModeExecutable, github.TreeTypeBlob},
		{"sub", github.ModeGitlink, github.TreeTypeCommit},
	}
	if len(entries) != len(want) {
		t.Fatalf("entries %+v", entries)
	}
	for i, w := range want {
		if entries[i].Path != w.path || entries[i].Mode != w.mode || entries[i].Type != w.typ {
			t.Fatalf("entry %d = %+v, want %+v", i, entries[i], w)
		}
	}
	if _, err := r.f.Tree(context.Background(), owner, repo, "0000000000000000000000000000000000000000"); !errors.Is(err, github.ErrObjectNotFound) {
		t.Fatalf("unknown commit: %v", err)
	}
}

func TestPullRequestLifecycleOnTheFake(t *testing.T) {
	// Arrange: a published branch.
	r := seed(t)
	ctx := context.Background()
	c1, pack1 := r.commitOn(r.base, map[string]github.File{"README.md": {Content: "a\n"}}, "one\n")
	if err := r.f.PushFastForward(ctx, owner, repo, branch, "", c1.String(), pack1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.f.CreateDraftPR(ctx, owner, repo, "missing", "main", "t", "b"); !errors.Is(err, github.ErrObjectNotFound) {
		t.Fatalf("PR on a missing branch: %v", err)
	}
	if _, found, _ := r.f.FindPullRequest(ctx, owner, repo, branch); found {
		t.Fatal("found a PR before creation")
	}

	// Act: create, find, mark ready, comment twice, merge.
	n, err := r.f.CreateDraftPR(ctx, owner, repo, branch, "main", "title", "body")
	if err != nil {
		t.Fatal(err)
	}
	if found, ok, _ := r.f.FindPullRequest(ctx, owner, repo, branch); !ok || found != n {
		t.Fatalf("FindPullRequest = %d %v", found, ok)
	}
	pr, err := r.f.PRState(ctx, owner, repo, n)
	if err != nil || !pr.Draft || !pr.Open || pr.HeadSHA != c1.String() {
		t.Fatalf("state %+v %v", pr, err)
	}
	if err := r.f.SetReady(ctx, owner, repo, n, true); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"v1", "v2"} {
		if err := r.f.UpsertConsolidatedComment(ctx, owner, repo, n, "<!-- m -->", body); err != nil {
			t.Fatal(err)
		}
	}
	state, labels, comments, _, ok := r.f.PR(owner, repo, n)
	if !ok || state.Draft || len(labels) != 1 || labels[0] != github.ReadyLabel || len(comments) != 1 || comments[0].Body != "v2" {
		t.Fatalf("after ready: %+v %v %+v", state, labels, comments)
	}
	if err := r.f.SetReady(ctx, owner, repo, n, false); err != nil {
		t.Fatal(err)
	}
	if _, labels, _, _, _ := r.f.PR(owner, repo, n); len(labels) != 0 {
		t.Fatalf("label after revoke: %v", labels)
	}
	if r.f.ReadyCalls(owner, repo) != 1 {
		t.Fatalf("ready calls %d", r.f.ReadyCalls(owner, repo))
	}
	if _, err := r.f.SquashMerge(ctx, owner, repo, n, r.base.String()); !errors.Is(err, github.ErrBranchMoved) {
		t.Fatalf("merge at a wrong head: %v", err)
	}
	mergeSHA, err := r.f.SquashMerge(ctx, owner, repo, n, c1.String())
	if err != nil || mergeSHA == "" {
		t.Fatalf("merge: %s %v", mergeSHA, err)
	}

	// Assert: the PR is closed with the merge recorded; the head branch is
	// unchanged; main moved; a second merge is refused.
	state, _, _, recorded, _ := r.f.PR(owner, repo, n)
	if state.Open || !state.Merged || recorded != mergeSHA || state.HeadSHA != c1.String() {
		t.Fatalf("after merge: %+v %s", state, recorded)
	}
	if err := r.f.ClosePR(owner, repo, n); !errors.Is(err, github.ErrForbidden) {
		t.Fatalf("closing a merged PR: %v", err)
	}
	if head, _, _ := r.f.BranchHead(ctx, owner, repo, branch); head != c1.String() {
		t.Fatalf("head branch moved to %s", head)
	}
	if head, _, _ := r.f.BranchHead(ctx, owner, repo, "main"); head != mergeSHA {
		t.Fatalf("main is %s", head)
	}
	if _, err := r.f.SquashMerge(ctx, owner, repo, n, c1.String()); !errors.Is(err, github.ErrForbidden) {
		t.Fatalf("second merge: %v", err)
	}
	if _, _, _, _, ok := r.f.PR(owner, repo, 99); ok {
		t.Fatal("PR 99 exists")
	}
	if err := r.f.ClosePR(owner, repo, 99); !errors.Is(err, github.ErrPullRequestNotFound) {
		t.Fatalf("closing PR 99: %v", err)
	}
}

// A pull request closed without a merge is neither open nor merged, has
// no merge commit, and can no longer be merged.
func TestClosedUnmergedPullRequestOnTheFake(t *testing.T) {
	// Arrange
	r := seed(t)
	ctx := context.Background()
	c1, pack1 := r.commitOn(r.base, map[string]github.File{"README.md": {Content: "a\n"}}, "one\n")
	if err := r.f.PushFastForward(ctx, owner, repo, branch, "", c1.String(), pack1); err != nil {
		t.Fatal(err)
	}
	n, err := r.f.CreateDraftPR(ctx, owner, repo, branch, "main", "title", "body")
	if err != nil {
		t.Fatal(err)
	}

	// Act
	err = r.f.ClosePR(owner, repo, n)

	// Assert
	pr, _ := r.f.PRState(ctx, owner, repo, n)
	if err != nil || pr.Open || pr.Merged || pr.MergeSHA != "" || pr.HeadSHA != c1.String() {
		t.Fatalf("closed PR %+v (%v)", pr, err)
	}
	if _, err := r.f.SquashMerge(ctx, owner, repo, n, c1.String()); !errors.Is(err, github.ErrForbidden) {
		t.Fatalf("merging a closed PR: %v", err)
	}
}

func TestFeedbackEventsAndCheckRunsOnTheFake(t *testing.T) {
	// Arrange: a PR at c1 with one comment and a check run that concludes.
	r := seed(t)
	ctx := context.Background()
	c1, pack1 := r.commitOn(r.base, map[string]github.File{"README.md": {Content: "a\n"}}, "one\n")
	if err := r.f.PushFastForward(ctx, owner, repo, branch, "", c1.String(), pack1); err != nil {
		t.Fatal(err)
	}
	n, _ := r.f.CreateDraftPR(ctx, owner, repo, branch, "main", "t", "b")
	r.f.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindConversationComment, ID: 7, Author: "op", Body: "hi"})
	r.f.AddCheckRun(owner, repo, c1.String(), github.CheckRunRecord{ID: 1, Name: "ci", AppID: 123456})
	r.f.AddCheckRun(owner, repo, c1.String(), github.CheckRunRecord{ID: 1, Name: "ci", AppID: 123456, Conclusion: factoryv1.CiResult_CONCLUSION_SUCCESS})
	r.f.AddCheckRun(owner, repo, c1.String(), github.CheckRunRecord{ID: 2, Name: "lint", AppID: 1, Conclusion: factoryv1.CiResult_CONCLUSION_FAILURE})

	// Act.
	events, err := r.f.ListFeedbackEvents(ctx, owner, repo, n, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	ci, err := r.f.CheckRun(ctx, owner, repo, c1.String(), "ci", 123456)
	if err != nil {
		t.Fatal(err)
	}
	none, _ := r.f.CheckRun(ctx, owner, repo, c1.String(), "ci", 1)

	// Assert: the comment and both check runs on the head, as events; the
	// check run by name and App.
	if len(events) != 3 || events[0].ID != 7 || events[1].Kind != feedback.KindCheckRun || events[1].Body != "success" || events[2].Body != "failure" {
		t.Fatalf("events %+v", events)
	}
	if ci.GetConclusion() != factoryv1.CiResult_CONCLUSION_SUCCESS || ci.GetCheckRunId() != 1 || ci.GetHeadSha() != c1.String() {
		t.Fatalf("ci %v", ci)
	}
	if none != nil {
		t.Fatalf("wrong app matched: %v", none)
	}
	if _, err := r.f.ListFeedbackEvents(ctx, owner, repo, 42, time.Time{}); !errors.Is(err, github.ErrPullRequestNotFound) {
		t.Fatalf("missing PR: %v", err)
	}
}

func TestFakeErrorsInjectPerMethod(t *testing.T) {
	// Arrange: every method fails with an injected error.
	r := seed(t)
	ctx := context.Background()
	boom := errors.New("boom")
	calls := map[string]func() error{
		github.MethodBranchHead:      func() error { _, _, err := r.f.BranchHead(ctx, owner, repo, "main"); return err },
		github.MethodTree:            func() error { _, err := r.f.Tree(ctx, owner, repo, r.base.String()); return err },
		github.MethodPushFastForward: func() error { return r.f.PushFastForward(ctx, owner, repo, branch, "", "", nil) },
		github.MethodCreateDraftPR:   func() error { _, err := r.f.CreateDraftPR(ctx, owner, repo, "main", "main", "", ""); return err },
		github.MethodFindPullRequest: func() error { _, _, err := r.f.FindPullRequest(ctx, owner, repo, "main"); return err },
		github.MethodPRState:         func() error { _, err := r.f.PRState(ctx, owner, repo, 1); return err },
		github.MethodSetReady:        func() error { return r.f.SetReady(ctx, owner, repo, 1, true) },
		github.MethodUpsertConsolidatedComment: func() error {
			return r.f.UpsertConsolidatedComment(ctx, owner, repo, 1, "m", "b")
		},
		github.MethodListFeedbackEvents: func() error { _, err := r.f.ListFeedbackEvents(ctx, owner, repo, 1, time.Time{}); return err },
		github.MethodCheckRun:           func() error { _, err := r.f.CheckRun(ctx, owner, repo, "x", "ci", 1); return err },
		github.MethodSquashMerge:        func() error { _, err := r.f.SquashMerge(ctx, owner, repo, 1, "x"); return err },
	}
	for method, call := range calls {
		r.f.Errors[method] = boom
		// Act / Assert.
		if err := call(); !errors.Is(err, boom) {
			t.Fatalf("%s: got %v, want injected error", method, err)
		}
		delete(r.f.Errors, method)
	}
	// Without a PR, the PR methods report it missing.
	for name, call := range map[string]func() error{
		"PRState":  func() error { _, err := r.f.PRState(ctx, owner, repo, 1); return err },
		"SetReady": func() error { return r.f.SetReady(ctx, owner, repo, 1, true) },
		"Comment":  func() error { return r.f.UpsertConsolidatedComment(ctx, owner, repo, 1, "m", "b") },
		"Merge":    func() error { _, err := r.f.SquashMerge(ctx, owner, repo, 1, "x"); return err },
	} {
		if err := call(); !errors.Is(err, github.ErrPullRequestNotFound) {
			t.Fatalf("%s: got %v", name, err)
		}
	}
}

// TestProtectedBranchesAreForwardOnly is the rapid property behind F21: for
// any sequence of publisher moves along a chain of commits, every accepted
// update is a fast-forward and the recorded history is contiguous.
func TestProtectedBranchesAreForwardOnly(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange: a chain of commits.
		f := github.NewFakePublisher()
		s := f.Objects(owner, repo)
		var chain []plumbing.Hash
		parent := plumbing.ZeroHash
		for i := range rapid.IntRange(1, 6).Draw(rt, "length") {
			c, err := github.Commit(s, parent, map[string]github.File{"f": {Content: string(rune('a' + i))}}, "c\n")
			if err != nil {
				rt.Fatal(err)
			}
			chain = append(chain, c)
			parent = c
		}
		// Act: random moves along the chain.
		position := -1
		for range rapid.IntRange(1, 10).Draw(rt, "moves") {
			target := rapid.IntRange(0, len(chain)-1).Draw(rt, "target")
			err := f.MoveBranch(owner, repo, branch, chain[target].String(), true)
			// Assert: accepted only forward (or to the same commit).
			if (err == nil) != (target >= position) {
				rt.Fatalf("move %d -> %d: %v", position, target, err)
			}
			if err == nil {
				position = target
			}
		}
		h := f.History(owner, repo, branch)
		for i := 1; i < len(h); i++ {
			if h[i].Old != h[i-1].New {
				rt.Fatalf("history not contiguous: %+v", h)
			}
		}
	})
}
