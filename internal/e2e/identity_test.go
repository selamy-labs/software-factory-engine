package e2e_test

import (
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func TestTenantIdentityThroughSignedRequestWorkerPublisherAndCritic(t *testing.T) {
	w := newWorld(t, evidence)
	want := publisher.CommitIdentity{Name: "Approved Test Bot", Email: "approved@example.invalid"}
	w.policy.CommitAuthor = want
	w.policy.CoAuthoredBy = "Example Partner Assistant"
	w.ctrl.Preparer.Task.Tenants = controller.TenantDir(w.tenantsDir())
	w.admit()
	for n := 1; n <= maxSteps; n++ {
		w.step(n)
		if w.item().GetState() == factoryv1.Item_STATE_READY {
			break
		}
	}
	if w.item().GetState() != factoryv1.Item_STATE_READY {
		t.Fatalf("not ready: %s", w.item().GetState())
	}
	commit, err := object.GetCommit(w.objects, plumbing.NewHash(w.head()))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []object.Signature{commit.Author, commit.Committer} {
		if s.Name != want.Name || s.Email != want.Email {
			t.Fatalf("wrong signature: %+v", s)
		}
	}
	w.assertA7(w.head())
}
