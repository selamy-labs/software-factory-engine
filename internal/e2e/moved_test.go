package e2e_test

import (
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/selamy-labs/software-factory-engine/internal/github"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// externalPush moves the item's branch to a commit on the current head
// that the factory did not publish (an operator push with a ruleset
// bypass) and returns it.
func (w *world) externalPush() string {
	w.t.Helper()
	objs := w.gh.Objects(owner, repo)
	head := plumbing.NewHash(w.head())
	hc, err := object.GetCommit(objs, head)
	if err != nil {
		w.t.Fatal(err)
	}
	ext, err := github.WriteCommit(objs, hc.TreeHash, []plumbing.Hash{head}, "operator fixup\n")
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.gh.MoveBranch(owner, repo, branch, ext.String(), true); err != nil {
		w.t.Fatal(err)
	}
	return ext.String()
}

// assertParkedOnMove: the item parked EXTERNAL_BRANCH_MOVEMENT with
// ready_sha cleared, its PR a draft at the moved head, the slot and every
// job released, and the attempts recorded before the move are all it has:
// no paid attempt was claimed on a parent P2 would reject.
func (w *world) assertParkedOnMove(ext string, attempts int) {
	w.t.Helper()
	item := w.item()
	for _, a := range item.GetAttempts()[attempts:] {
		w.t.Errorf("attempt after the move: epoch %d %s parent %s %s %q", a.GetEpoch(), a.GetKind(), a.GetParentSha(), a.GetOutcome(), a.GetReason())
	}
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT || item.GetReadySha() != "" {
		w.t.Fatalf("after the external push: %s %s ready_sha %q", item.GetState(), item.GetParkedReason(), item.GetReadySha())
	}
	pr, err := w.gh.PRState(w.ctx, owner, repo, item.GetPullRequest())
	if err != nil {
		w.t.Fatal(err)
	}
	if !pr.Open || !pr.Draft || pr.HeadSHA != ext {
		w.t.Fatalf("pull request after the park: %+v", pr)
	}
	if pilot := w.pilot(); pilot.GetSlot() != nil || len(w.jobs.All()) != 0 {
		w.t.Fatalf("slot %+v jobs %v after the park", pilot.GetSlot(), w.jobs.All())
	}
}

// TestExternalPushWhileReadyParksWithoutAnotherAttempt (round-5 review,
// S1): the head moves outside the factory while the item is READY. The
// item does not return to ADMITTED, where each work attempt would be
// rendered on ready_sha and rejected at P2 until ATTEMPT_CAP; it parks
// EXTERNAL_BRANCH_MOVEMENT, and further schedule ticks claim nothing.
func TestExternalPushWhileReadyParksWithoutAnotherAttempt(t *testing.T) {
	// Arrange: the fixture item READY at the head.
	w := newWorld(t, evidence)
	w.admit()
	n := 1
	for ; n <= maxSteps; n++ {
		w.step(n)
		if item := w.item(); item.GetState() == factoryv1.Item_STATE_READY && item.GetReadySha() == w.head() {
			break
		}
	}
	if st := w.item().GetState(); st != factoryv1.Item_STATE_READY {
		t.Fatalf("fixture not READY within %d steps: %s", maxSteps, st)
	}
	attempts := len(w.item().GetAttempts())

	// Act: the operator pushes; schedule ticks well past the transition.
	ext := w.externalPush()
	for i := 1; i <= 10; i++ {
		w.step(n + i)
	}

	// Assert
	w.assertParkedOnMove(ext, attempts)
}

// TestExternalPushDuringReviewParksWithoutAnotherAttempt (round-5 review,
// S1): the head moves outside the factory while the critic's review
// attempt runs. Once the attempt is terminal its receipt is recorded but
// not applied (I13), and the item parks EXTERNAL_BRANCH_MOVEMENT instead
// of returning to ADMITTED; further schedule ticks claim nothing.
func TestExternalPushDuringReviewParksWithoutAnotherAttempt(t *testing.T) {
	// Arrange: the fixture item REVIEWING after CI success on its head.
	w := newWorld(t, evidence)
	w.admit()
	n := 1
	for ; n <= maxSteps && w.item().GetState() != factoryv1.Item_STATE_REVIEWING; n++ {
		w.step(n)
	}
	if st := w.item().GetState(); st != factoryv1.Item_STATE_REVIEWING {
		t.Fatalf("fixture not REVIEWING within %d steps: %s", maxSteps, st)
	}

	// Act: the controller claims the review; the operator pushes while
	// the review job runs; schedule ticks well past the transition.
	claim, err := w.ctrl.Claim(w.ctx)
	if err != nil || claim == nil || claim.Kind != factoryv1.Attempt_KIND_REVIEW {
		t.Fatalf("review claim %+v: %v", claim, err)
	}
	attempts := len(w.item().GetAttempts())
	ext := w.externalPush()
	w.runJob(n, claim.JobID)
	for i := 1; i <= 10; i++ {
		w.step(n + i)
	}

	// Assert: the review attempt is the last attempt and it succeeded.
	item := w.item()
	last := item.GetAttempts()[len(item.GetAttempts())-1]
	if last.GetEpoch() != claim.Epoch || last.GetOutcome() != factoryv1.Attempt_OUTCOME_SUCCEEDED {
		t.Fatalf("review attempt %+v, want epoch %d SUCCEEDED", last, claim.Epoch)
	}
	w.assertParkedOnMove(ext, attempts)
}
