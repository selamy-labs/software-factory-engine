package publisher_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func interruptedBeforeIntent(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "candidate\n"}}))
	f.state.beforePut = func(name string) error {
		if strings.HasSuffix(name, "/intents/1") {
			return errors.New("crash before intent")
		}
		return nil
	}
	if err := f.passErr("before"); err == nil {
		t.Fatal("expected interruption")
	}
	f.state.beforePut = nil
	assertNoNewIntent(t, f)
	return f
}

func assertNoNewIntent(t *testing.T, f *fixture) {
	t.Helper()
	if len(f.intents()) != 0 || f.head() != "" || f.item().GetState() != factoryv1.Item_STATE_PUBLISHING {
		t.Fatalf("lost pre-intent custody: intents=%v head=%s state=%s", f.intents(), f.head(), f.item().GetState())
	}
	if len(f.gh.History(owner, repo, branch)) != 0 {
		t.Fatal("unexpected push")
	}
}

func replaceIdentity(f *fixture) {
	p := f.policies[owner]
	p.CommitAuthor = publisher.CommitIdentity{Name: "Replacement Bot", Email: "replacement@example.invalid"}
	f.policies[owner] = p
}

func TestRecoveryWithoutIntentRechecksIdentity(t *testing.T) {
	f := interruptedBeforeIntent(t)
	old := f.policies[owner]
	replaceIdentity(f)
	err := f.passErr("changed-policy")
	var rejection *publisher.Rejection
	if !errors.As(err, &rejection) || rejection.Reason != publisher.ReasonCommitIdentity {
		t.Fatalf("want identity refusal, got %v", err)
	}
	assertNoNewIntent(t, f)
	// A corrected release can resume the held item; no manual custody reset.
	f.policies[owner] = old
	f.pass("corrected-policy")
	if len(f.intents()) != 1 || len(f.gh.History(owner, repo, branch)) != 1 {
		t.Fatal("recovery did not publish once")
	}
}

func TestRecoveryWithoutIntentRechecksTrailers(t *testing.T) {
	f := interruptedBeforeIntent(t)
	p := f.policies[owner]
	p.CoAuthoredBy = "Replacement Coauthor"
	f.policies[owner] = p
	var rejection *publisher.Rejection
	if err := f.passErr("changed-trailer"); !errors.As(err, &rejection) || rejection.Reason != publisher.ReasonTrailer {
		t.Fatalf("want trailer refusal, got %v", err)
	}
	assertNoNewIntent(t, f)
}

func TestRecoveryWithoutIntentHoldsOnVerificationDependencyFailure(t *testing.T) {
	f := interruptedBeforeIntent(t)
	f.gh.Errors[github.MethodTree] = errors.New("tree unavailable")
	if err := f.passErr("dependency"); err == nil {
		t.Fatal("dependency failure ignored")
	}
	assertNoNewIntent(t, f)
}

func TestRecoveryExistingIntentPreservesCustodyAcrossPolicyChange(t *testing.T) {
	for _, landed := range []bool{false, true} {
		t.Run(map[bool]string{false: "pending-unpushed", true: "pending-pushed"}[landed], func(t *testing.T) {
			f := interruptedWithIntent(t, landed)
			replaceIdentity(f)
			f.pass("resume")
			if f.intents()[1].GetState() != factoryv1.PublishIntent_STATE_COMPLETED || f.item().GetState() != factoryv1.Item_STATE_PUBLISHED {
				t.Fatal("existing intent not reconciled")
			}
			if len(f.gh.History(owner, repo, branch)) != 1 {
				t.Fatal("intent pushed more than once")
			}
		})
	}
}

func interruptedWithIntent(t *testing.T, landed bool) *fixture {
	t.Helper()
	f := newFixture(t)
	sha := f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "candidate\n"}}))
	if landed {
		f.state.beforePut = func(name string) error {
			if strings.Contains(name, "/intents/") && f.head() == sha.String() {
				return errors.New("crash after push")
			}
			return nil
		}
	} else {
		f.gh.Errors[github.MethodPushFastForward] = errors.New("push unavailable")
	}
	if err := f.passErr("before"); err == nil {
		t.Fatal("expected interruption")
	}
	f.state.beforePut = nil
	delete(f.gh.Errors, github.MethodPushFastForward)
	if f.intents()[1].GetState() != factoryv1.PublishIntent_STATE_PENDING {
		t.Fatal("missing pending intent")
	}
	return f
}
