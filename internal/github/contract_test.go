package github_test

import (
	"context"
	"errors"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/github"
)

func TestReaderContract(t *testing.T) {
	// Arrange
	fake := github.NewFakeReader()
	fake.Installations[github.RepositoryKey(owner, repo)] = 7
	fake.Issues[github.IssueKey(owner, repo, 42)] = github.Issue{Number: 42, State: "open", Title: "task", Body: "work"}
	fake.Branches[github.BranchKey(owner, repo, "main")] = true
	fake.Heads[github.RepositoryKey(owner, repo)] = "abc"
	server := newFakeGitHub(t)
	server.refs["main"] = "abc"
	server.issues[42] = map[string]any{"number": 42, "state": "open", "title": "task", "body": "work"}
	cases := []struct {
		name string
		port github.Reader
	}{{"fake", fake}, {"http", server.client(t)}}
	for _, tc := range cases {
		t.Run(tc.name+" installation", func(t *testing.T) {
			// Act
			id, err := tc.port.InstallationForRepository(context.Background(), owner, repo)
			// Assert
			if err != nil || id != 7 {
				t.Fatalf("id=%d err=%v", id, err)
			}
		})
		t.Run(tc.name+" issue", func(t *testing.T) {
			// Act
			issue, err := tc.port.Issue(context.Background(), owner, repo, 42)
			// Assert
			if err != nil || issue.Number != 42 || issue.Title != "task" || issue.Body != "work" || issue.State != "open" {
				t.Fatalf("issue=%+v err=%v", issue, err)
			}
		})
		t.Run(tc.name+" missing issue", func(t *testing.T) {
			// Act
			_, err := tc.port.Issue(context.Background(), owner, repo, 999)
			// Assert
			if !errors.Is(err, github.ErrIssueNotFound) {
				t.Fatalf("missing issue: %v", err)
			}
		})
		t.Run(tc.name+" branch exists", func(t *testing.T) {
			// Act
			exists, err := tc.port.BranchExists(context.Background(), owner, repo, "main")
			// Assert
			if err != nil || !exists {
				t.Fatalf("exists=%v err=%v", exists, err)
			}
		})
		t.Run(tc.name+" default head", func(t *testing.T) {
			// Act
			sha, err := tc.port.DefaultBranchHead(context.Background(), owner, repo)
			// Assert
			if err != nil || sha != "abc" {
				t.Fatalf("sha=%q err=%v", sha, err)
			}
		})
	}
}

func TestPublisherContract(t *testing.T) {
	// Arrange
	fake := github.NewFakePublisher()
	fake.SetBranch(owner, repo, "work", "abc")
	server := newFakeGitHub(t)
	server.refs["work"] = "abc"
	cases := []struct {
		name string
		port github.Publisher
	}{{"fake", fake}, {"http", server.client(t)}}
	for _, tc := range cases {
		t.Run(tc.name+" branch", func(t *testing.T) {
			// Act
			sha, exists, err := tc.port.BranchHead(context.Background(), owner, repo, "work")
			// Assert
			if err != nil || !exists || sha != "abc" {
				t.Fatalf("sha=%q exists=%v err=%v", sha, exists, err)
			}
		})
		t.Run(tc.name+" missing branch", func(t *testing.T) {
			// Act
			sha, exists, err := tc.port.BranchHead(context.Background(), owner, repo, "missing")
			// Assert
			if err != nil || exists || sha != "" {
				t.Fatalf("sha=%q exists=%v err=%v", sha, exists, err)
			}
		})
		t.Run(tc.name+" draft", func(t *testing.T) {
			// Act
			number, err := tc.port.CreateDraftPR(context.Background(), owner, repo, "work", "main", "task", "body")
			if err != nil {
				t.Fatal(err)
			}
			state, err := tc.port.PRState(context.Background(), owner, repo, number)
			// Assert
			if err != nil || !state.Open || !state.Draft || state.HeadSHA != "abc" {
				t.Fatalf("state=%+v err=%v", state, err)
			}
		})
	}
}

func TestPublisherPushContract(t *testing.T) {
	// Arrange
	fake := seed(t)
	fakeCommit, fakePack := fake.commitOn(fake.base, map[string]github.File{"README.md": {Content: "changed\n"}}, "change\n")
	fakeNext, fakeNextPack := fake.commitOn(fakeCommit, map[string]github.File{"README.md": {Content: "next\n"}}, "next\n")
	server := newPushFixture(t)
	realCommit, realPack := server.child(t, server.base, "changed\n")
	realNext, realNextPack := server.child(t, realCommit, "next\n")
	cases := []struct {
		name     string
		port     github.Publisher
		sha      string
		old      string
		pack     []byte
		next     string
		nextPack []byte
	}{{"fake", fake.f, fakeCommit.String(), fake.base.String(), fakePack, fakeNext.String(), fakeNextPack}, {"git-http", server.c, realCommit.String(), server.base.String(), realPack, realNext.String(), realNextPack}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			err := tc.port.PushFastForward(context.Background(), owner, repo, branch, "", tc.sha, tc.pack)
			if err != nil {
				t.Fatal(err)
			}
			sha, exists, err := tc.port.BranchHead(context.Background(), owner, repo, branch)
			// Assert
			if err != nil || !exists || sha != tc.sha {
				t.Fatalf("head=%q exists=%v err=%v", sha, exists, err)
			}
		})
		t.Run(tc.name+" stale expected head", func(t *testing.T) {
			// Act
			err := tc.port.PushFastForward(context.Background(), owner, repo, branch, tc.old, tc.next, tc.nextPack)
			sha, exists, readErr := tc.port.BranchHead(context.Background(), owner, repo, branch)
			// Assert
			if !errors.Is(err, github.ErrBranchMoved) || readErr != nil || !exists || sha != tc.sha {
				t.Fatalf("push=%v head=%q exists=%v read=%v", err, sha, exists, readErr)
			}
		})
	}
}
