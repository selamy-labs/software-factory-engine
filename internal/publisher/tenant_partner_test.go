package publisher_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/publisher"
)

// The checked-in example-partner policy parses and
// names the identities the human chose; its commit author is blank because
// the fixture deliberately omits it, so the tenant is undecided for exactly that
// reason and the publisher refuses it until the value is set.
func TestPartnerPolicyIsDecidedAsChosen(t *testing.T) {
	// Arrange
	dir := t.TempDir()
	checked := readRunfile(t, "infra/profiles/tenants/example-partner.json")
	if err := os.WriteFile(filepath.Join(dir, "example-partner.json"), checked, 0o600); err != nil {
		t.Fatal(err)
	}
	policies := publisher.DirPolicies{Dir: dir}

	// Act
	pol, err := policies.Policy(context.Background(), "example-partner")
	decided, derr := policies.Decided(context.Background(), "example-partner")

	// Assert
	if err != nil || derr != nil || decided {
		t.Fatalf("policy %v (%v); decided %v (%v); want undecided while the commit author is missing", pol, err, decided, derr)
	}
	if pol.CommitAuthor != (publisher.CommitIdentity{}) {
		t.Fatalf("unexpected configured commit author: %+v", pol.CommitAuthor)
	}
	withAuthor := pol
	withAuthor.CommitAuthor = publisher.CommitIdentity{Name: "Decided Bot", Email: "bot@example.invalid"}
	if withAuthor.Undecided() {
		t.Fatal("the commit author is not the only undecided field")
	}
	switch {
	case pol.Owner != "example-partner" || pol.PublisherApp != "example-publisher":
		t.Fatalf("owner %q app %q", pol.Owner, pol.PublisherApp)
	case pol.CoAuthoredBy != "Example Partner Assistant" || pol.CriticCommentIdentity != "example-critic":
		t.Fatalf("identities %q %q", pol.CoAuthoredBy, pol.CriticCommentIdentity)
	case len(pol.Policy.OperatorAccounts) != 1 || pol.Policy.OperatorAccounts[0] != "example-operator":
		t.Fatalf("operators %v", pol.Policy.OperatorAccounts)
	case pol.Policy.CICheckName != "example-partner-ci" || pol.Policy.CIAppID != 123456:
		t.Fatalf("ci %q %d", pol.Policy.CICheckName, pol.Policy.CIAppID)
	case pol.BillingSecret.Secret != "example-model-parent":
		t.Fatalf("billing %q", pol.BillingSecret.Secret)
	case !slices.Equal(pol.CommitTrailers, []string{"Factory-Item", "Factory-Attempt", "Co-Authored-By"}):
		t.Fatalf("trailers %v", pol.CommitTrailers)
	}
}
