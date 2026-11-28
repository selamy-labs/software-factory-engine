package publisher_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/publisher"
)

// The checked-in example-org policy (D1, decided by Patrick 2026-11-03) parses
// and names the exact bot commit author; its decided status is true, and an
// empty or blank author fails validation.
func TestSelamyLabsPolicyIsDecidedAsChosen(t *testing.T) {
	// Arrange
	dir := t.TempDir()
	checked := readRunfile(t, "infra/profiles/tenants/example-org.json")
	if err := os.WriteFile(filepath.Join(dir, "example-org.json"), checked, 0o600); err != nil {
		t.Fatal(err)
	}
	policies := publisher.DirPolicies{Dir: dir}

	// Act
	pol, err := policies.Policy(context.Background(), "example-org")
	decided, derr := policies.Decided(context.Background(), "example-org")

	// Assert
	if err != nil || derr != nil || !decided {
		t.Fatalf("policy %v (%v); decided %v (%v); want decided policy for example-org", pol, err, decided, derr)
	}
	wantAuthor := publisher.CommitIdentity{
		Name:  "example-publisher[bot]",
		Email: "100000+example-publisher[bot]@users.noreply.github.com",
	}
	if pol.CommitAuthor != wantAuthor {
		t.Fatalf("commit_author %+v, want %+v", pol.CommitAuthor, wantAuthor)
	}

	// Empty commit author must fail validation (report undecided)
	emptyAuthor := pol
	emptyAuthor.CommitAuthor = publisher.CommitIdentity{}
	if !emptyAuthor.Undecided() {
		t.Fatal("empty commit_author must fail validation (report undecided)")
	}

	// Blank name or email must fail validation (report undecided)
	blankName := pol
	blankName.CommitAuthor = publisher.CommitIdentity{Name: "", Email: wantAuthor.Email}
	if !blankName.Undecided() {
		t.Fatal("blank commit_author name must fail validation (report undecided)")
	}

	blankEmail := pol
	blankEmail.CommitAuthor = publisher.CommitIdentity{Name: wantAuthor.Name, Email: ""}
	if !blankEmail.Undecided() {
		t.Fatal("blank commit_author email must fail validation (report undecided)")
	}

	switch {
	case pol.Owner != "example-org" || pol.PublisherApp != "example-publisher":
		t.Fatalf("owner %q app %q", pol.Owner, pol.PublisherApp)
	case pol.CoAuthoredBy != "Example Factory Assistant" || pol.CriticCommentIdentity != "example-critic":
		t.Fatalf("identities %q %q", pol.CoAuthoredBy, pol.CriticCommentIdentity)
	case len(pol.Policy.OperatorAccounts) != 1 || pol.Policy.OperatorAccounts[0] != "example-operator":
		t.Fatalf("operators %v", pol.Policy.OperatorAccounts)
	case pol.Policy.CICheckName != "example-org-ci" || pol.Policy.CIAppID != 123456:
		t.Fatalf("ci %q %d", pol.Policy.CICheckName, pol.Policy.CIAppID)
	case pol.BillingSecret.Secret != "example-model-parent":
		t.Fatalf("billing %q", pol.BillingSecret.Secret)
	case !slices.Equal(pol.CommitTrailers, []string{"Factory-Item", "Factory-Attempt", "Co-Authored-By"}):
		t.Fatalf("trailers %v", pol.CommitTrailers)
	}
}
