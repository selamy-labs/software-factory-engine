package github_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/selamy-labs/software-factory-engine/internal/github"
)

// pushFixture is a fake GitHub whose object store holds a base commit on
// main, and a client to push with.
type pushFixture struct {
	g    *fakeGitHub
	c    *github.Client
	base plumbing.Hash
}

func newPushFixture(t *testing.T) *pushFixture {
	t.Helper()
	g := newFakeGitHub(t)
	base, err := github.Commit(g.objects, plumbing.ZeroHash, map[string]github.File{"README.md": {Content: "hello\n"}}, "base\n")
	if err != nil {
		t.Fatal(err)
	}
	g.refs["main"] = base.String()
	return &pushFixture{g: g, c: g.client(t), base: base}
}

func (p *pushFixture) child(t *testing.T, parent plumbing.Hash, content string) (plumbing.Hash, []byte) {
	t.Helper()
	c, err := github.Commit(p.g.objects, parent, map[string]github.File{"README.md": {Content: content}}, "child\n")
	if err != nil {
		t.Fatal(err)
	}
	pack, err := github.Pack(p.g.objects, c, parent)
	if err != nil {
		t.Fatal(err)
	}
	return c, pack
}

func TestPushCreatesAndFastForwardsThroughReceivePack(t *testing.T) {
	// Arrange: two commits on main's base.
	f := newPushFixture(t)
	ctx := context.Background()
	c1, pack1 := f.child(t, f.base, "one\n")
	c2, pack2 := f.child(t, c1, "two\n")

	// Act: create the branch, then fast-forward it.
	if err := f.c.PushFastForward(ctx, owner, repo, branch, "", c1.String(), pack1); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := f.c.PushFastForward(ctx, owner, repo, branch, c1.String(), c2.String(), pack2); err != nil {
		t.Fatalf("fast-forward: %v", err)
	}

	// Assert: the server's ref followed both commands.
	if sha, exists, _ := f.c.BranchHead(ctx, owner, repo, branch); !exists || sha != c2.String() {
		t.Fatalf("head %s %v", sha, exists)
	}
}

func TestPushRefusalsAreMapped(t *testing.T) {
	// Arrange: the branch at c1.
	f := newPushFixture(t)
	ctx := context.Background()
	c1, pack1 := f.child(t, f.base, "one\n")
	if err := f.c.PushFastForward(ctx, owner, repo, branch, "", c1.String(), pack1); err != nil {
		t.Fatal(err)
	}
	c2, pack2 := f.child(t, c1, "two\n")

	// Act / Assert: an old hash that is not the head is ErrBranchMoved
	// with the observed head (the server checked it); creation of an
	// existing branch too.
	err := f.c.PushFastForward(ctx, owner, repo, branch, f.base.String(), c2.String(), pack2)
	if observed, ok := github.ObservedHead(err); !ok || observed != c1.String() {
		t.Fatalf("stale old: %v", err)
	}
	if err := f.c.PushFastForward(ctx, owner, repo, branch, "", c2.String(), pack2); !errors.Is(err, github.ErrBranchMoved) {
		t.Fatalf("create existing: %v", err)
	}
	// A ruleset refusal with the head unchanged maps by its message.
	for text, want := range map[string]error{
		"non-fast-forward update":          github.ErrNotFastForward,
		"refusing to update protected ref": github.ErrForbidden,
		"something else":                   github.ErrRemote,
	} {
		f.g.refuse = text
		if err := f.c.PushFastForward(ctx, owner, repo, branch, c1.String(), c2.String(), pack2); !errors.Is(err, want) {
			t.Fatalf("%q: got %v, want %v", text, err, want)
		}
	}
	f.g.refuse = ""
	// The client refuses before any request what the server could not
	// use: a pack without the commit, or no pack at all.
	if err := f.c.PushFastForward(ctx, owner, repo, branch, c1.String(), c2.String(), pack1); !errors.Is(err, github.ErrPackInvalid) {
		t.Fatalf("commit not in pack: %v", err)
	}
	if err := f.c.PushFastForward(ctx, owner, repo, branch, c1.String(), c2.String(), []byte("junk")); !errors.Is(err, github.ErrPackInvalid) {
		t.Fatalf("junk pack: %v", err)
	}
	if sha, _, _ := f.c.BranchHead(ctx, owner, repo, branch); sha != c1.String() {
		t.Fatalf("head moved to %s", sha)
	}
}
