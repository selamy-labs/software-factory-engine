package publisher_test

import (
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// F39: the intent is durable and the push is interrupted; the next pass
// retries the same intent. Across both passes exactly one push lands and
// exactly one pull request exists.
func TestF39PublicationRetriedAfterAPartialPush(t *testing.T) {
	// Arrange: a publishable attempt whose first push will be refused.
	f := newFixture(t)
	c := f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	owner, repo, err := publisher.SplitRepository(repository)
	if err != nil {
		t.Fatal(err)
	}
	f.gh.Errors[github.MethodPushFastForward] = errInjected

	// Act 1 / Assert 1: durable intent, with no landed push.
	pending := f.assertInterruptedPublication(f.passErr("interrupted push"), owner, repo)

	// Act 2 / Assert 2: same intent completed, one push and one PR.
	delete(f.gh.Errors, github.MethodPushFastForward)
	report := f.pass("retry")
	f.assertCompletedPublication(pending, report.Actions)
	f.assertOnePublishedPR(owner, repo, c.String())
}

func (f *fixture) assertInterruptedPublication(firstErr error, owner, repo string) *factoryv1.PublishIntent {
	f.t.Helper()
	if firstErr == nil {
		f.t.Fatal("the interrupted push did not fail the pass")
	}
	item, intents := f.item(), f.intents()
	if item.GetState() != factoryv1.Item_STATE_PUBLISHING || len(intents) != 1 || intents[1].GetState() != factoryv1.PublishIntent_STATE_PENDING {
		f.t.Fatalf("after the interrupted push: %s, intents %v", item.GetState(), intents)
	}
	if n := len(f.gh.History(owner, repo, item.GetBranch())); n != 0 || f.head() != "" {
		f.t.Fatalf("a push landed although it was refused: history %d head %q", n, f.head())
	}
	return intents[1]
}

func (f *fixture) assertCompletedPublication(pending *factoryv1.PublishIntent, actions []string) {
	f.t.Helper()
	item, intents := f.item(), f.intents()
	if item.GetState() != factoryv1.Item_STATE_PUBLISHED || len(intents) != 1 {
		f.t.Fatalf("after the retry: %s, intents %d: %v", item.GetState(), len(intents), actions)
	}
	done := intents[1]
	if done.GetState() != factoryv1.PublishIntent_STATE_COMPLETED || done.GetOldSha() != pending.GetOldSha() || done.GetNewSha() != pending.GetNewSha() {
		f.t.Fatalf("the retry did not complete the same intent: before %v after %v", pending, done)
	}
}

func (f *fixture) assertOnePublishedPR(owner, repo, head string) {
	f.t.Helper()
	item := f.item()
	if n := len(f.gh.History(owner, repo, item.GetBranch())); n != 1 || f.head() != head {
		f.t.Fatalf("pushes landed: %d, head %q, want 1 and %s", n, f.head(), head)
	}
	if item.GetPullRequest() == 0 {
		f.t.Fatal("no pull request after the retry")
	}
	if _, _, _, _, ok := f.gh.PR(owner, repo, item.GetPullRequest()+1); ok {
		f.t.Fatalf("a second pull request exists after the retry (first is #%d)", item.GetPullRequest())
	}
}

// F40, the clause T052's tests do not state literally: after the manifest
// is deleted and re-created with the same bytes, a latest read returns a
// higher generation than the one the controller bound, and the pass
// refuses the attempt without reading that replacement.
func TestF40RecreatedManifestHasAHigherGenerationAndIsRefused(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	name := credentials.ManifestObject("item-a", 1)
	bound := f.item().GetAttempts()[0].GetManifest().GetGeneration()
	latest := f.recreateManifest(name, bound)

	// Act
	f.pass("recreated")

	// Assert
	if latest <= bound {
		t.Fatalf("re-created generation %d is not above the bound %d", latest, bound)
	}
	a := f.item().GetAttempts()[0]
	if a.GetOutcome() != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE || !strings.HasPrefix(a.GetReason(), string(publisher.ReasonManifestReplaced)) {
		t.Fatalf("attempt %v", a)
	}
	if len(f.intents()) != 0 || f.head() != "" {
		t.Fatalf("published from a re-created manifest: intents %d head %q", len(f.intents()), f.head())
	}
}

// recreateManifest returns the observed generation after deleting and writing
// the exact bound bytes again; it never substitutes a read in publisher logic.
func (f *fixture) recreateManifest(name string, bound int64) int64 {
	f.t.Helper()
	data, gen, err := f.artifacts.Get(f.ctx, name)
	if err != nil || gen != bound {
		f.t.Fatalf("bound generation %d, live %d (%v)", bound, gen, err)
	}
	if err := f.artifacts.Delete(f.ctx, name, 0); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.artifacts.Put(f.ctx, name, data, 0); err != nil {
		f.t.Fatal(err)
	}
	_, latest, err := f.artifacts.Get(f.ctx, name)
	if err != nil {
		f.t.Fatal(err)
	}
	return latest
}
