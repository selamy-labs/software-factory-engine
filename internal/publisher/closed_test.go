package publisher_test

import (
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Blocker 1 (round 2): a READY item whose pull request is closed without a
// merge parks with PARKED_REASON_PR_CLOSED and ready_sha cleared, so it no
// longer holds K or the active item; the parked item is left alone after.
func TestClosedUnmergedPRParksAReadyItem(t *testing.T) {
	// Arrange
	f := newFixture(t)
	c1 := f.publishFirst()
	f.toReady(2, c1)
	if err := f.gh.ClosePR(owner, repo, f.item().GetPullRequest()); err != nil {
		t.Fatal(err)
	}

	// Act
	f.pass("closed")
	f.pass("again")

	// Assert
	item := f.item()
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_PR_CLOSED || item.GetReadySha() != "" {
		t.Fatalf("after close: %s %s ready_sha %q", item.GetState(), item.GetParkedReason(), item.GetReadySha())
	}
}

// A PR closed while the item waits for CI (PUBLISHED) parks it too.
func TestClosedUnmergedPRParksAPublishedItem(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.publishFirst()
	if err := f.gh.ClosePR(owner, repo, f.item().GetPullRequest()); err != nil {
		t.Fatal(err)
	}

	// Act
	f.pass("closed-published")

	// Assert
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_PR_CLOSED {
		t.Fatalf("PUBLISHED after close: %s %s", item.GetState(), item.GetParkedReason())
	}
}

// Blocker 1 (round 3): a PR closed unmerged while the review attempt runs.
// While the attempt is live the publisher leaves the item alone (the
// controller owns it); once the controller records the review SUCCEEDED,
// which leaves the item in REVIEW_RUNNING with the slot released, the
// receipt is recorded but never applied to the closed PR, and the item
// parks PR_CLOSED instead of staying in REVIEW_RUNNING forever.
func TestPRClosedDuringAReviewParksOnceTheReviewSettles(t *testing.T) {
	// Arrange: CI success, then the controller's claim of a review attempt.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(2, c1.String())
	live := f.item()
	live.GetAttempts()[len(live.GetAttempts())-1].Outcome = factoryv1.Attempt_OUTCOME_UNSPECIFIED
	f.write(itemName, live)
	if err := f.gh.ClosePR(owner, repo, live.GetPullRequest()); err != nil {
		t.Fatal(err)
	}

	// Act: a pass while the attempt is live; the controller records the
	// review SUCCEEDED and the critic's receipt exists; more passes.
	during := f.pass("during")
	settled := f.item()
	settled.GetAttempts()[len(settled.GetAttempts())-1].Outcome = factoryv1.Attempt_OUTCOME_SUCCEEDED
	f.write(itemName, settled)
	f.receipt(2, c1.String())
	for _, id := range []string{"after-1", "after-2", "after-3"} {
		f.pass(id)
	}

	// Assert
	if during.State != factoryv1.Item_STATE_REVIEW_RUNNING || len(during.Actions) == 0 {
		t.Fatalf("live review after close: %s %v", during.State, during.Actions)
	}
	item := f.item()
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_PR_CLOSED || item.GetReadySha() != "" {
		t.Fatalf("after the review settled: %s %s ready_sha %q", item.GetState(), item.GetParkedReason(), item.GetReadySha())
	}
	if pr, _ := f.gh.PRState(f.ctx, owner, repo, item.GetPullRequest()); pr.Open {
		t.Fatalf("closed PR touched: %+v", pr)
	}
}

// A pull request merged outside the factory is closed but merged: GitHub's
// merged flag keeps it from being parked as closed, and nothing is merged
// or recorded by the factory.
func TestMergedPRIsNotParkedAsClosed(t *testing.T) {
	// Arrange
	f := newFixture(t)
	c1 := f.publishFirst()
	f.toReady(2, c1)
	if _, err := f.gh.SquashMerge(f.ctx, owner, repo, f.item().GetPullRequest(), c1.String()); err != nil {
		t.Fatal(err)
	}

	// Act
	f.pass("merged-outside")

	// Assert
	item := f.item()
	pr, _ := f.gh.PRState(f.ctx, owner, repo, item.GetPullRequest())
	if item.GetState() != factoryv1.Item_STATE_READY || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED || !pr.Merged {
		t.Fatalf("after an outside merge: %s %s merged=%v", item.GetState(), item.GetParkedReason(), pr.Merged)
	}
	if _, _, err := f.state.Get(f.ctx, publisher.MergeName(itemName)); err == nil {
		t.Fatal("a merge the factory did not make was recorded")
	}
}

// The head moves (an external commit with CI success) while a review
// attempt runs. Once the attempt is terminal its receipt, a fact about
// reviewed_sha, is recorded but never applied to the new head (I13), and
// the publisher's next pass parks the item EXTERNAL_BRANCH_MOVEMENT the
// way READY handles a moved head, instead of leaving it in REVIEW_RUNNING
// forever (round-4 review, S1) or returning it to ADMITTED, where work
// attempts rendered on reviewed_sha would fail P2 (round-5 review, S1).
func TestHeadMovedDuringAReviewParksTheItem(t *testing.T) {
	// Arrange
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(2, c1.String())
	f.receipt(2, c1.String())
	ext := f.externalMove()
	f.ci(ext.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)

	// Act
	var states []factoryv1.Item_State
	for _, id := range []string{"a", "b", "c"} {
		states = append(states, f.pass(id).State)
	}

	// Assert
	item := f.item()
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetReadySha() != "" || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT {
		t.Fatalf("after the head moved during review: %s ready_sha %q %s (passes %v)", item.GetState(), item.GetReadySha(), item.GetParkedReason(), states)
	}
	pr, err := f.gh.PRState(f.ctx, owner, repo, item.GetPullRequest())
	if err != nil {
		t.Fatal(err)
	}
	if !pr.Open || !pr.Draft || pr.HeadSHA != ext.String() {
		t.Fatalf("pull request after the head moved: %+v", pr)
	}
	if r, err := review.Load(f.ctx, f.state, itemName, 2); err != nil || r.GetReviewedSha() != c1.String() {
		t.Fatalf("receipt for the reviewed head: %v %v", r, err)
	}
}

// A stale pulls-API head (GitHub's synchronize lagging the branch ref) never
// parks a good item: the branch is re-read before the terminal park, the
// pass waits, and the receipt applies once the view catches up.
func TestStalePullRequestHeadDoesNotParkTheItem(t *testing.T) {
	// Arrange
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(2, c1.String())
	f.receipt(2, c1.String())
	number := f.item().GetPullRequest()
	stale := strings.Repeat("e", 40)
	if err := f.gh.SetStalePRHead(owner, repo, number, stale); err != nil {
		t.Fatal(err)
	}

	// Act
	waiting := f.pass("stale")
	if err := f.gh.SetStalePRHead(owner, repo, number, ""); err != nil {
		t.Fatal(err)
	}
	caughtUp := f.pass("synced")

	// Assert
	if waiting.State != factoryv1.Item_STATE_REVIEW_RUNNING {
		t.Fatalf("with a stale pull request head: %s, want REVIEW_RUNNING", waiting.State)
	}
	if caughtUp.State != factoryv1.Item_STATE_READY || f.item().GetReadySha() != c1.String() {
		t.Fatalf("after the view caught up: %s ready_sha %q", caughtUp.State, f.item().GetReadySha())
	}
}

// The same holds for a READY item: a stale head keeps it READY.
func TestStalePullRequestHeadKeepsAReadyItem(t *testing.T) {
	// Arrange
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(2, c1.String())
	f.receipt(2, c1.String())
	f.pass("ready")
	if f.item().GetState() != factoryv1.Item_STATE_READY {
		t.Fatalf("setup: %s", f.item().GetState())
	}
	number := f.item().GetPullRequest()
	if err := f.gh.SetStalePRHead(owner, repo, number, strings.Repeat("e", 40)); err != nil {
		t.Fatal(err)
	}

	// Act: the globals read the same stale view, so they are asserted only
	// once it has caught up.
	err := f.passErr("stale")
	stale := f.item()
	if clearErr := f.gh.SetStalePRHead(owner, repo, number, ""); clearErr != nil {
		t.Fatal(clearErr)
	}
	f.pass("synced")

	// Assert
	if err != nil || stale.GetState() != factoryv1.Item_STATE_READY || stale.GetReadySha() != c1.String() {
		t.Fatalf("READY with a stale head: %s ready_sha %q %s (%v)", stale.GetState(), stale.GetReadySha(), stale.GetParkedReason(), err)
	}
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_READY || item.GetReadySha() != c1.String() {
		t.Fatalf("after the view caught up: %s ready_sha %q", item.GetState(), item.GetReadySha())
	}
}
