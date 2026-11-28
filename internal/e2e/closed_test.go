package e2e_test

import (
	"slices"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// TestClosedReadyPRParksAndFreesCapacity: closing the ready PR without a
// merge is the operator's non-merge exit (contracts/publication.md,
// *Readiness and merge*). While the fixture item is READY with ready_sha a
// second issue is refused CAPACITY (one active item, K = 1); once its PR is
// closed unmerged the next publisher pass parks it (PARKED_REASON_PR_CLOSED,
// ready_sha cleared) and the second issue is admitted, replacing the active
// item: the T032 path after a fixture that is not merged.
func TestClosedReadyPRParksAndFreesCapacity(t *testing.T) {
	// Arrange: the fixture item READY at the head; a second open issue.
	w := newWorld(t, evidence)
	w.admit()
	for n := 1; n <= maxSteps; n++ {
		w.step(n)
		if item := w.item(); item.GetState() == factoryv1.Item_STATE_READY && item.GetReadySha() == w.head() {
			break
		}
	}
	if item := w.item(); item.GetState() != factoryv1.Item_STATE_READY {
		t.Fatalf("fixture not READY within %d steps: %s", maxSteps, item.GetState())
	}
	const next = issueNo + 1
	w.reader.Issues[github.IssueKey(owner, repo, next)] = github.Issue{
		Number: next, State: github.IssueStateOpen, Title: "The real issue", Body: issueBody, Labels: []string{optIn},
	}
	refused, _, err := w.intakeAdmit(next, "e2e-refused")
	if err != nil || refused.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED ||
		!slices.Contains(refused.GetReasons(), factoryv1.RejectionReason_REJECTION_REASON_CAPACITY) {
		t.Fatalf("admission while READY: %v (%v), want CAPACITY", refused, err)
	}

	// Act: the operator closes the PR without merging; one schedule tick.
	if err := w.gh.ClosePR(owner, repo, w.item().GetPullRequest()); err != nil {
		t.Fatal(err)
	}
	w.step(200)
	decision, admitted, err := w.intakeAdmit(next, "e2e-real")

	// Assert
	item := w.item()
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_PR_CLOSED || item.GetReadySha() != "" {
		t.Fatalf("after close: %s %s ready_sha %q", item.GetState(), item.GetParkedReason(), item.GetReadySha())
	}
	if err != nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || admitted.GetName() != "items/e2e-real" {
		t.Fatalf("admission after close: %v item %v (%v)", decision, admitted, err)
	}
	if active := w.pilot().GetActiveItem(); active != "items/e2e-real" {
		t.Fatalf("active_item %q, want items/e2e-real", active)
	}
	if len(w.jobs.All()) != 0 {
		t.Fatalf("A5: jobs left after the park: %v", w.jobs.All())
	}
}

// TestPRClosedDuringAReviewParksAndFreesTheSlot: the operator closes the
// PR unmerged while the critic's review attempt runs (round-3 Blocker 1).
// The publisher pass during the attempt waits; the next controller
// observe records the review SUCCEEDED, which leaves the item in
// REVIEW_RUNNING with the slot released; the publisher then parks it
// PR_CLOSED instead of leaving it in REVIEW_RUNNING forever, so no slot,
// job or active item stays held and the next issue is admitted.
func TestPRClosedDuringAReviewParksAndFreesTheSlot(t *testing.T) {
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

	// Act: the controller claims the review; the operator closes the PR
	// while the review job runs; a publisher pass; then schedule ticks.
	claim, err := w.ctrl.Claim(w.ctx)
	if err != nil || claim == nil || claim.Kind != factoryv1.Attempt_KIND_REVIEW {
		t.Fatalf("review claim %+v: %v", claim, err)
	}
	if err := w.gh.ClosePR(owner, repo, w.item().GetPullRequest()); err != nil {
		t.Fatal(err)
	}
	w.runJob(n, claim.JobID)
	during, err := w.publisher().Pass(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		w.step(n + i)
	}

	// Assert
	if during.State != factoryv1.Item_STATE_REVIEW_RUNNING {
		t.Fatalf("publisher during the live review: %s %v", during.State, during.Actions)
	}
	item := w.item()
	last := item.GetAttempts()[len(item.GetAttempts())-1]
	if last.GetEpoch() != claim.Epoch || last.GetOutcome() != factoryv1.Attempt_OUTCOME_SUCCEEDED {
		t.Fatalf("review attempt %+v, want epoch %d SUCCEEDED", last, claim.Epoch)
	}
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_PR_CLOSED {
		t.Fatalf("after the review settled: %s %s", item.GetState(), item.GetParkedReason())
	}
	if pilot := w.pilot(); pilot.GetSlot() != nil || len(w.jobs.All()) != 0 {
		t.Fatalf("slot %+v jobs %v after the park", pilot.GetSlot(), w.jobs.All())
	}
	const next = issueNo + 1
	w.reader.Issues[github.IssueKey(owner, repo, next)] = github.Issue{
		Number: next, State: github.IssueStateOpen, Title: "The real issue", Body: issueBody, Labels: []string{optIn},
	}
	decision, _, err := w.intakeAdmit(next, "e2e-next")
	if err != nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED {
		t.Fatalf("admission after the park: %v (%v)", decision, err)
	}
}

// TestPRClosedDuringAWorkAttemptParksAfterItSettles: the same through a
// remediation work attempt (RUNNING, with a PR). The publisher waits
// while the attempt is live; the controller's observe settles it into
// AWAITING_PUBLISH, and the publisher parks the item PR_CLOSED on that
// pass instead of publishing to the closed PR.
func TestPRClosedDuringAWorkAttemptParksAfterItSettles(t *testing.T) {
	// Arrange: an item REMEDIATING (its PR open, the critic's findings
	// pending).
	w := newWorld(t, "docs/")
	w.admit()
	n := 1
	for ; n <= maxSteps && w.item().GetState() != factoryv1.Item_STATE_REMEDIATING; n++ {
		w.step(n)
	}
	if st := w.item().GetState(); st != factoryv1.Item_STATE_REMEDIATING {
		t.Fatalf("not REMEDIATING within %d steps: %s", maxSteps, st)
	}
	head := w.head()

	// Act: the controller claims the remediation; the operator closes the
	// PR while it runs; a publisher pass; then schedule ticks.
	claim, err := w.ctrl.Claim(w.ctx)
	if err != nil || claim == nil || claim.Kind != factoryv1.Attempt_KIND_WORK {
		t.Fatalf("work claim %+v: %v", claim, err)
	}
	if err := w.gh.ClosePR(owner, repo, w.item().GetPullRequest()); err != nil {
		t.Fatal(err)
	}
	w.runJob(n, claim.JobID)
	during, err := w.publisher().Pass(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		w.step(n + i)
	}

	// Assert
	if during.State != factoryv1.Item_STATE_RUNNING {
		t.Fatalf("publisher during the live work attempt: %s %v", during.State, during.Actions)
	}
	item := w.item()
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_PR_CLOSED {
		t.Fatalf("after the work attempt settled: %s %s", item.GetState(), item.GetParkedReason())
	}
	if w.head() != head {
		t.Fatalf("published to a closed PR: head %s, was %s", w.head(), head)
	}
	if pilot := w.pilot(); pilot.GetSlot() != nil || len(w.jobs.All()) != 0 {
		t.Fatalf("slot %+v jobs %v after the park", pilot.GetSlot(), w.jobs.All())
	}
}

// TestPRClosedDuringAFailingWorkAttemptParksWithoutAnotherClaim: the
// operator closes the PR while a remediation work attempt runs, and the
// attempt fails (round-4 review, S2). The controller pass that settles it
// returns the item to ADMITTED and claims nothing (controller.Pass), so
// the publisher's pass parks it PR_CLOSED before any further paid attempt
// is claimed for the closed PR.
func TestPRClosedDuringAFailingWorkAttemptParksWithoutAnotherClaim(t *testing.T) {
	// Arrange: an item REMEDIATING; the controller claims the remediation.
	w := newWorld(t, "docs/")
	w.admit()
	n := 1
	for ; n <= maxSteps && w.item().GetState() != factoryv1.Item_STATE_REMEDIATING; n++ {
		w.step(n)
	}
	if st := w.item().GetState(); st != factoryv1.Item_STATE_REMEDIATING {
		t.Fatalf("not REMEDIATING within %d steps: %s", maxSteps, st)
	}
	claim, err := w.ctrl.Claim(w.ctx)
	if err != nil || claim == nil || claim.Kind != factoryv1.Attempt_KIND_WORK {
		t.Fatalf("work claim %+v: %v", claim, err)
	}
	attempts := len(w.item().GetAttempts())

	// Act: the operator closes the PR; the job fails; schedule ticks.
	if err := w.gh.ClosePR(owner, repo, w.item().GetPullRequest()); err != nil {
		t.Fatal(err)
	}
	w.jobs.SetState(claim.JobID, batch.StateFailed, "exit 1")
	for i := 1; i <= 3; i++ {
		w.step(n + i)
	}

	// Assert
	item := w.item()
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_PR_CLOSED {
		t.Fatalf("after the failed attempt: %s %s (%v)", item.GetState(), item.GetParkedReason(), w.states)
	}
	last := item.GetAttempts()[len(item.GetAttempts())-1]
	if len(item.GetAttempts()) != attempts || last.GetEpoch() != claim.Epoch || last.GetOutcome() == factoryv1.Attempt_OUTCOME_SUCCEEDED {
		t.Fatalf("attempts %d (was %d), last %+v: another attempt was claimed for the closed PR", len(item.GetAttempts()), attempts, last)
	}
	if pilot := w.pilot(); pilot.GetSlot() != nil || len(w.jobs.All()) != 0 {
		t.Fatalf("slot %+v jobs %v after the park", pilot.GetSlot(), w.jobs.All())
	}
}
