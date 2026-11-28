package github_test

import (
	"context"
	"errors"
	"testing"

	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/github"
)

var errInjected = errors.New("injected")

// The compile-time check that the fake satisfies the port.
var _ github.Reader = (*github.FakeReader)(nil)

func TestInstallationForRepository(t *testing.T) {
	// Arrange
	f := github.NewFakeReader()
	f.Installations[github.RepositoryKey("acme", "widgets")] = 42
	cases := []struct {
		name    string
		owner   string
		repo    string
		wantID  int64
		wantErr error
	}{
		{name: "installed", owner: "acme", repo: "widgets", wantID: 42},
		{name: "other repository", owner: "acme", repo: "gadgets", wantErr: github.ErrNotInstalled},
		{name: "other owner", owner: "evil", repo: "widgets", wantErr: github.ErrNotInstalled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			id, err := f.InstallationForRepository(context.Background(), tc.owner, tc.repo)

			// Assert
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if id != tc.wantID {
				t.Fatalf("id = %d, want %d", id, tc.wantID)
			}
		})
	}
}

func TestIssue(t *testing.T) {
	// Arrange
	f := github.NewFakeReader()
	want := github.Issue{Number: 7, State: github.IssueStateOpen, Body: "body", Labels: []string{"factory"}}
	f.Issues[github.IssueKey("acme", "widgets", 7)] = want

	// Act
	got, err := f.Issue(context.Background(), "acme", "widgets", 7)
	_, missingErr := f.Issue(context.Background(), "acme", "widgets", 8)
	got.Labels[0] = "mutated"
	again, _ := f.Issue(context.Background(), "acme", "widgets", 7)

	// Assert
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if got.Number != want.Number || got.State != want.State || got.Body != want.Body {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if !errors.Is(missingErr, github.ErrIssueNotFound) {
		t.Fatalf("missing issue err = %v, want ErrIssueNotFound", missingErr)
	}
	if again.Labels[0] != "factory" {
		t.Fatalf("labels are shared with the caller: %v", again.Labels)
	}
}

func TestBranchExistsAndDefaultBranchHead(t *testing.T) {
	// Arrange
	f := github.NewFakeReader()
	f.Branches[github.BranchKey("acme", "widgets", "fleet-pilot/7")] = true
	f.Heads[github.RepositoryKey("acme", "widgets")] = "abc123"

	// Act
	exists, existsErr := f.BranchExists(context.Background(), "acme", "widgets", "fleet-pilot/7")
	absent, absentErr := f.BranchExists(context.Background(), "acme", "widgets", "fleet-pilot/8")
	sha, shaErr := f.DefaultBranchHead(context.Background(), "acme", "widgets")
	_, unknownErr := f.DefaultBranchHead(context.Background(), "acme", "gadgets")

	// Assert
	if existsErr != nil || !exists {
		t.Fatalf("existing branch: exists=%v err=%v", exists, existsErr)
	}
	if absentErr != nil || absent {
		t.Fatalf("absent branch: exists=%v err=%v", absent, absentErr)
	}
	if shaErr != nil || sha != "abc123" {
		t.Fatalf("head: sha=%q err=%v", sha, shaErr)
	}
	if !errors.Is(unknownErr, github.ErrRepositoryNotFound) {
		t.Fatalf("unknown repository err = %v, want ErrRepositoryNotFound", unknownErr)
	}
}

func TestInjectedErrorsWinOverMaps(t *testing.T) {
	// Arrange
	f := github.NewFakeReader()
	f.Installations[github.RepositoryKey("acme", "widgets")] = 1
	f.Issues[github.IssueKey("acme", "widgets", 1)] = github.Issue{Number: 1}
	f.Branches[github.BranchKey("acme", "widgets", "main")] = true
	f.Heads[github.RepositoryKey("acme", "widgets")] = "sha"
	for _, m := range []string{
		github.MethodInstallationForRepository, github.MethodIssue,
		github.MethodBranchExists, github.MethodDefaultBranchHead,
	} {
		f.Errors[m] = errInjected
	}

	// Act
	_, e1 := f.InstallationForRepository(context.Background(), "acme", "widgets")
	_, e2 := f.Issue(context.Background(), "acme", "widgets", 1)
	_, e3 := f.BranchExists(context.Background(), "acme", "widgets", "main")
	_, e4 := f.DefaultBranchHead(context.Background(), "acme", "widgets")

	// Assert
	for i, err := range []error{e1, e2, e3, e4} {
		if !errors.Is(err, errInjected) {
			t.Fatalf("call %d: err = %v, want injected", i+1, err)
		}
	}
}

func TestZeroValueFakeIsEmpty(t *testing.T) {
	// Arrange
	var f github.FakeReader

	// Act
	_, instErr := f.InstallationForRepository(context.Background(), "a", "b")
	_, issueErr := f.Issue(context.Background(), "a", "b", 1)
	exists, branchErr := f.BranchExists(context.Background(), "a", "b", "c")
	_, headErr := f.DefaultBranchHead(context.Background(), "a", "b")

	// Assert
	if !errors.Is(instErr, github.ErrNotInstalled) || !errors.Is(issueErr, github.ErrIssueNotFound) ||
		exists || branchErr != nil || !errors.Is(headErr, github.ErrRepositoryNotFound) {
		t.Fatalf("zero value is not empty: %v %v %v %v %v", instErr, issueErr, exists, branchErr, headErr)
	}
}

// Property: the keys are injective over their parts, so two distinct
// repositories, issues or branches never collide in the fake's maps.
func TestKeysAreInjective(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		// Arrange
		name := rapid.StringMatching(`^[A-Za-z0-9._-]{1,12}$`)
		o1, r1, b1 := name.Draw(t, "o1"), name.Draw(t, "r1"), name.Draw(t, "b1")
		o2, r2, b2 := name.Draw(t, "o2"), name.Draw(t, "r2"), name.Draw(t, "b2")
		n1, n2 := rapid.Int64Range(1, 1<<40).Draw(t, "n1"), rapid.Int64Range(1, 1<<40).Draw(t, "n2")

		// Act
		sameRepo := github.RepositoryKey(o1, r1) == github.RepositoryKey(o2, r2)
		sameIssue := github.IssueKey(o1, r1, n1) == github.IssueKey(o2, r2, n2)
		sameBranch := github.BranchKey(o1, r1, b1) == github.BranchKey(o2, r2, b2)

		// Assert
		if sameRepo != (o1 == o2 && r1 == r2) {
			t.Fatalf("repository key collision: %s/%s vs %s/%s", o1, r1, o2, r2)
		}
		if sameIssue != (o1 == o2 && r1 == r2 && n1 == n2) {
			t.Fatalf("issue key collision: %s/%s#%d vs %s/%s#%d", o1, r1, n1, o2, r2, n2)
		}
		if sameBranch != (o1 == o2 && r1 == r2 && b1 == b2) {
			t.Fatalf("branch key collision")
		}
	})
}

func TestTargetRepoEvidenceMethods(t *testing.T) {
	ctx := context.Background()
	f := github.NewFakeReader()
	repo := "example-org/software-factory"
	ancestorSHA := "1111111111111111111111111111111111111111"
	desc := "506bd3774db39d98c37e0ae4b7c2312a1579b4ab"

	// Same commit is always an ancestor
	sameOK, err := f.CheckAncestry(ctx, repo, ancestorSHA, ancestorSHA)
	if err != nil || !sameOK {
		t.Fatalf("CheckAncestry same commit = %v, %v; want true, nil", sameOK, err)
	}

	// Distinct commit without entry in Ancestry returns false
	noOK, err := f.CheckAncestry(ctx, repo, ancestorSHA, desc)
	if err != nil || noOK {
		t.Fatalf("CheckAncestry absent = %v, %v; want false, nil", noOK, err)
	}

	// Populated ancestry returns true
	f.Ancestry[repo+":"+ancestorSHA+":"+desc] = true
	yesOK, err := f.CheckAncestry(ctx, repo, ancestorSHA, desc)
	if err != nil || !yesOK {
		t.Fatalf("CheckAncestry populated = %v, %v; want true, nil", yesOK, err)
	}

	// Config hash missing returns error
	_, err = f.GetConfigHash(ctx, repo, desc)
	if err == nil {
		t.Fatal("GetConfigHash missing want error, got nil")
	}

	// Populated config hash returns hash
	wantHash := "1111111111111111111111111111111111111111111111111111111111111111"
	f.ConfigHashes[repo+":"+desc] = wantHash
	gotHash, err := f.GetConfigHash(ctx, repo, desc)
	if err != nil || gotHash != wantHash {
		t.Fatalf("GetConfigHash = %q, %v; want %q, nil", gotHash, err, wantHash)
	}
}
