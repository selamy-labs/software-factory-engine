package publisher_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// acceptedClass is an ACCEPT blocker of class on path.
func acceptedClass(id, path string, class factoryv1.FindingClass) *factoryv1.TriagedFinding {
	finding := &factoryv1.Finding{Id: id, Criterion: "C02", Severity: factoryv1.Severity_SEVERITY_BLOCKER, FindingClass: class, Path: path, Summary: "blocker " + id}
	return &factoryv1.TriagedFinding{Finding: finding, Fingerprint: review.Fingerprint(finding), Disposition: factoryv1.Disposition_DISPOSITION_ACCEPT}
}

// remediatingWith takes the fixture to REMEDIATING at the first published
// head with a receipt carrying findings, and returns that head.
func (f *fixture) remediatingWith(findings ...*factoryv1.TriagedFinding) plumbing.Hash {
	f.t.Helper()
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(2, c1.String())
	f.receipt(2, c1.String(), findings...)
	f.pass("receipt")
	if st := f.item().GetState(); st != factoryv1.Item_STATE_REMEDIATING {
		f.t.Fatalf("not remediating: %s", st)
	}
	return c1
}

func (f *fixture) comment(id int64, author, body string) {
	f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindConversationComment, ID: id, Author: author, Body: body})
}

// assertNeverDelivered renders feedback.json for every head the item has
// had, as the controller would from the claimable records, and requires
// none of texts in it; the decline records themselves must be refused by
// RenderDelivery (A8).
func (f *fixture) assertNeverDelivered(heads []string, texts ...string) {
	f.t.Helper()
	var records []*factoryv1.FeedbackItem
	for _, rec := range f.feedbackRecords() {
		records = append(records, rec)
		if strings.HasPrefix(rec.GetId(), "decline:") {
			if _, err := feedback.RenderDelivery([]*factoryv1.FeedbackItem{rec}); !errors.Is(err, feedback.ErrNotClaimable) {
				f.t.Fatalf("decline record %s renders: %v", rec.GetId(), err)
			}
			continue
		}
		for _, text := range texts {
			if strings.Contains(rec.GetBody(), text) {
				f.t.Fatalf("decline text %q recorded as feedback %s", text, rec.GetId())
			}
		}
	}
	for _, head := range heads {
		data, err := feedback.RenderDelivery(feedback.Claimable(records, head))
		if err != nil {
			f.t.Fatal(err)
		}
		for _, text := range texts {
			if strings.Contains(string(data), text) {
				f.t.Fatalf("feedback.json at %s carries %q: %s", head, text, data)
			}
		}
	}
}

func TestF28OperatorDeclinesClearRemediationWithoutAWorkAttempt(t *testing.T) {
	// Arrange: REMEDIATING on a receipt with a STYLE and a SECURITY
	// blocker; the SECURITY fingerprint is already in the declined set (a
	// fingerprint-only decline, which never closes a critical class).
	f := newFixture(t)
	style := acceptedClass("R1-01", "pkg/a.go", factoryv1.FindingClass_FINDING_CLASS_STYLE)
	security := acceptedClass("R1-02", "pkg/a.go", factoryv1.FindingClass_FINDING_CLASS_SECURITY)
	c1 := f.remediatingWith(style, security)
	item := f.item()
	item.DeclinedFingerprints = []string{security.GetFingerprint()}
	f.write(itemName, item)
	attempts := len(item.GetAttempts())
	f.comment(20, "stranger", "/factory decline R1-01 not a stranger's call")
	f.comment(21, operator, "/factory decline R9-99 no such finding")
	f.comment(22, operator, "/factory decline")
	f.comment(23, operator, "  /factory decline R1-01 house style allows it\nsee the guide  ")

	// Act: the STYLE decline.
	report := f.pass("decline style")

	// Assert: the STYLE fingerprint is declined and recorded, its critic
	// item closed; the SECURITY blocker still holds the item in
	// REMEDIATING; the three bad commands are ignored and recorded nowhere.
	item = f.item()
	recs := f.feedbackRecords()
	rec := recs[feedback.DeclineID("R1-01")]
	if item.GetState() != factoryv1.Item_STATE_REMEDIATING || !slices.Contains(item.GetDeclinedFingerprints(), style.GetFingerprint()) {
		t.Fatalf("%s declined %v", item.GetState(), item.GetDeclinedFingerprints())
	}
	if rec.GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_CLOSED_DECLINED || rec.GetSource() != factoryv1.FeedbackItem_SOURCE_OPERATOR || rec.GetBody() != "house style allows it\nsee the guide" {
		t.Fatalf("decline record %v", rec)
	}
	if recs[feedback.CriticID(2, style.GetFingerprint())].GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_CLOSED_DECLINED ||
		recs[feedback.CriticID(2, security.GetFingerprint())].GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_OPEN {
		t.Fatalf("critic items %v", recs)
	}
	for _, id := range []string{"comment:20", "comment:21", "comment:22", "comment:23"} {
		if recs[id] != nil {
			t.Fatalf("%s recorded as feedback: %v", id, recs[id])
		}
	}
	if actions := strings.Join(report.Actions, ";"); strings.Count(actions, "decline ignored") != 3 || !strings.Contains(actions, "R1-01 declined by "+operator) {
		t.Fatalf("actions %v", report.Actions)
	}

	// Act: the SECURITY finding declined by its own ID.
	f.comment(24, operator, "/factory decline R1-02 accepted risk, tracked in #12")
	f.pass("decline security")
	f.pass("idle")

	// Assert: READY at c1 by EventDeclinesCleared with no work attempt,
	// the PR ready; the critical class was declined by ID only.
	item = f.item()
	pr, _, _, _, _ := f.gh.PR(owner, repo, item.GetPullRequest())
	if item.GetState() != factoryv1.Item_STATE_READY || item.GetReadySha() != c1.String() || pr.Draft || len(item.GetAttempts()) != attempts {
		t.Fatalf("%s ready_sha %q PR %+v attempts %d", item.GetState(), item.GetReadySha(), pr, len(item.GetAttempts()))
	}
	if !slices.Contains(item.GetDeclinedFingerprints(), review.DeclineKeyID("R1-02")) {
		t.Fatalf("declined %v", item.GetDeclinedFingerprints())
	}
	if f.feedbackRecords()[feedback.CriticID(2, security.GetFingerprint())].GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_CLOSED_DECLINED {
		t.Fatal("security critic item still open")
	}
	f.assertNeverDelivered([]string{c1.String(), f.base.String()}, "house style", "accepted risk", "stranger's call", "no such finding")
}

func TestDeclinesClearOnlyThroughTheReadinessPath(t *testing.T) {
	// Arrange / Act / Assert, one guard per block.
	// A fingerprint-only decline of a SECURITY blocker leaves it accepted,
	// its critic item OPEN, claimable and delivered; the decline by its ID
	// closes it and it is delivered no more.
	f := newFixture(t)
	security := acceptedClass("R1-01", "pkg/a.go", factoryv1.FindingClass_FINDING_CLASS_SECURITY)
	c1 := f.remediatingWith(security)
	item := f.item()
	item.DeclinedFingerprints = []string{security.GetFingerprint()}
	f.write(itemName, item)
	f.pass("fingerprint only")
	critic := feedback.CriticID(2, security.GetFingerprint())
	delivery := func() string {
		var records []*factoryv1.FeedbackItem
		for _, rec := range f.feedbackRecords() {
			records = append(records, rec)
		}
		data, err := feedback.RenderDelivery(feedback.Claimable(records, c1.String()))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if st := f.item().GetState(); st != factoryv1.Item_STATE_REMEDIATING {
		t.Fatalf("fingerprint decline cleared a SECURITY blocker: %s", st)
	}
	if rec := f.feedbackRecords()[critic]; rec.GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_OPEN || !strings.Contains(delivery(), critic) {
		t.Fatalf("fingerprint decline hid the SECURITY finding: %v %s", rec, delivery())
	}
	f.comment(29, operator, "/factory decline R1-01 accepted risk")
	f.pass("by id")
	if rec := f.feedbackRecords()[critic]; rec.GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_CLOSED_DECLINED || strings.Contains(delivery(), critic) {
		t.Fatalf("ID decline left the SECURITY finding deliverable: %v %s", rec, delivery())
	}
	if st := f.item().GetState(); st != factoryv1.Item_STATE_READY {
		t.Fatalf("after the ID decline: %s", st)
	}
	// Other claimable feedback at reviewed_sha keeps the item remediating.
	g := newFixture(t)
	g.remediatingWith(accepted("R1-01", "pkg/a.go"))
	g.comment(30, operator, "also rename y")
	g.comment(31, operator, "/factory decline R1-01 fine as is")
	report := g.pass("feedback remains")
	if st := g.item().GetState(); st != factoryv1.Item_STATE_REMEDIATING || !strings.Contains(strings.Join(report.Actions, ";"), "remain claimable") {
		t.Fatalf("%s %v", st, report.Actions)
	}
	// CI on reviewed_sha no longer success: the receipt waits.
	h := newFixture(t)
	d1 := h.remediatingWith(accepted("R1-01", "pkg/a.go"))
	h.gh.AddCheckRun(owner, repo, d1.String(), github.CheckRunRecord{ID: 99, Name: ciName, AppID: ciApp, Conclusion: factoryv1.CiResult_CONCLUSION_UNSPECIFIED})
	h.comment(32, operator, "/factory decline R1-01 fine as is")
	if report := h.pass("ci pending"); h.item().GetState() != factoryv1.Item_STATE_REMEDIATING || !strings.Contains(strings.Join(report.Actions, ";"), "waiting") {
		t.Fatalf("%s %v", h.item().GetState(), report.Actions)
	}
	// The head moved away from reviewed_sha (I13).
	k := newFixture(t)
	k.remediatingWith(accepted("R1-01", "pkg/a.go"))
	k.externalMove()
	k.comment(33, operator, "/factory decline R1-01 fine as is")
	if report := k.pass("moved"); k.item().GetState() != factoryv1.Item_STATE_REMEDIATING || !strings.Contains(strings.Join(report.Actions, ";"), "declines cleared the receipt for") {
		t.Fatalf("%s %v", k.item().GetState(), report.Actions)
	}
	// A decline record that cannot be written surfaces as an error and is
	// finished by the next pass.
	m := newFixture(t)
	m.remediatingWith(accepted("R1-01", "pkg/a.go"))
	m.comment(34, operator, "/factory decline R1-01 fine as is")
	m.state.beforePut = func(name string) error {
		if strings.HasSuffix(name, "/feedback/decline:R1-01") {
			m.state.beforePut = nil
			return errInjected
		}
		return nil
	}
	if err := m.passErr("crash"); !errors.Is(err, errInjected) {
		t.Fatalf("crash: %v", err)
	}
	m.pass("recover")
	if st := m.item().GetState(); st != factoryv1.Item_STATE_READY {
		t.Fatalf("after recovery: %s", st)
	}
	// Receipts that cannot be listed, and an item in REMEDIATING without a
	// review attempt or a receipt, are left alone or surface the error.
	n := newFixture(t)
	n.remediatingWith(accepted("R1-01", "pkg/a.go"))
	n.comment(35, operator, "/factory decline R1-01 fine as is")
	p := n.publisher("list fails")
	p.State = &failOnce{Store: n.state, ops: "list", match: "/reviewReceipts/"}
	if _, err := p.Pass(n.ctx); !errors.Is(err, errInjected) {
		t.Fatalf("list failure: %v", err)
	}
	o := newFixture(t)
	item = o.item()
	item.State = factoryv1.Item_STATE_REMEDIATING
	o.write(itemName, item)
	if o.pass("no attempt"); o.item().GetState() != factoryv1.Item_STATE_REMEDIATING {
		t.Fatal("moved without a review attempt")
	}
	o.reviewAttempt(2, o.base.String())
	item = o.item()
	item.State = factoryv1.Item_STATE_REMEDIATING
	o.write(itemName, item)
	if o.pass("no receipt"); o.item().GetState() != factoryv1.Item_STATE_REMEDIATING {
		t.Fatal("moved without a receipt")
	}
}

func TestApprovalDoesNotMergeOverClaimableFeedback(t *testing.T) {
	// Arrange: READY at c1; in one pass the operator comments and approves.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.toReady(2, c1)
	f.comment(40, operator, "one more thing")
	f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindReview, ID: 41, Author: operator, ReviewState: feedback.ReviewStateApproved, CommitID: c1.String(), Body: "LGTM"})

	// Act.
	report := f.pass("approve with feedback")

	// Assert: not merged; readiness revoked and the item back to ADMITTED.
	item := f.item()
	pr, _, _, _, _ := f.gh.PR(owner, repo, item.GetPullRequest())
	if item.GetState() != factoryv1.Item_STATE_ADMITTED || !pr.Open || !pr.Draft || !strings.Contains(strings.Join(report.Actions, ";"), "not merged") {
		t.Fatalf("%s PR %+v actions %v", item.GetState(), pr, report.Actions)
	}
	// An approval whose own body is its only text merges.
	g := newFixture(t)
	d1 := g.publishFirst()
	g.toReady(2, d1)
	g.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindReview, ID: 42, Author: operator, ReviewState: feedback.ReviewStateApproved, CommitID: d1.String(), Body: "LGTM"})
	g.pass("approve")
	if st := g.item().GetState(); st != factoryv1.Item_STATE_MERGED {
		t.Fatalf("approval with a body: %s", st)
	}
}

func TestPushRefusedAtNewSHACompletes(t *testing.T) {
	// Arrange: an overlapping pass pushed the same commit; this pass's
	// push is refused because the head moved, to new_sha.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
	f.pass("ci")
	c2 := f.workAttempt(2, c1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}))
	p := f.publisher("overlap")
	p.GitHub = &stub{Publisher: f.gh, push: func() error {
		if err := f.gh.MoveBranch(owner, repo, branch, c2.String(), true); err != nil {
			return err
		}
		return &github.BranchMovedError{Branch: branch, Expected: c1.String(), Observed: c2.String()}
	}}

	// Act.
	report, err := p.Pass(f.ctx)

	// Assert: PUBLISHED with the intent completed, not superseded.
	if err != nil || f.item().GetState() != factoryv1.Item_STATE_PUBLISHED || f.intents()[2].GetState() != factoryv1.PublishIntent_STATE_COMPLETED {
		t.Fatalf("%v %s intent %v", err, f.item().GetState(), f.intents()[2])
	}
	if !strings.Contains(strings.Join(report.Actions, ";"), "head already") {
		t.Fatalf("actions %v", report.Actions)
	}
	f.assertGlobals()
}

// seqIssues answers IssueFacts from a list, one answer per call, the last
// repeated.
type seqIssues struct {
	errs  []error
	calls int
}

func (s *seqIssues) IssueFacts(context.Context, *factoryv1.Item) (string, []string, error) {
	err := s.errs[min(s.calls, len(s.errs)-1)]
	s.calls++
	return "Fix the thing", []string{"pkg"}, err
}

func TestIssueFactsThatCannotBeEstablishedPark(t *testing.T) {
	// Arrange / Act / Assert: an edited issue at publication parks the item
	// with the reason on the attempt instead of failing every pass.
	for _, cause := range []error{publisher.ErrIssueChanged, github.ErrIssueNotFound} {
		f := newFixture(t)
		f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
		f.issues = publisher.FakeIssueFacts{Err: cause}
		f.pass("issue changed")
		item := f.item()
		if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_OPERATOR || !strings.HasPrefix(item.GetAttempts()[0].GetReason(), "issue-facts: ") {
			t.Fatalf("%v: %s %s %v", cause, item.GetState(), item.GetParkedReason(), item.GetAttempts()[0])
		}
		if f.head() != "" {
			t.Fatalf("%v: pushed %s", cause, f.head())
		}
	}
	// A transient failure is retried, not parked.
	g := newFixture(t)
	g.workAttempt(1, g.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	g.issues = publisher.FakeIssueFacts{Err: errInjected}
	if err := g.passErr("transient"); !errors.Is(err, errInjected) || g.item().GetState() != factoryv1.Item_STATE_AWAITING_PUBLISH {
		t.Fatalf("%v %s", err, g.item().GetState())
	}
	// Facts lost after the push: the pull request gets a fallback title.
	h := newFixture(t)
	h.workAttempt(1, h.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	p := h.publisher("title")
	p.Issues = &seqIssues{errs: []error{nil, publisher.ErrIssueChanged}}
	if _, err := p.Pass(h.ctx); err != nil || h.item().GetState() != factoryv1.Item_STATE_PUBLISHED {
		t.Fatalf("%v %s", err, h.item().GetState())
	}
}

// cancelStore cancels the pass context on the first write to an intent and
// then refuses every write whose context is done, as a real bucket would.
type cancelStore struct {
	store.Store
	cancel func()
}

func (c *cancelStore) Put(ctx context.Context, name string, data []byte, gen int64) (int64, error) {
	if strings.Contains(name, "/intents/") {
		c.cancel()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return c.Store.Put(ctx, name, data, gen)
}

func TestLeaseIsReleasedAfterThePassContextEnds(t *testing.T) {
	// Arrange: a pass whose context is cancelled mid-publication.
	f := newFixture(t)
	f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	p := f.publisher("timed out")
	p.State = &cancelStore{Store: f.state, cancel: cancel}

	// Act.
	_, err := p.Pass(ctx)

	// Assert: the pass failed, but its lease is gone.
	if !errors.Is(err, context.Canceled) || f.pilot().GetLease() != nil {
		t.Fatalf("%v lease %v", err, f.pilot().GetLease())
	}
}

// TestScenarioAEarlierDeclineNeverClosesALaterCriticalFinding: round 1's
// SECURITY finding R1-01 is declined by ID. In round 2 the critic reports a
// genuine CRASH under round 1's ID: the manifest is rejected (INFRA, no
// receipt), so the decline cannot close it and the item is not READY. The
// same finding under its round-scoped ID R2-01 is ACCEPT and remediates.
func TestScenarioAEarlierDeclineNeverClosesALaterCriticalFinding(t *testing.T) {
	// Arrange: REMEDIATING on R1-01 (SECURITY) and R1-02 (STYLE); R1-01 is
	// declined by ID; the remediation (round 2) is published with CI green.
	f := newFixture(t)
	security := acceptedClass("R1-01", "pkg/a.go", factoryv1.FindingClass_FINDING_CLASS_SECURITY)
	style := acceptedClass("R1-02", "pkg/b.go", factoryv1.FindingClass_FINDING_CLASS_STYLE)
	c1 := f.remediatingWith(security, style)
	f.comment(40, operator, "/factory decline R1-01 accepted risk")
	f.pass("decline")
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_REMEDIATING || !slices.Contains(item.GetDeclinedFingerprints(), review.DeclineKeyID("R1-01")) {
		t.Fatalf("%s declined %v", item.GetState(), item.GetDeclinedFingerprints())
	}
	c2 := f.workAttempt(3, c1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}), feedback.CriticID(2, style.GetFingerprint()))
	item := f.item()
	item.RemediationRounds = 1 // counted by the controller's remediation claim
	f.write(itemName, item)
	f.pass("publish")
	f.ci(c2.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(4, c2.String())
	crash := &factoryv1.Finding{
		Id: "R1-01", Criterion: "C03", Severity: factoryv1.Severity_SEVERITY_BLOCKER,
		FindingClass: factoryv1.FindingClass_FINDING_CLASS_CRASH, Path: "pkg/c.go", Line: 9, Summary: "nil dereference",
	}
	f.criticManifest(4, f.reviewManifest(4, c2.String(), crash))

	// Act
	f.pass("round 2 under round 1's ID")

	// Assert: rejected as INFRA, no receipt, not READY.
	item = f.item()
	if a := attemptOf(item, 4); item.GetState() != factoryv1.Item_STATE_REVIEWING || a.GetOutcome() != factoryv1.Attempt_OUTCOME_INFRA_FAILURE ||
		a.GetReason() != "manifest-rejected: "+string(review.ReasonFindingRound) {
		t.Fatalf("%s %s %q", item.GetState(), a.GetOutcome(), a.GetReason())
	}
	if data, _ := f.storedReceipt(4); data != nil {
		t.Fatal("receipt recorded for a manifest reusing round 1's ID")
	}

	// Act: the critic reports the CRASH under its round-2 ID.
	f.reviewAttempt(5, c2.String())
	crash.Id = "R2-01"
	f.criticManifest(5, f.reviewManifest(5, c2.String(), crash))
	f.pass("round 2")

	// Assert: ACCEPT despite `id:R1-01`; the item remediates, never READY.
	r2, err := review.Load(f.ctx, f.state, itemName, 5)
	if err != nil {
		t.Fatal(err)
	}
	if r2.GetRound() != 2 || r2.GetFindings()[0].GetFinding().GetId() != "R2-01" || r2.GetFindings()[0].GetDisposition() != factoryv1.Disposition_DISPOSITION_ACCEPT {
		t.Fatalf("round 2 receipt %v", r2)
	}
	if st := f.item().GetState(); st != factoryv1.Item_STATE_REMEDIATING {
		t.Fatalf("state %s", st)
	}
}

// TestScenarioBADeclineNamesExactlyOneFinding: a decline by ID applies to
// the finding the critic reported under that ID, found in the receipt that
// first carried it (a later receipt only copies it as RESOLVED). Two
// different findings under one ID, which validation now refuses but older
// receipts may hold, are ambiguous: the decline is ignored.
func TestScenarioBADeclineNamesExactlyOneFinding(t *testing.T) {
	t.Run("one finding", func(t *testing.T) {
		// Arrange: R1-03 in round 1; round 2 copies it as RESOLVED and
		// reports R2-01 at another path.
		f := newFixture(t)
		r103 := acceptedClass("R1-03", "pkg/a.go", factoryv1.FindingClass_FINDING_CLASS_STYLE)
		other := acceptedClass("R1-04", "pkg/b.go", factoryv1.FindingClass_FINDING_CLASS_STYLE)
		c1 := f.remediatingWith(r103, other)
		copied := &factoryv1.TriagedFinding{Finding: r103.GetFinding(), Fingerprint: r103.GetFingerprint(), Disposition: factoryv1.Disposition_DISPOSITION_RESOLVED}
		f.receipt(4, c1.String(), acceptedClass("R2-01", "pkg/c.go", factoryv1.FindingClass_FINDING_CLASS_STYLE), copied)
		f.comment(41, operator, "/factory decline R1-03 house style")

		// Act
		f.pass("decline")

		// Assert: exactly R1-03's fingerprint is declined and its round's
		// critic item closed.
		item := f.item()
		if got := item.GetDeclinedFingerprints(); len(got) != 1 || got[0] != r103.GetFingerprint() {
			t.Fatalf("declined %v", got)
		}
		if f.feedbackRecords()[feedback.CriticID(2, r103.GetFingerprint())].GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_CLOSED_DECLINED {
			t.Fatal("round 1 critic item still open")
		}
	})
	t.Run("ambiguous legacy ID", func(t *testing.T) {
		// Arrange: two different findings recorded as R1-03.
		f := newFixture(t)
		c1 := f.remediatingWith(acceptedClass("R1-03", "pkg/a.go", factoryv1.FindingClass_FINDING_CLASS_STYLE))
		f.receipt(4, c1.String(), acceptedClass("R1-03", "pkg/b.go", factoryv1.FindingClass_FINDING_CLASS_STYLE))
		f.comment(42, operator, "/factory decline R1-03 house style")

		// Act
		report := f.pass("decline")

		// Assert
		if got := f.item().GetDeclinedFingerprints(); len(got) != 0 {
			t.Fatalf("ambiguous decline applied: %v", got)
		}
		if actions := strings.Join(report.Actions, ";"); !strings.Contains(actions, "decline ignored") {
			t.Fatalf("actions %v", report.Actions)
		}
	})
}
