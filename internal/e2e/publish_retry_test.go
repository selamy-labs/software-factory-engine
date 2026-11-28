package e2e_test

import (
	"errors"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/github"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

var errPushInterrupted = errors.New("injected: push interrupted")

// F39 end to end: the real controller and the real launcher binary bring
// the fixture item to AWAITING_PUBLISH; the publisher's first pass writes
// the intent and its push is interrupted; the next pass completes the same
// intent. Exactly one push lands and one pull request exists.
func TestF39PublicationRetryEndToEnd(t *testing.T) {
	// Arrange: controller and worker only, until work awaits publication.
	w := newWorld(t, evidence)
	w.admit()
	w.awaitWorkPublication()
	w.gh.Errors[github.MethodPushFastForward] = errPushInterrupted

	// Act 1 / Assert 1: an intent exists, but the refused push never landed.
	_, firstErr := w.publisher().Pass(w.ctx)
	pending := w.assertInterruptedPublication(firstErr)

	// Act 2 / Assert 2: retry the same intent, landing one push and one PR.
	delete(w.gh.Errors, github.MethodPushFastForward)
	report, err := w.publisher().Pass(w.ctx)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	w.assertCompletedPublication(pending, report.Actions)
	w.assertOnePublishedPR()
	w.assertA1()

	// Continue the recovered publication through a real scripted critic.
	w.awaitReviewedPublication()
	w.assertA7(w.head())
}

func (w *world) awaitWorkPublication() {
	w.t.Helper()
	for n := 1; n <= maxSteps; n++ {
		_, claim, err := w.ctrl.Pass(w.ctx, itemName)
		if err != nil {
			w.t.Fatalf("step %d controller: %v", n, err)
		}
		if claim != nil && !claim.Parked {
			w.runJob(n, claim.JobID)
		}
		if w.item().GetState() == factoryv1.Item_STATE_AWAITING_PUBLISH {
			return
		}
		w.clock.advance(time.Minute)
	}
	w.t.Fatalf("the item never awaited publication within %d steps: %s", maxSteps, w.item().GetState())
}

func (w *world) assertInterruptedPublication(firstErr error) *factoryv1.PublishIntent {
	w.t.Helper()
	if firstErr == nil {
		w.t.Fatal("the interrupted push did not fail the pass")
	}
	intents := w.intents()
	if len(intents) != 1 || intents[0].GetState() != factoryv1.PublishIntent_STATE_PENDING || w.item().GetState() != factoryv1.Item_STATE_PUBLISHING {
		w.t.Fatalf("after the interrupted push: %s, intents %v", w.item().GetState(), intents)
	}
	if n := len(w.gh.History(owner, repo, branch)); n != 0 {
		w.t.Fatalf("a push landed although it was refused: %d", n)
	}
	return intents[0]
}

func (w *world) assertCompletedPublication(pending *factoryv1.PublishIntent, actions []string) {
	w.t.Helper()
	item, intents := w.item(), w.intents()
	if item.GetState() != factoryv1.Item_STATE_PUBLISHED || len(intents) != 1 || intents[0].GetState() != factoryv1.PublishIntent_STATE_COMPLETED {
		w.t.Fatalf("after the retry: %s, intents %v: %v", item.GetState(), intents, actions)
	}
	if intents[0].GetOldSha() != pending.GetOldSha() || intents[0].GetNewSha() != pending.GetNewSha() {
		w.t.Fatalf("the retry did not complete the same intent: %v then %v", pending, intents[0])
	}
	if h := w.gh.History(owner, repo, branch); len(h) != 1 || w.head() != intents[0].GetNewSha() {
		w.t.Fatalf("pushes %d head %q, want 1 and %s", len(h), w.head(), intents[0].GetNewSha())
	}
}

func (w *world) assertOnePublishedPR() {
	w.t.Helper()
	item := w.item()
	if item.GetPullRequest() == 0 {
		w.t.Fatal("no pull request after the retry")
	}
	if _, _, _, _, ok := w.gh.PR(owner, repo, item.GetPullRequest()+1); ok {
		w.t.Fatalf("a second pull request exists (first is #%d)", item.GetPullRequest())
	}
}

func (w *world) awaitReviewedPublication() {
	w.t.Helper()
	for n := 1; n <= maxSteps; n++ {
		w.step(maxSteps + n)
		if w.item().GetState() == factoryv1.Item_STATE_READY {
			break
		}
	}
	if got := w.item(); got.GetState() != factoryv1.Item_STATE_READY || got.GetReadySha() != w.head() {
		w.t.Fatalf("retry never reached READY at head: %s %q", got.GetState(), got.GetReadySha())
	}
}
