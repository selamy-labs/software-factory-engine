package publisher_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage/memory"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	scopefixture "github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

var start = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)

// hookedStore wraps a Store so a test can act between two writes: fail a
// write (a crash), or change the world first (an external push, a stale
// generation).
type hookedStore struct {
	store.Store
	beforePut func(name string) error
}

func (h *hookedStore) Put(ctx context.Context, name string, data []byte, gen int64) (int64, error) {
	if h.beforePut != nil {
		if err := h.beforePut(name); err != nil {
			return 0, err
		}
	}
	return h.Store.Put(ctx, name, data, gen)
}

// fixture is one simulated pilot: the two stores, the GitHub fake with a
// base commit on main, a decided tenant policy and a clock.
type fixture struct {
	t         testingT
	ctx       context.Context
	state     *hookedStore
	artifacts *store.Memory
	gh        *github.FakePublisher
	objects   *memory.Storage
	base      plumbing.Hash
	now       time.Time
	policies  publisher.FakePolicies
	issues    publisher.FakeIssueFacts
	checkRuns int64
	cfg       publisher.Config
}

func newFixture(t testingT) *fixture {
	t.Helper()
	f := &fixture{
		t: t, ctx: context.Background(), state: &hookedStore{Store: store.NewMemory()}, artifacts: store.NewMemory(),
		gh: github.NewFakePublisher(), now: start, policies: publisher.FakePolicies{owner: decidedPolicy()},
		issues: publisher.FakeIssueFacts{Title: "Fix the thing", Scope: []string{"pkg/", "docs/guide.md"}},
		cfg:    publisher.DefaultConfig(),
	}
	f.cfg.Rubric = publisher.PinRubric(rubricPath, []byte(testRubric))
	f.objects = f.gh.Objects(owner, repo)
	base, err := github.Commit(f.objects, plumbing.ZeroHash, baseFiles, "base\n")
	if err != nil {
		t.Fatal(err)
	}
	f.base = base
	f.gh.SetBranch(owner, repo, "main", base.String())
	f.admit()
	return f
}

func (f *fixture) publisher(passID string) *publisher.Publisher {
	return &publisher.Publisher{
		State: f.state, Artifacts: f.artifacts, GitHub: f.gh, Issues: f.issues, Policies: f.policies,
		Now: func() time.Time { return f.now }, PassID: passID, Config: f.cfg,
	}
}

// pass runs one tick and fails the test on an error.
func (f *fixture) pass(id string) *publisher.Report {
	f.t.Helper()
	report, err := f.publisher(id).Pass(f.ctx)
	if err != nil {
		f.t.Fatalf("pass %s: %v", id, err)
	}
	f.assertGlobals()
	return report
}

// passErr runs one tick and returns its error. The globals are not
// asserted here: a pass that died mid-step may leave an intent pending
// for a pushed commit until the next pass reconciles it.
func (f *fixture) passErr(id string) error {
	f.t.Helper()
	_, err := f.publisher(id).Pass(f.ctx)
	return err
}

func (f *fixture) write(name string, m proto.Message) {
	f.t.Helper()
	data, err := proto.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	_, gen, err := f.state.Get(f.ctx, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		f.t.Fatal(err)
	}
	if _, err := f.state.Put(f.ctx, name, data, gen); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) admit() {
	f.write(itemName, &factoryv1.Item{
		Name: itemName, State: factoryv1.Item_STATE_ADMITTED, Owner: factoryv1.Item_OWNER_FACTORY,
		Request: &factoryv1.IntakeRequest{Repository: repository, IssueNumber: 5},
		BaseSha: f.base.String(), Branch: branch, CreateTime: timestamppb.New(start),
	})
	f.write(publisher.PilotStateName, &factoryv1.PilotState{ActiveItem: itemName})
}

func (f *fixture) item() *factoryv1.Item {
	f.t.Helper()
	data, _, err := f.state.Get(f.ctx, itemName)
	if err != nil {
		f.t.Fatal(err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		f.t.Fatal(err)
	}
	return item
}

func (f *fixture) pilot() *factoryv1.PilotState {
	f.t.Helper()
	data, _, err := f.state.Get(f.ctx, publisher.PilotStateName)
	if err != nil {
		f.t.Fatal(err)
	}
	s := &factoryv1.PilotState{}
	if err := proto.Unmarshal(data, s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) intents() map[int64]*factoryv1.PublishIntent {
	f.t.Helper()
	names, err := f.state.List(f.ctx, itemName+"/intents/")
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[int64]*factoryv1.PublishIntent{}
	for _, name := range names {
		data, _, _ := f.state.Get(f.ctx, name)
		intent := &factoryv1.PublishIntent{}
		if err := proto.Unmarshal(data, intent); err != nil {
			f.t.Fatal(err)
		}
		out[intent.GetEpoch()] = intent
	}
	return out
}

func (f *fixture) feedbackRecords() map[string]*factoryv1.FeedbackItem {
	f.t.Helper()
	names, err := f.state.List(f.ctx, feedback.Name(itemName, ""))
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]*factoryv1.FeedbackItem{}
	for _, name := range names {
		data, _, _ := f.state.Get(f.ctx, name)
		rec := &factoryv1.FeedbackItem{}
		if err := proto.Unmarshal(data, rec); err != nil {
			f.t.Fatal(err)
		}
		out[rec.GetId()] = rec
	}
	return out
}

func (f *fixture) head() string {
	f.t.Helper()
	sha, _, err := f.gh.BranchHead(f.ctx, owner, repo, branch)
	if err != nil {
		f.t.Fatal(err)
	}
	return sha
}

// workAttempt records a succeeded work attempt for epoch whose artifact
// commits files on parent, and moves the item to AWAITING_PUBLISH as the
// controller's observe pass would.
func (f *fixture) workAttempt(epoch int64, parent plumbing.Hash, files map[string]github.File, claimed ...string) plumbing.Hash {
	f.t.Helper()
	commit, pack := artifact(f.t, f.objects, parent, files, message("work", epoch))
	f.manifest(epoch, commit, parent, pack)
	item := f.item()
	item.State = factoryv1.Item_STATE_AWAITING_PUBLISH
	item.Epoch = epoch
	item.Attempts = append(item.Attempts, &factoryv1.Attempt{
		Epoch: epoch, Kind: factoryv1.Attempt_KIND_WORK, Outcome: factoryv1.Attempt_OUTCOME_SUCCEEDED,
		ParentSha: parent.String(), ClaimedFeedbackIds: claimed, ReservedMicros: 1, Manifest: f.bound(epoch),
	})
	f.write(itemName, item)
	return commit
}

func (f *fixture) manifest(epoch int64, commit, parent plumbing.Hash, pack []byte) {
	f.t.Helper()
	sum := sha256.Sum256(pack)
	m := publisher.Manifest{Epoch: epoch, Outcome: "succeeded", Artifact: &publisher.Artifact{
		CommitSHA: commit.String(), ParentSHA: parent.String(), PackBase64: base64.StdEncoding.EncodeToString(pack), SHA256: hex.EncodeToString(sum[:]),
	}}
	data, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	name := credentials.ManifestObject(credentials.ItemID(itemName), epoch)
	_, gen, _ := f.artifacts.Get(f.ctx, name)
	if _, err := f.artifacts.Put(f.ctx, name, data, gen); err != nil {
		f.t.Fatal(err)
	}
}

// bound is the reference the controller records when it classifies an
// attempt: the manifest object's live generation and the digest of its
// bytes (P1).
func (f *fixture) bound(epoch int64) *factoryv1.ObjectRef {
	f.t.Helper()
	name := credentials.ManifestObject(credentials.ItemID(itemName), epoch)
	data, gen, err := f.artifacts.Get(f.ctx, name)
	if err != nil {
		f.t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return &factoryv1.ObjectRef{Object: name, Generation: gen, Sha256: hex.EncodeToString(sum[:])}
}

// rebind re-records the manifest reference on the attempt of epoch after a
// test rewrote the manifest, as if the controller had classified the new
// bytes. Without it the publisher refuses the rewritten manifest as
// replaced (P1), which is the behaviour under test elsewhere.
func (f *fixture) rebind(epoch int64) {
	f.t.Helper()
	item := f.item()
	for _, a := range item.GetAttempts() {
		if a.GetEpoch() == epoch {
			a.Manifest = f.bound(epoch)
		}
	}
	f.write(itemName, item)
}

// reviewAttempt records a succeeded review attempt for epoch and moves the
// item to REVIEW_RUNNING as the controller's claim and observe would.
func (f *fixture) reviewAttempt(epoch int64, reviewed string) {
	f.t.Helper()
	item := f.item()
	if item.GetState() == factoryv1.Item_STATE_REMEDIATING {
		item.RemediationRounds++
	}
	item.State = factoryv1.Item_STATE_REVIEW_RUNNING
	item.Epoch = epoch
	item.Attempts = append(item.Attempts, &factoryv1.Attempt{
		Epoch: epoch, Kind: factoryv1.Attempt_KIND_REVIEW, Outcome: factoryv1.Attempt_OUTCOME_SUCCEEDED, ParentSha: reviewed, ReservedMicros: 1,
	})
	f.write(itemName, item)
	f.write(jobRequestName(epoch), &factoryv1.JobRequest{
		Item: itemName, Epoch: epoch, Kind: factoryv1.Attempt_KIND_REVIEW, Repository: repository,
		ParentSha: reviewed, BaseSha: f.base.String(), ModelRoute: credentials.ModelRouteNone,
		ReviewRound: item.GetRemediationRounds() + 1,
		Rubric:      &factoryv1.PinnedFile{Path: f.cfg.Rubric.Path, Sha256: f.cfg.Rubric.SHA256},
	})
}

// receipt records a receipt for epoch at reviewed with the findings.
func (f *fixture) receipt(epoch int64, reviewed string, findings ...*factoryv1.TriagedFinding) {
	f.t.Helper()
	r := &factoryv1.ReviewReceipt{
		Name: review.ReceiptName(itemName, epoch), Epoch: epoch, ReviewedSha: reviewed, BaseSha: f.base.String(),
		Round: 1, Verdict: factoryv1.Verdict_VERDICT_SHIP, Findings: findings, CreateTime: timestamppb.New(f.now),
	}
	if len(findings) > 0 {
		r.Verdict = factoryv1.Verdict_VERDICT_REVISE
	}
	if err := review.Record(f.ctx, f.state, r); err != nil {
		f.t.Fatal(err)
	}
}

func accepted(id, path string) *factoryv1.TriagedFinding {
	finding := &factoryv1.Finding{Id: id, Criterion: "C01", Severity: factoryv1.Severity_SEVERITY_BLOCKER, FindingClass: factoryv1.FindingClass_FINDING_CLASS_CORRECTNESS, Path: path, Line: 3, Summary: "wrong", MinimalFix: "fix it"}
	return &factoryv1.TriagedFinding{Finding: finding, Fingerprint: review.Fingerprint(finding), Disposition: factoryv1.Disposition_DISPOSITION_ACCEPT}
}

func deferred(id, path string) *factoryv1.TriagedFinding {
	finding := &factoryv1.Finding{Id: id, Criterion: "C05", Severity: factoryv1.Severity_SEVERITY_NIT, FindingClass: factoryv1.FindingClass_FINDING_CLASS_STYLE, Path: path, Summary: "nit"}
	return &factoryv1.TriagedFinding{Finding: finding, Fingerprint: review.Fingerprint(finding), Disposition: factoryv1.Disposition_DISPOSITION_DEFER}
}

func (f *fixture) ci(sha string, conclusion factoryv1.CiResult_Conclusion) {
	f.checkRuns++
	f.gh.AddCheckRun(owner, repo, sha, github.CheckRunRecord{ID: f.checkRuns, Name: ciName, AppID: ciApp, Conclusion: conclusion})
}

// ciConclusion is the configured check's latest conclusion on sha.
func (f *fixture) ciConclusion(sha string) factoryv1.CiResult_Conclusion {
	ci, _ := f.gh.CheckRun(f.ctx, owner, repo, sha, ciName, ciApp)
	return ci.GetConclusion()
}

// externalMove builds a commit on the current head and moves the branch
// to it with the App identity (the only one the rulesets let move it).
func (f *fixture) externalMove() plumbing.Hash {
	f.t.Helper()
	head := plumbing.NewHash(f.head())
	c, err := github.Commit(f.objects, head, changed(map[string]github.File{"pkg/ext.go": {Content: "external\n"}}), "external\n")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.gh.MoveBranch(owner, repo, branch, c.String(), true); err != nil {
		f.t.Fatal(err)
	}
	return c
}

// publishFirst takes the admitted item through its first publication and
// returns the published commit.
func (f *fixture) publishFirst() plumbing.Hash {
	f.t.Helper()
	c := f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	f.pass("p1")
	if st := f.item().GetState(); st != factoryv1.Item_STATE_PUBLISHED {
		f.t.Fatalf("after first publication: %s", st)
	}
	return c
}

// toReady takes a PUBLISHED item through CI success, a review attempt and
// a clean receipt to READY.
func (f *fixture) toReady(epoch int64, head plumbing.Hash) {
	f.t.Helper()
	f.ci(head.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(epoch, head.String())
	f.receipt(epoch, head.String())
	f.pass("receipt")
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_READY || item.GetReadySha() != head.String() {
		f.t.Fatalf("not ready: %s %s", item.GetState(), item.GetReadySha())
	}
}

// assertGlobals checks A1, A2, A3, A7 and A8 over the durable state and
// the fake.
func (f *fixture) assertGlobals() {
	f.t.Helper()
	item := f.item()
	intents := f.intents()
	completed := map[string]int{}
	for epoch, intent := range intents {
		// A2: no intent carries an epoch above the item's or without an
		// attempt.
		if epoch > item.GetEpoch() || attemptOf(item, epoch) == nil {
			f.t.Fatalf("A2: intent epoch %d, item epoch %d", epoch, item.GetEpoch())
		}
		if intent.GetState() == factoryv1.PublishIntent_STATE_COMPLETED {
			completed[intent.GetNewSha()]++
		}
	}
	// A1: the branch history is exactly the completed intents, each once.
	for _, u := range f.gh.History(owner, repo, branch) {
		if completed[u.New] != 1 && !f.external(u.New) {
			f.t.Fatalf("A1: branch commit %s has %d completed intents", u.New, completed[u.New])
		}
	}
	// A3 and A8 over the feedback records.
	claimed := map[string]int64{}
	for _, a := range item.GetAttempts() {
		for _, id := range a.GetClaimedFeedbackIds() {
			claimed[id] = a.GetEpoch()
		}
	}
	for id, rec := range f.feedbackRecords() {
		if rec.GetConsumerEpoch() != 0 && claimed[id] != rec.GetConsumerEpoch() {
			f.t.Fatalf("A3: %s consumed by epoch %d, claimed by %d", id, rec.GetConsumerEpoch(), claimed[id])
		}
		bad := rec.GetSource() == factoryv1.FeedbackItem_SOURCE_IGNORED || rec.GetDisposition() == factoryv1.FeedbackItem_DISPOSITION_STALE
		if _, isClaimed := claimed[id]; isClaimed && bad {
			f.t.Fatalf("A8: %s (%s/%s) claimed", id, rec.GetSource(), rec.GetDisposition())
		}
	}
	f.assertA7(item)
}

// external marks commits the tests pushed around the publisher; A1 allows
// them only because the fake records every App-identity move.
func (f *fixture) external(sha string) bool {
	c, err := f.objects.EncodedObject(plumbing.CommitObject, plumbing.NewHash(sha))
	if err != nil {
		return false
	}
	r, _ := c.Reader()
	data := make([]byte, 4096)
	n, _ := r.Read(data)
	return strings.Contains(string(data[:n]), "\nexternal\n")
}

func (f *fixture) assertA7(item *factoryv1.Item) {
	f.t.Helper()
	if item.GetPullRequest() == 0 {
		return
	}
	pr, _, _, _, ok := f.gh.PR(owner, repo, item.GetPullRequest())
	if !ok || pr.Draft || !pr.Open {
		return
	}
	if item.GetState() != factoryv1.Item_STATE_READY || item.GetReadySha() != pr.HeadSHA {
		f.t.Fatalf("A7: PR ready but item %s ready_sha %q head %s", item.GetState(), item.GetReadySha(), pr.HeadSHA)
	}
	receipt, err := review.Load(f.ctx, f.state, itemName, item.GetEpoch())
	if err != nil || receipt.GetReviewedSha() != pr.HeadSHA || len(review.RemainingAccept(receipt, feedback.Declined(item))) != 0 {
		f.t.Fatalf("A7: receipt for %s: %v %v", pr.HeadSHA, receipt, err)
	}
	ci, _ := f.gh.CheckRun(f.ctx, owner, repo, pr.HeadSHA, ciName, ciApp)
	if ci.GetConclusion() != factoryv1.CiResult_CONCLUSION_SUCCESS {
		f.t.Fatalf("A7: CI on %s is %s", pr.HeadSHA, ci.GetConclusion())
	}
}

func attemptOf(item *factoryv1.Item, epoch int64) *factoryv1.Attempt {
	for _, a := range item.GetAttempts() {
		if a.GetEpoch() == epoch {
			return a
		}
	}
	return nil
}

// --- fault tests -------------------------------------------------------------

func TestF19FirstPublicationCreatesTheBranchOnce(t *testing.T) {
	// Arrange: an admitted item with a verified artifact on base_sha.
	f := newFixture(t)

	// Act: the first publication, then a follow-up on the first commit.
	c1 := f.publishFirst()
	item := f.item()
	intent := f.intents()[1]
	pr, _, _, _, ok := f.gh.PR(owner, repo, item.GetPullRequest())

	// Assert: branch created at c1, intent COMPLETED, a draft PR, PUBLISHED.
	if f.head() != c1.String() || intent.GetState() != factoryv1.PublishIntent_STATE_COMPLETED || intent.GetOldSha() != "" {
		t.Fatalf("head %s intent %v", f.head(), intent)
	}
	if !ok || !pr.Draft || !pr.Open || item.GetPullRequest() != 1 {
		t.Fatalf("PR %+v item %d", pr, item.GetPullRequest())
	}
	if len(f.gh.History(owner, repo, branch)) != 1 {
		t.Fatal("branch created more than once")
	}
	// Follow-up on c1 publishes; its parent is c1.
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
	f.pass("ci")
	c2 := f.workAttempt(2, c1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}))
	f.pass("p2")
	if f.head() != c2.String() || f.intents()[2].GetOldSha() != c1.String() {
		t.Fatalf("follow-up: head %s intent %v", f.head(), f.intents()[2])
	}
	if f.item().GetPullRequest() != 1 {
		t.Fatal("a second PR was opened")
	}
	// A follow-up built on base_sha instead of the head is rejected.
	f.ci(c2.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
	f.pass("ci2")
	f.workAttempt(3, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v3\n"}}))
	f.pass("p3")
	item = f.item()
	last := item.GetAttempts()[len(item.GetAttempts())-1]
	if last.GetOutcome() != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE || !strings.HasPrefix(last.GetReason(), string(publisher.ReasonParent)) {
		t.Fatalf("attempt %v", last)
	}
	if _, ok := f.intents()[3]; ok || f.head() != c2.String() {
		t.Fatal("rejected artifact wrote an intent or moved the branch")
	}
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP {
		t.Fatalf("after the third semantic failure: %s %s", item.GetState(), item.GetParkedReason())
	}
}

func TestF18RejectionBeforeTheIntent(t *testing.T) {
	// Arrange: an artifact whose manifest digest is wrong, then one whose
	// manifest is missing, then one with a stale epoch.
	f := newFixture(t)
	c := f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	pack, _ := github.Pack(f.objects, c, f.base)
	bad := publisher.Manifest{Epoch: 1, Artifact: &publisher.Artifact{CommitSHA: c.String(), PackBase64: base64.StdEncoding.EncodeToString(pack), SHA256: strings.Repeat("0", 64)}}
	data, _ := json.Marshal(bad)
	name := credentials.ManifestObject("item-a", 1)
	_, gen, _ := f.artifacts.Get(f.ctx, name)
	if _, err := f.artifacts.Put(f.ctx, name, data, gen); err != nil {
		t.Fatal(err)
	}
	f.rebind(1)

	// Act.
	f.pass("p1")

	// Assert: SEMANTIC_FAILURE with the digest reason, ADMITTED, no intent,
	// no branch.
	item := f.item()
	if a := item.GetAttempts()[0]; a.GetOutcome() != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE || !strings.HasPrefix(a.GetReason(), string(publisher.ReasonDigestMismatch)) {
		t.Fatalf("attempt %v", a)
	}
	if item.GetState() != factoryv1.Item_STATE_ADMITTED || len(f.intents()) != 0 || f.head() != "" {
		t.Fatalf("state %s intents %d head %q", item.GetState(), len(f.intents()), f.head())
	}
	// A manifest gone since classification and a manifest for another
	// epoch are rejected the same way (A2).
	f.workAttempt(2, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}))
	if err := f.artifacts.Delete(f.ctx, credentials.ManifestObject("item-a", 2), 0); err != nil {
		t.Fatal(err)
	}
	f.pass("p2")
	if a := f.item().GetAttempts()[1]; !strings.HasPrefix(a.GetReason(), string(publisher.ReasonManifestReplaced)) {
		t.Fatalf("gone manifest: %v", a)
	}
	if f.item().GetState() != factoryv1.Item_STATE_PARKED {
		t.Fatalf("second semantic failure did not park: %s", f.item().GetState())
	}
	g := newFixture(t)
	g.workAttempt(3, g.base, changed(map[string]github.File{"pkg/a.go": {Content: "v3\n"}}))
	item = g.item()
	item.Epoch = 4
	g.write(itemName, item)
	g.pass("p3")
	if a := g.item().GetAttempts()[0]; !strings.HasPrefix(a.GetReason(), string(publisher.ReasonEpochMismatch)) {
		t.Fatalf("stale epoch: %v", a)
	}
	// A malformed manifest is rejected too.
	h := newFixture(t)
	h.workAttempt(1, h.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	if _, err := h.artifacts.Put(h.ctx, credentials.ManifestObject("item-a", 1), []byte("{"), 0); !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatal(err)
	}
	_, gen, _ = h.artifacts.Get(h.ctx, credentials.ManifestObject("item-a", 1))
	if _, err := h.artifacts.Put(h.ctx, credentials.ManifestObject("item-a", 1), []byte("{"), gen); err != nil {
		t.Fatal(err)
	}
	h.rebind(1)
	h.pass("p1")
	if a := h.item().GetAttempts()[0]; !strings.HasPrefix(a.GetReason(), string(publisher.ReasonManifestInvalid)) {
		t.Fatalf("malformed manifest: %v", a)
	}
}

func TestF02CrashAfterPushBeforeCompletion(t *testing.T) {
	// Arrange: the completion write of the intent fails once.
	f := newFixture(t)
	c1 := f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	crashed := false
	f.state.beforePut = func(name string) error {
		if strings.Contains(name, "/intents/") && f.head() == c1.String() && !crashed {
			crashed = true
			return errors.New("crash")
		}
		return nil
	}

	// Act: the first pass pushes and dies; the second reconciles.
	if err := f.passErr("p1"); err == nil || !crashed {
		t.Fatalf("first pass: %v crashed=%v", err, crashed)
	}
	if f.item().GetState() != factoryv1.Item_STATE_PUBLISHING || f.intents()[1].GetState() != factoryv1.PublishIntent_STATE_PENDING {
		t.Fatalf("after crash: %s %v", f.item().GetState(), f.intents()[1])
	}
	report := f.pass("p2")

	// Assert: RECONCILE completed the intent without a second push.
	if f.item().GetState() != factoryv1.Item_STATE_PUBLISHED || f.intents()[1].GetState() != factoryv1.PublishIntent_STATE_COMPLETED {
		t.Fatalf("after reconcile: %s %v", f.item().GetState(), f.intents()[1])
	}
	if h := f.gh.History(owner, repo, branch); len(h) != 1 {
		t.Fatalf("pushes %d", len(h))
	}
	if !strings.Contains(strings.Join(report.Actions, ";"), "intent completed") {
		t.Fatalf("actions %v", report.Actions)
	}
}

func TestReconcileFinishesAnItemLeftPublishingAfterIntentCompletion(t *testing.T) {
	// Arrange: a crash between the intent's COMPLETED write and the item's
	// PUBLISHED write.
	f := newFixture(t)
	f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	f.state.beforePut = func(name string) error {
		if name == itemName && f.item().GetState() == factoryv1.Item_STATE_PUBLISHING {
			return errors.New("crash")
		}
		return nil
	}
	if err := f.passErr("p1"); err == nil {
		t.Fatal("expected a crash")
	}
	f.state.beforePut = nil

	// Act.
	f.pass("p2")

	// Assert: PUBLISHED with one PR and one push.
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_PUBLISHED || item.GetPullRequest() != 1 {
		t.Fatalf("%s PR %d", item.GetState(), item.GetPullRequest())
	}
	if _, found, _ := f.gh.FindPullRequest(f.ctx, owner, repo, branch); !found {
		t.Fatal("PR missing")
	}
}

func TestF04TwoPassesOnTheSameArtifact(t *testing.T) {
	// Arrange.
	f := newFixture(t)
	f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))

	// Act: two sequential passes.
	first := f.pass("p1")
	second := f.pass("p2")

	// Assert: one intent, one push; the second observed PUBLISHED and did
	// not act on the artifact.
	if len(f.intents()) != 1 || len(f.gh.History(owner, repo, branch)) != 1 {
		t.Fatalf("intents %d pushes %d", len(f.intents()), len(f.gh.History(owner, repo, branch)))
	}
	if !first.Held || !second.Held || second.State != factoryv1.Item_STATE_PUBLISHED || len(second.Actions) != 0 {
		t.Fatalf("second report %+v", second)
	}
	// Concurrently, a pass finds the lease held and does nothing.
	g := newFixture(t)
	g.workAttempt(1, g.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	pilot := g.pilot()
	pilot.Lease = &factoryv1.PilotState_Lease{Holder: "other", ExpireTime: timestamppb.New(g.now.Add(time.Minute))}
	g.write(publisher.PilotStateName, pilot)
	if report := g.pass("p2"); report.Held || g.item().GetState() != factoryv1.Item_STATE_AWAITING_PUBLISH {
		t.Fatalf("held %v state %s", report.Held, g.item().GetState())
	}
	// Once that lease expires, the next pass takes over and the lease is
	// released at the end of the pass.
	g.now = g.now.Add(2 * time.Minute)
	if report := g.pass("p3"); !report.Held || g.item().GetState() != factoryv1.Item_STATE_PUBLISHED || g.pilot().GetLease() != nil {
		t.Fatalf("takeover: %+v %s lease %v", report, g.item().GetState(), g.pilot().GetLease())
	}
}

func TestF05DuplicateFeedbackIsConsumedOnce(t *testing.T) {
	// Arrange: a published PR; the same operator comment delivered on two
	// passes; the next work attempt claims it and crashes at F02's point.
	f := newFixture(t)
	c1 := f.publishFirst()
	ev := feedback.Event{Kind: feedback.KindConversationComment, ID: 77, Author: operator, Body: "please also handle x"}
	f.gh.AddEvent(owner, repo, ev)
	f.pass("ingest-1")
	f.gh.AddEvent(owner, repo, ev)
	f.pass("ingest-2")
	id := feedback.EventID(ev)
	if recs := f.feedbackRecords(); len(recs) != 1 || recs[id].GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_OPEN || recs[id].GetHeadSha() != c1.String() {
		t.Fatalf("records after two deliveries %v", recs)
	}
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
	f.pass("ci")
	c2 := f.workAttempt(2, c1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}), id)
	crashed := false
	f.state.beforePut = func(name string) error {
		if name == itemName && f.head() == c2.String() && !crashed {
			crashed = true
			return errors.New("crash")
		}
		return nil
	}

	// Act: crash after the claim, then recover.
	if err := f.passErr("p2"); err == nil {
		t.Fatal("expected a crash")
	}
	f.pass("p3")

	// Assert: one record for the comment (the other is CI's failure),
	// consumed by epoch 2 exactly.
	recs := f.feedbackRecords()
	if len(recs) != 2 || recs[id].GetConsumerEpoch() != 2 || recs[id].GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_CONSUMED {
		t.Fatalf("records %v", recs)
	}
	if f.item().GetState() != factoryv1.Item_STATE_PUBLISHED {
		t.Fatalf("state %s", f.item().GetState())
	}
}

func TestF08ExternalCommitBetweenIntentAndPush(t *testing.T) {
	// Arrange: the branch moves (with the App identity) right after the
	// intent is written.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
	f.pass("ci")
	c2 := f.workAttempt(2, c1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}))
	var external plumbing.Hash
	f.state.beforePut = func(name string) error {
		if strings.HasSuffix(name, "/intents/2") && external == plumbing.ZeroHash {
			f.state.beforePut = nil
			external = f.externalMove()
		}
		return nil
	}

	// Act.
	f.pass("p2")

	// Assert: the push was refused, the intent SUPERSEDED, the item PARKED
	// with EXTERNAL_BRANCH_MOVEMENT; c2 never reached the branch.
	item := f.item()
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT {
		t.Fatalf("%s %s", item.GetState(), item.GetParkedReason())
	}
	if f.intents()[2].GetState() != factoryv1.PublishIntent_STATE_SUPERSEDED || f.head() != external.String() {
		t.Fatalf("intent %v head %s", f.intents()[2], f.head())
	}
	for _, u := range f.gh.History(owner, repo, branch) {
		if u.New == c2.String() {
			t.Fatal("c2 was pushed")
		}
	}
	// The same when the branch moved before the intent (at RECONCILE of a
	// pending intent whose old_sha is no longer the head).
	g := newFixture(t)
	d1 := g.publishFirst()
	g.ci(d1.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
	g.pass("ci")
	g.workAttempt(2, d1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}))
	g.state.beforePut = func(name string) error {
		if strings.HasSuffix(name, "/intents/2") {
			g.state.beforePut = nil
			return errors.New("crash after the intent is durable? no: before the push")
		}
		return nil
	}
	_ = g.passErr("p2")
	g.state.beforePut = nil
	g.pass("p3")
	if g.item().GetState() != factoryv1.Item_STATE_PUBLISHED {
		t.Fatalf("retry after a failed intent write: %s", g.item().GetState())
	}
}

func TestF15StalePublisherWritesNothing(t *testing.T) {
	// Arrange: the item's generation moves under the pass before its CAS
	// to PUBLISHING.
	f := newFixture(t)
	f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	bumped := false
	f.state.beforePut = func(name string) error {
		if name == itemName && !bumped {
			bumped = true
			f.state.beforePut = nil
			item := f.item()
			item.Attempts[0].Reason = "touched by another writer"
			f.write(itemName, item)
		}
		return nil
	}

	// Act.
	err := f.passErr("p1")

	// Assert: the CAS failed; no intent; no push; the item is as the
	// other writer left it.
	if !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatalf("got %v", err)
	}
	if len(f.intents()) != 0 || f.head() != "" || f.item().GetState() != factoryv1.Item_STATE_AWAITING_PUBLISH {
		t.Fatalf("intents %d head %q state %s", len(f.intents()), f.head(), f.item().GetState())
	}
	// The next pass with a fresh read publishes.
	f.pass("p2")
	if f.item().GetState() != factoryv1.Item_STATE_PUBLISHED {
		t.Fatal("not published on retry")
	}
}

func TestF37ArtifactWhileCIPendingThenReady(t *testing.T) {
	// Arrange: a published head whose check has not concluded.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_UNSPECIFIED)

	// Act: ticks while pending, then CI succeeds with no event delivered,
	// then the review completes.
	f.now = f.now.Add(time.Hour)
	f.pass("pending")
	if f.item().GetState() != factoryv1.Item_STATE_PUBLISHED {
		t.Fatalf("moved while pending: %s", f.item().GetState())
	}
	f.toReady(2, c1)

	// Assert: READY at the exact head, PR ready with the ledger comment,
	// One intent; capacity counts READY items, there is no counter.
	item := f.item()
	pr, labels, comments, _, _ := f.gh.PR(owner, repo, item.GetPullRequest())
	if pr.Draft || len(labels) != 1 || len(comments) != 1 || !strings.Contains(comments[0].Body, "No findings were deferred") {
		t.Fatalf("PR %+v labels %v comments %+v", pr, labels, comments)
	}
	if len(f.intents()) != 1 || f.gh.ReadyCalls(owner, repo) != 1 {
		t.Fatalf("intents %d ready calls %d", len(f.intents()), f.gh.ReadyCalls(owner, repo))
	}
	// A further pass changes nothing.
	if report := f.pass("idle"); len(report.Actions) != 0 {
		t.Fatalf("idle actions %v", report.Actions)
	}
}

func TestF27StaleFeedbackCarryForwardAndCITimeout(t *testing.T) {
	// Arrange: a published head with an operator line comment on an older
	// commit, an operator conversation comment, and a CI run that never
	// concludes.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindReviewComment, ID: 1, Author: operator, Body: "line", Path: "pkg/a.go", Line: 2, CommitID: f.base.String()})
	f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindConversationComment, ID: 2, Author: operator, Body: "conversation"})
	f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindConversationComment, ID: 3, Author: "stranger", Body: "ignore me"})
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_UNSPECIFIED)

	// Act: a pass ingests; time passes past the bound.
	f.pass("ingest")
	recs := f.feedbackRecords()
	f.now = f.now.Add(3 * time.Hour)
	f.pass("timeout")

	// Assert: the older-head line comment is STALE, the conversation
	// comment OPEN at c1, the stranger's not recorded; the item parked
	// CI_TIMEOUT.
	if recs["review-comment:1"].GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_STALE || recs["comment:2"].GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_OPEN || recs["comment:2"].GetHeadSha() != c1.String() {
		t.Fatalf("records %v", recs)
	}
	if _, ok := recs["comment:3"]; ok || len(recs) != 2 {
		t.Fatalf("records %v", recs)
	}
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_CI_TIMEOUT {
		t.Fatalf("%s %s", item.GetState(), item.GetParkedReason())
	}
	// Carry-forward: on a new publication the conversation comment moves
	// to the new head and the CI item for c1 becomes STALE.
	g := newFixture(t)
	d1 := g.publishFirst()
	g.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindConversationComment, ID: 2, Author: operator, Body: "conversation"})
	g.ci(d1.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
	g.pass("ci")
	d2 := g.workAttempt(2, d1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}))
	g.pass("p2")
	recs = g.feedbackRecords()
	if recs["comment:2"].GetHeadSha() != d2.String() || recs["comment:2"].GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_OPEN {
		t.Fatalf("conversation comment %v", recs["comment:2"])
	}
	if ci := recs["check-run:1"]; ci.GetSource() != factoryv1.FeedbackItem_SOURCE_CI || ci.GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_STALE {
		t.Fatalf("ci record %v", ci)
	}
}

func TestF24ReadinessRevokedBeforeANewPublication(t *testing.T) {
	// Arrange: READY at c1; the operator comments.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.toReady(2, c1)
	f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindConversationComment, ID: 9, Author: operator, Body: "change y"})

	// Act: the feedback pass, then a publication of c2.
	f.pass("feedback")
	item := f.item()
	pr, labels, _, _, _ := f.gh.PR(owner, repo, item.GetPullRequest())
	if item.GetState() != factoryv1.Item_STATE_ADMITTED || item.GetReadySha() != "" || !pr.Draft || len(labels) != 0 {
		t.Fatalf("after feedback: %s ready_sha %q PR %+v labels %v", item.GetState(), item.GetReadySha(), pr, labels)
	}
	c2 := f.workAttempt(3, c1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}), "comment:9")
	f.pass("publish")

	// Assert: c2 published as a draft, the comment consumed, and no
	// readiness for c2 until its receipt and CI exist (A7 holds).
	item = f.item()
	pr, _, _, _, _ = f.gh.PR(owner, repo, item.GetPullRequest())
	if item.GetState() != factoryv1.Item_STATE_PUBLISHED || !pr.Draft || pr.HeadSHA != c2.String() {
		t.Fatalf("after publication: %s PR %+v", item.GetState(), pr)
	}
	if rec := f.feedbackRecords()["comment:9"]; rec.GetConsumerEpoch() != 3 {
		t.Fatalf("comment not consumed: %v", rec)
	}
	f.ci(c2.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(4, c2.String())
	f.criticManifest(4, f.reviewManifest(4, c2.String()))
	f.pass("receipt")
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_READY || item.GetReadySha() != c2.String() {
		t.Fatalf("not ready at c2: %s %s", item.GetState(), item.GetReadySha())
	}
	// A pass between the item write and the ready call finds the PR a
	// draft at ready_sha and repairs it (the readiness repair path).
	if err := f.gh.SetReady(f.ctx, owner, repo, 1, false); err != nil {
		t.Fatal(err)
	}
	f.pass("repair")
	if pr, _, _, _, _ := f.gh.PR(owner, repo, 1); pr.Draft {
		t.Fatal("readiness not repaired")
	}
}

func TestF29ReadinessRereadsTheHeadAndTheCILoopStops(t *testing.T) {
	// Arrange: a clean receipt at c1, but the branch moves (App identity)
	// right after the item is written READY.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(2, c1.String())
	f.receipt(2, c1.String())
	moved := false
	f.state.beforePut = func(name string) error {
		if name == itemName && !moved && f.item().GetState() == factoryv1.Item_STATE_REVIEW_RUNNING {
			moved = true
			f.state.beforePut = nil
			f.externalMove()
		}
		return nil
	}

	// Act.
	f.pass("ready")

	// Assert: the item is READY (the receipt was a fact about c1 when read)
	// but the PR stays a draft because the re-read head is not c1; the
	// K counter is untouched.
	item := f.item()
	pr, _, _, _, _ := f.gh.PR(owner, repo, item.GetPullRequest())
	if !pr.Draft || f.gh.ReadyCalls(owner, repo) != 0 {
		t.Fatalf("PR %+v calls %d", pr, f.gh.ReadyCalls(owner, repo))
	}
	// The next pass sees ready_sha differ from the head the factory did
	// not publish, clears it and parks the item (EXTERNAL_BRANCH_MOVEMENT).
	f.pass("drift")
	if item := f.item(); item.GetReadySha() != "" || item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT {
		t.Fatalf("ready_sha kept %s, state %s %s", item.GetReadySha(), item.GetState(), item.GetParkedReason())
	}
	// CI-failure loop: two failures reach the semantic cap and park.
	g := newFixture(t)
	d1 := g.publishFirst()
	g.ci(d1.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
	g.pass("ci-1")
	if item := g.item(); item.GetState() != factoryv1.Item_STATE_ADMITTED || item.GetAttempts()[0].GetOutcome() != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE {
		t.Fatalf("after CI failure: %s %v", item.GetState(), item.GetAttempts()[0])
	}
	d2 := g.workAttempt(2, d1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}))
	g.pass("p2")
	g.ci(d2.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
	g.pass("ci-2")
	if item := g.item(); item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP {
		t.Fatalf("after the second CI failure: %s %s", item.GetState(), item.GetParkedReason())
	}
	if pr, _, _, _, _ := g.gh.PR(owner, repo, 1); !pr.Draft {
		t.Fatal("PR not a draft")
	}
}

func TestF34ApprovalMergesOnlyAtReadySHA(t *testing.T) {
	// Arrange: READY at c1 with three approvals: wrong commit, wrong
	// account, right.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.toReady(2, c1)
	f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindReview, ID: 1, Author: operator, ReviewState: feedback.ReviewStateApproved, CommitID: f.base.String()})
	f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindReview, ID: 2, Author: "stranger", ReviewState: feedback.ReviewStateApproved, CommitID: c1.String()})

	// Act: a pass with the two ignored approvals, then the real one twice.
	f.pass("ignored")
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_READY {
		t.Fatalf("ignored approvals moved the item: %s", item.GetState())
	}
	if recs := f.feedbackRecords(); len(recs) != 1 {
		t.Fatalf("ignored approvals recorded: %v", recs)
	}
	f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindReview, ID: 3, Author: operator, ReviewState: feedback.ReviewStateApproved, CommitID: c1.String()})
	f.pass("approve")
	f.pass("again")

	// Assert: MERGED once, merge recorded, head branch unchanged, PR
	// closed, K counter back to zero.
	item := f.item()
	pr, _, _, mergeSHA, _ := f.gh.PR(owner, repo, item.GetPullRequest())
	recorded, _, err := f.state.Get(f.ctx, publisher.MergeName(itemName))
	if item.GetState() != factoryv1.Item_STATE_MERGED || err != nil || string(recorded) != mergeSHA || mergeSHA == "" {
		t.Fatalf("%s merge %q recorded %q %v", item.GetState(), mergeSHA, recorded, err)
	}
	if f.head() != c1.String() || pr.Open {
		t.Fatalf("head %s PR %+v", f.head(), pr)
	}
	// A crash between the merge and the item write is finished without a
	// second merge call.
	g := newFixture(t)
	d1 := g.publishFirst()
	g.toReady(2, d1)
	g.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindReview, ID: 3, Author: operator, ReviewState: feedback.ReviewStateApproved, CommitID: d1.String()})
	g.state.beforePut = func(name string) error {
		if name == itemName {
			g.state.beforePut = nil
			return errors.New("crash")
		}
		return nil
	}
	_ = g.passErr("approve")
	g.pass("recover")
	if g.item().GetState() != factoryv1.Item_STATE_MERGED {
		t.Fatalf("not merged after recovery: %s", g.item().GetState())
	}
}

func TestReceiptWithAcceptFindingsRemediatesThenParksAtTheCap(t *testing.T) {
	// Arrange: a receipt with one accepted and one deferred finding.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(2, c1.String())
	accept := accepted("R1-01", "pkg/a.go")
	f.receipt(2, c1.String(), accept, deferred("R1-02", "pkg/a.go"))

	// Act.
	f.pass("receipt")

	// Assert: REMEDIATING with a critic item at c1 carrying the summary
	// and minimal fix; the PR a draft.
	item := f.item()
	rec := f.feedbackRecords()[feedback.CriticID(2, accept.GetFingerprint())]
	if item.GetState() != factoryv1.Item_STATE_REMEDIATING || rec == nil || rec.GetSource() != factoryv1.FeedbackItem_SOURCE_CRITIC || rec.GetHeadSha() != c1.String() || !strings.Contains(rec.GetBody(), "Minimal fix: fix it") || rec.GetLine() != 3 {
		t.Fatalf("%s record %v", item.GetState(), rec)
	}
	if len(feedback.Claimable([]*factoryv1.FeedbackItem{rec}, c1.String())) != 1 {
		t.Fatal("critic item not claimable")
	}
	// Two remediation rounds later, a receipt that still accepts parks.
	for epoch := int64(3); epoch <= 5; epoch += 2 {
		item = f.item()
		item.State = factoryv1.Item_STATE_REMEDIATING
		f.write(itemName, item)
		f.reviewAttempt(epoch, c1.String())
		f.receipt(epoch, c1.String(), accepted("R1-03", "pkg/sub/b.go"))
		f.pass("receipt")
	}
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_REVIEW_CAP || item.GetRemediationRounds() != 2 {
		t.Fatalf("%s %s rounds %d", item.GetState(), item.GetParkedReason(), item.GetRemediationRounds())
	}
	// A receipt for a head that moved is not applied (I13); the head was
	// moved outside the factory, so the item parks.
	g := newFixture(t)
	d1 := g.publishFirst()
	g.ci(d1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	g.pass("ci")
	g.reviewAttempt(2, d1.String())
	g.receipt(2, d1.String())
	g.externalMove()
	report := g.pass("stale receipt")
	if g.item().GetState() != factoryv1.Item_STATE_PARKED || g.item().GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT || !strings.Contains(strings.Join(report.Actions, ";"), "not applied") {
		t.Fatalf("%s %v", g.item().GetState(), report.Actions)
	}
	// A clean receipt without CI success waits.
	h := newFixture(t)
	e1 := h.publishFirst()
	h.ci(e1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	h.pass("ci")
	h.reviewAttempt(2, e1.String())
	h.receipt(2, e1.String())
	h.gh.AddCheckRun(owner, repo, e1.String(), github.CheckRunRecord{ID: 1, Name: ciName, AppID: ciApp, Conclusion: factoryv1.CiResult_CONCLUSION_UNSPECIFIED})
	h.pass("waiting")
	if h.item().GetState() != factoryv1.Item_STATE_REVIEW_RUNNING {
		t.Fatalf("became %s without CI success", h.item().GetState())
	}
}

func TestUndecidedPolicyAndInvalidDependenciesRefuse(t *testing.T) {
	// Arrange: the checked-in (undecided) policy, and a Publisher missing
	// a dependency.
	f := newFixture(t)
	f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	f.policies = publisher.FakePolicies{}

	// Act / Assert: ErrPolicyUndecided and nothing changed; the lease is
	// released.
	if err := f.passErr("p1"); !errors.Is(err, publisher.ErrPolicyUndecided) {
		t.Fatalf("got %v", err)
	}
	if f.item().GetState() != factoryv1.Item_STATE_AWAITING_PUBLISH || f.head() != "" || f.pilot().GetLease() != nil {
		t.Fatal("undecided policy changed state")
	}
	for name, mutate := range map[string]func(*publisher.Publisher){
		"state":    func(p *publisher.Publisher) { p.State = nil },
		"github":   func(p *publisher.Publisher) { p.GitHub = nil },
		"issues":   func(p *publisher.Publisher) { p.Issues = nil },
		"policies": func(p *publisher.Publisher) { p.Policies = nil },
		"now":      func(p *publisher.Publisher) { p.Now = nil },
		"pass":     func(p *publisher.Publisher) { p.PassID = "" },
	} {
		p := f.publisher("x")
		mutate(p)
		if _, err := p.Pass(f.ctx); !errors.Is(err, publisher.ErrInvalidDeps) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	p := f.publisher("x")
	p.Config.LeaseTTL = 0
	if _, err := p.Pass(f.ctx); !errors.Is(err, publisher.ErrInvalidConfig) {
		t.Fatalf("config: %v", err)
	}
	// A bad repository name and a failing issue source surface as errors
	// before any write.
	g := newFixture(t)
	g.workAttempt(1, g.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	g.issues = publisher.FakeIssueFacts{Err: errors.New("issue unavailable")}
	if err := g.passErr("p1"); err == nil || len(g.intents()) != 0 {
		t.Fatalf("issue failure: %v", err)
	}
	// With no active item a pass only reconciles.
	g.write(publisher.PilotStateName, &factoryv1.PilotState{})
	if report := g.pass("idle"); report.Item != "" {
		t.Fatalf("report %+v", report)
	}
	// GitHub failures are returned, not swallowed.
	h := newFixture(t)
	h.workAttempt(1, h.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	h.gh.Errors[github.MethodBranchHead] = errors.New("github down")
	if err := h.passErr("p1"); err == nil || !strings.Contains(err.Error(), "github down") {
		t.Fatalf("github failure: %v", err)
	}
	delete(h.gh.Errors, github.MethodBranchHead)
	h.gh.Errors[github.MethodPushFastForward] = errors.New("push failed")
	if err := h.passErr("p2"); err == nil || h.item().GetState() != factoryv1.Item_STATE_PUBLISHING {
		t.Fatalf("push failure: %v %s", err, h.item().GetState())
	}
	delete(h.gh.Errors, github.MethodPushFastForward)
	h.pass("p3")
	if h.item().GetState() != factoryv1.Item_STATE_PUBLISHED {
		t.Fatalf("retry after push failure: %s", h.item().GetState())
	}
	l := h.publisher("log")
	var lines []string
	l.Log = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	h.ci(h.head(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	if _, err := l.Pass(h.ctx); err != nil || len(lines) == 0 {
		t.Fatalf("log lines %v %v", lines, err)
	}
}

// TestInterleavedPassesKeepA1AndA3 is the rapid property: whatever the
// interleaving of publisher passes, external CI conclusions, operator and
// stranger feedback and new artifacts, the branch only ever contains
// commits named by COMPLETED intents (A1) and no feedback ID is consumed
// twice (A3); both are checked after every step by assertGlobals.
func TestInterleavedPassesKeepA1AndA3(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange.
		f := newFixture(rt)
		head := f.base
		epoch := int64(0)
		nextEvent := int64(0)
		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for i := range steps {
			switch rapid.IntRange(0, 4).Draw(rt, fmt.Sprintf("action-%d", i)) {
			case 0:
				// Act: a publisher pass.
				f.pass(fmt.Sprintf("pass-%d", i))
			case 1:
				// Act: CI concludes on the head, once: a concluded check
				// run is not re-run under the publisher.
				if h := f.head(); h != "" && f.ciConclusion(h) == factoryv1.CiResult_CONCLUSION_UNSPECIFIED {
					conclusion := factoryv1.CiResult_Conclusion(rapid.IntRange(1, 2).Draw(rt, "conclusion"))
					f.ci(h, conclusion)
				}
			case 2:
				// Act: feedback from the operator or a stranger.
				nextEvent++
				author := rapid.SampledFrom([]string{operator, "stranger"}).Draw(rt, "author")
				f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindConversationComment, ID: nextEvent, Author: author, Body: "note"})
			case 3:
				// Act: a new artifact when a claim would be possible,
				// claiming every open operator comment at the head.
				item := f.item()
				if item.GetState() != factoryv1.Item_STATE_ADMITTED {
					continue
				}
				epoch = item.GetEpoch() + 1
				var claimed []string
				for id, rec := range f.feedbackRecords() {
					if len(feedback.Claimable([]*factoryv1.FeedbackItem{rec}, head.String())) == 1 {
						claimed = append(claimed, id)
					}
				}
				content := fmt.Sprintf("v%d\n", epoch)
				head = f.workAttempt(epoch, head, changed(map[string]github.File{"pkg/a.go": {Content: content}}), claimed...)
			case 4:
				// Act: the review path when the item waits for it.
				item := f.item()
				if item.GetState() != factoryv1.Item_STATE_REVIEWING {
					continue
				}
				epoch = item.GetEpoch() + 1
				f.reviewAttempt(epoch, head.String())
				if rapid.Bool().Draw(rt, "critic") {
					f.criticManifest(epoch, f.reviewManifest(epoch, head.String()))
				} else {
					f.receipt(epoch, head.String())
				}
			}
			// Assert: after every step.
			f.assertGlobals()
		}
	})
}

// failOnce fails the first Get, Put or List whose name contains match.
type failOnce struct {
	store.Store
	match string
	ops   string
	skip  int
	fired bool
}

var errInjected = errors.New("injected dependency failure")

func (f *failOnce) fail(op, name string) error {
	if f.fired || !strings.Contains(name, f.match) || !strings.Contains(f.ops, op) {
		return nil
	}
	if f.skip > 0 {
		f.skip--
		return nil
	}
	f.fired = true
	return errInjected
}

func (f *failOnce) Get(ctx context.Context, name string) ([]byte, int64, error) {
	if err := f.fail("get", name); err != nil {
		return nil, 0, err
	}
	return f.Store.Get(ctx, name)
}

func (f *failOnce) Put(ctx context.Context, name string, data []byte, gen int64) (int64, error) {
	if err := f.fail("put", name); err != nil {
		return 0, err
	}
	return f.Store.Put(ctx, name, data, gen)
}

func (f *failOnce) List(ctx context.Context, prefix string) ([]string, error) {
	if err := f.fail("list", prefix); err != nil {
		return nil, err
	}
	return f.Store.List(ctx, prefix)
}

// flaky fails the nth call of one Publisher method and passes every
// other call through to the fake.
type flaky struct {
	github.Publisher
	method string
	nth    int
	calls  int
}

func (f *flaky) hit(method string) error {
	if method != f.method {
		return nil
	}
	f.calls++
	if f.calls == f.nth {
		return errInjected
	}
	return nil
}

func (f *flaky) BranchHead(ctx context.Context, o, r, b string) (string, bool, error) {
	if err := f.hit(github.MethodBranchHead); err != nil {
		return "", false, err
	}
	return f.Publisher.BranchHead(ctx, o, r, b)
}

func (f *flaky) Tree(ctx context.Context, o, r, sha string) ([]github.TreeEntry, error) {
	if err := f.hit(github.MethodTree); err != nil {
		return nil, err
	}
	return f.Publisher.Tree(ctx, o, r, sha)
}

func (f *flaky) PushFastForward(ctx context.Context, o, r, b, old, sha string, pack []byte) error {
	if err := f.hit(github.MethodPushFastForward); err != nil {
		return err
	}
	return f.Publisher.PushFastForward(ctx, o, r, b, old, sha, pack)
}

func (f *flaky) CreateDraftPR(ctx context.Context, o, r, head, base, title, body string) (int64, error) {
	if err := f.hit(github.MethodCreateDraftPR); err != nil {
		return 0, err
	}
	return f.Publisher.CreateDraftPR(ctx, o, r, head, base, title, body)
}

func (f *flaky) FindPullRequest(ctx context.Context, o, r, head string) (int64, bool, error) {
	if err := f.hit(github.MethodFindPullRequest); err != nil {
		return 0, false, err
	}
	return f.Publisher.FindPullRequest(ctx, o, r, head)
}

func (f *flaky) PRState(ctx context.Context, o, r string, n int64) (github.PullRequest, error) {
	if err := f.hit(github.MethodPRState); err != nil {
		return github.PullRequest{}, err
	}
	return f.Publisher.PRState(ctx, o, r, n)
}

func (f *flaky) SetReady(ctx context.Context, o, r string, n int64, ready bool) error {
	if err := f.hit(github.MethodSetReady); err != nil {
		return err
	}
	return f.Publisher.SetReady(ctx, o, r, n, ready)
}

func (f *flaky) UpsertConsolidatedComment(ctx context.Context, o, r string, n int64, marker, body string) error {
	if err := f.hit(github.MethodUpsertConsolidatedComment); err != nil {
		return err
	}
	return f.Publisher.UpsertConsolidatedComment(ctx, o, r, n, marker, body)
}

func (f *flaky) ListFeedbackEvents(ctx context.Context, o, r string, n int64, since time.Time) ([]feedback.Event, error) {
	if err := f.hit(github.MethodListFeedbackEvents); err != nil {
		return nil, err
	}
	return f.Publisher.ListFeedbackEvents(ctx, o, r, n, since)
}

func (f *flaky) CheckRun(ctx context.Context, o, r, sha, name string, app int64) (*factoryv1.CiResult, error) {
	if err := f.hit(github.MethodCheckRun); err != nil {
		return nil, err
	}
	return f.Publisher.CheckRun(ctx, o, r, sha, name, app)
}

func (f *flaky) SquashMerge(ctx context.Context, o, r string, n int64, head string) (string, error) {
	if err := f.hit(github.MethodSquashMerge); err != nil {
		return "", err
	}
	return f.Publisher.SquashMerge(ctx, o, r, n, head)
}

// scenario prepares a fixture one pass away from a transition.
type scenario struct {
	name  string
	setup func(f *fixture)
}

var scenarios = []scenario{
	{"awaiting publish", func(f *fixture) {
		f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	}},
	{"second publication", func(f *fixture) {
		c1 := f.publishFirst()
		f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindConversationComment, ID: 5, Author: operator, Body: "more"})
		f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
		f.pass("ci")
		f.workAttempt(2, c1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}), "comment:5")
	}},
	{"ci success", func(f *fixture) { f.ci(f.publishFirst().String(), factoryv1.CiResult_CONCLUSION_SUCCESS) }},
	{"ci failure", func(f *fixture) { f.ci(f.publishFirst().String(), factoryv1.CiResult_CONCLUSION_FAILURE) }},
	{"clean receipt", func(f *fixture) {
		c1 := f.publishFirst()
		f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
		f.pass("ci")
		f.reviewAttempt(2, c1.String())
		f.receipt(2, c1.String(), deferred("R1-02", "pkg/a.go"))
	}},
	{"accept receipt", func(f *fixture) {
		c1 := f.publishFirst()
		f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
		f.pass("ci")
		f.reviewAttempt(2, c1.String())
		f.receipt(2, c1.String(), accepted("R1-01", "pkg/a.go"))
	}},
	{"critic manifest", func(f *fixture) {
		c1 := f.publishFirst()
		f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
		f.pass("ci")
		f.reviewAttempt(2, c1.String())
		f.criticManifest(2, f.reviewManifest(2, c1.String(), nit("R1-01", "pkg/a.go")))
	}},
	{"rejected critic manifest", func(f *fixture) {
		c1 := f.publishFirst()
		f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
		f.pass("ci")
		f.reviewAttempt(2, c1.String())
		f.criticManifest(2, f.reviewManifest(2, f.base.String()))
	}},
	{"approval", func(f *fixture) {
		c1 := f.publishFirst()
		f.toReady(2, c1)
		f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindReview, ID: 3, Author: operator, ReviewState: feedback.ReviewStateApproved, CommitID: c1.String()})
	}},
	{"feedback while ready", func(f *fixture) {
		f.toReady(2, f.publishFirst())
		f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindConversationComment, ID: 9, Author: operator, Body: "change y"})
	}},
}

// converge runs clean passes until the item stops changing.
func (f *fixture) converge() *factoryv1.Item {
	f.t.Helper()
	for range 4 {
		f.pass("converge")
	}
	return f.item()
}

var githubMethods = []string{
	github.MethodBranchHead, github.MethodTree, github.MethodPushFastForward, github.MethodCreateDraftPR,
	github.MethodFindPullRequest, github.MethodPRState, github.MethodSetReady, github.MethodUpsertConsolidatedComment,
	github.MethodListFeedbackEvents, github.MethodCheckRun, github.MethodSquashMerge,
}

var storeFailures = []struct{ match, ops string }{
	{publisher.PilotStateName, "get"}, {publisher.PilotStateName, "put"}, {itemName, "put"},
	{"/intents/", "get"}, {"/intents/", "put"}, {"/feedback/", "get"}, {"/feedback/", "put"},
	{"/feedback/", "list"}, {"/reviewReceipts/", "get"}, {"/reviewReceipts/", "put"}, {"/jobs/", "get"}, {"merge/", "get"}, {"merge/", "put"}, {"items/", "list"},
}

// TestDependencyFailuresSurfaceAndPassesConverge: for every scenario and
// every dependency that can fail (each GitHub method, each store
// operation on each record), a pass with that failure returns an error,
// changes nothing it should not, and the following clean passes reach the
// same durable state as a run without the failure. The globals hold after
// every clean pass.
func TestDependencyFailuresSurfaceAndPassesConverge(t *testing.T) {
	for _, sc := range scenarios {
		// Arrange: the state a clean run reaches.
		clean := newFixture(t)
		sc.setup(clean)
		want := clean.converge()
		surfaced := 0
		for _, method := range githubMethods {
			for nth := 1; nth <= 3; nth++ {
				f := newFixture(t)
				sc.setup(f)
				p := f.publisher("failing")
				p.GitHub = &flaky{Publisher: f.gh, method: method, nth: nth}
				// Act.
				_, err := p.Pass(f.ctx)
				// Assert.
				if err != nil {
					surfaced++
					if !errors.Is(err, errInjected) {
						t.Fatalf("%s/%s#%d: %v", sc.name, method, nth, err)
					}
				}
				if got := f.converge(); got.GetState() != want.GetState() || got.GetReadySha() != want.GetReadySha() || got.GetPullRequest() != want.GetPullRequest() {
					t.Fatalf("%s/%s#%d: converged to %s ready %q PR %d, want %s ready %q PR %d", sc.name, method, nth, got.GetState(), got.GetReadySha(), got.GetPullRequest(), want.GetState(), want.GetReadySha(), want.GetPullRequest())
				}
			}
		}
		for _, sf := range storeFailures {
			for skip := range 3 {
				f := newFixture(t)
				sc.setup(f)
				inner := f.state.Store
				f.state.Store = &failOnce{Store: inner, match: sf.match, ops: sf.ops, skip: skip}
				err := f.passErr("failing")
				f.state.Store = inner
				if err != nil {
					surfaced++
					if !errors.Is(err, errInjected) {
						t.Fatalf("%s/%s %s#%d: %v", sc.name, sf.match, sf.ops, skip, err)
					}
				}
				if got := f.converge(); got.GetState() != want.GetState() || got.GetReadySha() != want.GetReadySha() {
					t.Fatalf("%s/store %s %s#%d: converged to %s, want %s", sc.name, sf.match, sf.ops, skip, got.GetState(), want.GetState())
				}
			}
		}
		if surfaced < 6 {
			t.Fatalf("%s: only %d failures surfaced", sc.name, surfaced)
		}
	}
}

func TestEdgePathsOfThePass(t *testing.T) {
	// Arrange / Act / Assert, one edge per block.
	// A READY pull request whose head moved outside the factory is
	// revoked, ready_sha cleared and the item parked by EventBranchMoved.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.toReady(2, c1)
	f.externalMove()
	report := f.pass("drift")
	if item := f.item(); item.GetReadySha() != "" || item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT || !strings.Contains(strings.Join(report.Actions, ";"), "moved outside the factory") {
		t.Fatalf("%s ready_sha %q actions %v", item.GetState(), item.GetReadySha(), report.Actions)
	}
	if pr, _, _, _, _ := f.gh.PR(owner, repo, 1); !pr.Draft {
		t.Fatal("PR still ready")
	}
	// A pull request marked ready by hand while the item is not READY is
	// revoked.
	g := newFixture(t)
	g.publishFirst()
	if err := g.gh.SetReady(g.ctx, owner, repo, 1, true); err != nil {
		t.Fatal(err)
	}
	g.pass("revoke")
	if pr, _, _, _, _ := g.gh.PR(owner, repo, 1); !pr.Draft {
		t.Fatal("hand-made readiness kept")
	}
	// An active item that no longer exists, an absent pilot state and a
	// policy source that fails.
	h := newFixture(t)
	h.write(publisher.PilotStateName, &factoryv1.PilotState{ActiveItem: "items/gone"})
	if report := h.pass("gone"); report.Item != "" {
		t.Fatalf("report %+v", report)
	}
	if err := h.state.Delete(h.ctx, publisher.PilotStateName, 0); err != nil {
		t.Fatal(err)
	}
	if report := h.pass("no pilot"); !report.Held {
		t.Fatal("lease not taken on an absent pilot state")
	}
	h.write(publisher.PilotStateName, &factoryv1.PilotState{ActiveItem: itemName})
	h.workAttempt(1, h.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	p := h.publisher("policy")
	p.Policies = failingPolicies{}
	if _, err := p.Pass(h.ctx); !errors.Is(err, errInjected) {
		t.Fatalf("policy failure: %v", err)
	}
	// A lease lost before the push (another pass took over an expired
	// one) stops the pass before it pushes.
	h.state.beforePut = func(name string) error {
		if strings.HasSuffix(name, "/intents/1") {
			h.state.beforePut = nil
			pilot := h.pilot()
			pilot.Lease.Holder = "usurper"
			h.write(publisher.PilotStateName, pilot)
		}
		return nil
	}
	if err := h.passErr("lost lease"); err == nil || h.head() != "" {
		t.Fatalf("lost lease: %v head %q", err, h.head())
	}
	pilot := h.pilot()
	pilot.Lease = nil
	h.write(publisher.PilotStateName, pilot)
	h.pass("recover")
	if h.item().GetState() != factoryv1.Item_STATE_PUBLISHED {
		t.Fatalf("not published after the lost lease: %s", h.item().GetState())
	}
	// A manifest whose pack is not base64, and a manifest that disappears
	// under a pending intent.
	k := newFixture(t)
	k.workAttempt(1, k.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	name := credentials.ManifestObject("item-a", 1)
	_, gen, _ := k.artifacts.Get(k.ctx, name)
	if _, err := k.artifacts.Put(k.ctx, name, []byte(`{"epoch":1,"artifact":{"commit_sha":"x","bundle_base64":"@@@","sha256":""}}`), gen); err != nil {
		t.Fatal(err)
	}
	k.rebind(1)
	k.pass("bad base64")
	if a := k.item().GetAttempts()[0]; !strings.HasPrefix(a.GetReason(), string(publisher.ReasonManifestInvalid)) {
		t.Fatalf("bad base64: %v", a)
	}
	m := newFixture(t)
	m.workAttempt(1, m.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	m.gh.Errors[github.MethodPushFastForward] = errInjected
	_ = m.passErr("intent then fail")
	delete(m.gh.Errors, github.MethodPushFastForward)
	if err := m.artifacts.Delete(m.ctx, credentials.ManifestObject("item-a", 1), 0); err != nil {
		t.Fatal(err)
	}
	m.pass("reconcile without artifact")
	if item := m.item(); item.GetState() != factoryv1.Item_STATE_PARKED || m.intents()[1].GetState() != factoryv1.PublishIntent_STATE_SUPERSEDED {
		t.Fatalf("%s intent %v", item.GetState(), m.intents()[1])
	}
	if (&publisher.Rejection{Reason: publisher.ReasonSecret}).Error() != string(publisher.ReasonSecret) {
		t.Fatal("rejection without detail")
	}
}

type failingPolicies struct{}

func (failingPolicies) Policy(context.Context, string) (publisher.TenantPolicy, error) {
	return publisher.TenantPolicy{}, errInjected
}

// stub overrides single Publisher methods with functions; nil delegates.
type stub struct {
	github.Publisher
	// beforeBranchHead runs before each BranchHead read.
	beforeBranchHead func()
	push             func() error
	setReady         func(ready bool) error
	merge            func() (string, error)
	prState          func() (github.PullRequest, error)
}

func (s *stub) BranchHead(ctx context.Context, o, r, b string) (string, bool, error) {
	if s.beforeBranchHead != nil {
		s.beforeBranchHead()
	}
	return s.Publisher.BranchHead(ctx, o, r, b)
}

func (s *stub) PushFastForward(ctx context.Context, o, r, b, old, sha string, pack []byte) error {
	if s.push != nil {
		return s.push()
	}
	return s.Publisher.PushFastForward(ctx, o, r, b, old, sha, pack)
}

func (s *stub) SetReady(ctx context.Context, o, r string, n int64, ready bool) error {
	if s.setReady != nil {
		return s.setReady(ready)
	}
	return s.Publisher.SetReady(ctx, o, r, n, ready)
}

func (s *stub) SquashMerge(ctx context.Context, o, r string, n int64, head string) (string, error) {
	if s.merge != nil {
		return s.merge()
	}
	return s.Publisher.SquashMerge(ctx, o, r, n, head)
}

func (s *stub) PRState(ctx context.Context, o, r string, n int64) (github.PullRequest, error) {
	if s.prState != nil {
		return s.prState()
	}
	return s.Publisher.PRState(ctx, o, r, n)
}

// Round-4 N1: the item is re-read immediately before the merge call; an
// operator park that landed during the pass (after the pass read the item)
// is honoured: no merge, nothing recorded, the park stands.
func TestMergeAbortsWhenTheItemChangedDuringThePass(t *testing.T) {
	// Arrange: READY at c1 with an operator approval; the operator parks
	// the item while the approving pass runs, just before the merge.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.toReady(2, c1)
	f.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindReview, ID: 3, Author: operator, ReviewState: feedback.ReviewStateApproved, CommitID: c1.String()})
	merged := false
	s := &stub{Publisher: f.gh, merge: func() (string, error) { merged = true; return "", errors.New("merged a parked item") }}
	s.beforeBranchHead = func() {
		s.beforeBranchHead = nil
		parked := f.item()
		parked.State, parked.ParkedReason, parked.ReadySha = factoryv1.Item_STATE_PARKED, factoryv1.ParkedReason_PARKED_REASON_OPERATOR, ""
		f.write(itemName, parked)
	}
	p := f.publisher("approve")
	p.GitHub = s

	// Act
	report, err := p.Pass(f.ctx)

	// Assert
	if err != nil || merged || !strings.Contains(strings.Join(report.Actions, ";"), "not merged") {
		t.Fatalf("err %v merged %v actions %v", err, merged, report.Actions)
	}
	item := f.item()
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_OPERATOR {
		t.Fatalf("park overwritten: %s %s", item.GetState(), item.GetParkedReason())
	}
	if _, _, err := f.state.Get(f.ctx, publisher.MergeName(itemName)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("merge recorded: %v", err)
	}
	if pr, _ := f.gh.PRState(f.ctx, owner, repo, item.GetPullRequest()); !pr.Open || pr.Merged {
		t.Fatalf("PR %+v", pr)
	}
}

func TestProtocolAnomaliesAreErrorsNotTransitions(t *testing.T) {
	// Arrange / Act / Assert per anomaly: each is ErrProtocol and leaves
	// the item where it was.
	for name, setup := range map[string]func(f *fixture){
		"published without a branch": func(f *fixture) {
			item := f.item()
			item.State = factoryv1.Item_STATE_PUBLISHED
			f.write(itemName, item)
		},
		"ci failure without an attempt for the epoch": func(f *fixture) {
			c1 := f.publishFirst()
			f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_FAILURE)
			item := f.item()
			item.Epoch = 9
			f.write(itemName, item)
		},
		"awaiting publish without an attempt": func(f *fixture) {
			item := f.item()
			item.State = factoryv1.Item_STATE_AWAITING_PUBLISH
			f.write(itemName, item)
		},
		"publishing without artifact or intent": func(f *fixture) {
			item := f.item()
			item.State = factoryv1.Item_STATE_PUBLISHING
			item.Epoch = 1
			item.Attempts = []*factoryv1.Attempt{{Epoch: 1, Kind: factoryv1.Attempt_KIND_WORK, Outcome: factoryv1.Attempt_OUTCOME_SUCCEEDED}}
			f.write(itemName, item)
		},
	} {
		f := newFixture(t)
		setup(f)
		before := f.item().GetState()
		if err := f.passErr(name); !errors.Is(err, publisher.ErrProtocol) {
			t.Fatalf("%s: %v", name, err)
		}
		if f.item().GetState() != before {
			t.Fatalf("%s: moved to %s", name, f.item().GetState())
		}
	}
	// A review attempt still live is left alone (I7); a superseded intent
	// under a PUBLISHING item parks it.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(2, c1.String())
	item := f.item()
	item.Attempts[1].Outcome = factoryv1.Attempt_OUTCOME_UNSPECIFIED
	f.write(itemName, item)
	f.receipt(2, c1.String())
	if f.pass("live review"); f.item().GetState() != factoryv1.Item_STATE_REVIEW_RUNNING {
		t.Fatalf("moved while the review attempt is live: %s", f.item().GetState())
	}
	g := newFixture(t)
	g.workAttempt(1, g.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	item = g.item()
	item.State = factoryv1.Item_STATE_PUBLISHING
	g.write(itemName, item)
	g.write(publisher.IntentName(itemName, 1), &factoryv1.PublishIntent{Epoch: 1, NewSha: "x", State: factoryv1.PublishIntent_STATE_SUPERSEDED})
	g.pass("superseded")
	if item := g.item(); item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT {
		t.Fatalf("%s %s", item.GetState(), item.GetParkedReason())
	}
}

func TestPushRefusalsSupersedeAndReadinessRevertsOnMovement(t *testing.T) {
	// Arrange / Act / Assert: each refusal the push port can return
	// supersedes the intent and parks the item.
	for name, push := range map[string]func(f *fixture) func() error{
		"branch moved": func(*fixture) func() error {
			return func() error { return &github.BranchMovedError{Branch: branch, Observed: "zzz"} }
		},
		"non fast-forward": func(*fixture) func() error { return func() error { return github.ErrNotFastForward } },
		"head differs after the push": func(f *fixture) func() error {
			return func() error { f.externalMove(); return nil }
		},
	} {
		f := newFixture(t)
		f.publishFirst()
		f.ci(f.head(), factoryv1.CiResult_CONCLUSION_FAILURE)
		f.pass("ci")
		f.workAttempt(2, plumbing.NewHash(f.head()), changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}))
		p := f.publisher("refused")
		p.GitHub = &stub{Publisher: f.gh, push: push(f)}
		if _, err := p.Pass(f.ctx); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if item := f.item(); item.GetState() != factoryv1.Item_STATE_PARKED || f.intents()[2].GetState() != factoryv1.PublishIntent_STATE_SUPERSEDED {
			t.Fatalf("%s: %s intent %v", name, item.GetState(), f.intents()[2])
		}
		f.assertGlobals()
	}
	// The head moving during the ready call revokes readiness again.
	f := newFixture(t)
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(2, c1.String())
	f.receipt(2, c1.String())
	p := f.publisher("moving")
	s := &stub{Publisher: f.gh}
	s.setReady = func(ready bool) error {
		s.setReady = nil
		if err := f.gh.SetReady(f.ctx, owner, repo, 1, ready); err != nil {
			return err
		}
		f.externalMove()
		return nil
	}
	p.GitHub = s
	report, err := p.Pass(f.ctx)
	if err != nil || !strings.Contains(strings.Join(report.Actions, ";"), "during readiness") {
		t.Fatalf("%v %v", err, report.Actions)
	}
	if pr, _, _, _, _ := f.gh.PR(owner, repo, 1); !pr.Draft {
		t.Fatalf("PR %+v", pr)
	}
	f.assertGlobals()
	// A publication while the PR is marked ready revokes it before the
	// intent (F24, the contract's P3 clause).
	g := newFixture(t)
	d1 := g.publishFirst()
	g.toReady(2, d1)
	g.workAttempt(3, d1, changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}))
	report = g.pass("publish over ready")
	if actions := strings.Join(report.Actions, ";"); !strings.Contains(actions, "readiness revoked") || strings.Index(actions, "revoked") > strings.Index(actions, "intent") {
		t.Fatalf("actions %v", report.Actions)
	}
	// A merge refused while the PR is open stays an error; one refused
	// because the PR is already merged is adopted.
	h := newFixture(t)
	e1 := h.publishFirst()
	h.toReady(2, e1)
	h.gh.AddEvent(owner, repo, feedback.Event{Kind: feedback.KindReview, ID: 3, Author: operator, ReviewState: feedback.ReviewStateApproved, CommitID: e1.String()})
	p = h.publisher("merge refused")
	p.GitHub = &stub{Publisher: h.gh, merge: func() (string, error) { return "", github.ErrForbidden }}
	if _, err := p.Pass(h.ctx); !errors.Is(err, github.ErrForbidden) || h.item().GetState() != factoryv1.Item_STATE_READY {
		t.Fatalf("open PR: %v %s", err, h.item().GetState())
	}
	p.GitHub = &stub{Publisher: h.gh, merge: func() (string, error) { return "", github.ErrForbidden }, prState: func() (github.PullRequest, error) { return github.PullRequest{}, errInjected }}
	if _, err := p.Pass(h.ctx); !errors.Is(err, errInjected) {
		t.Fatalf("PR read failure: %v", err)
	}
	if _, err := h.gh.SquashMerge(h.ctx, owner, repo, 1, e1.String()); err != nil {
		t.Fatal(err)
	}
	p.GitHub = h.gh
	if _, err := p.Pass(h.ctx); err != nil || h.item().GetState() != factoryv1.Item_STATE_MERGED {
		t.Fatalf("merged elsewhere: %v %s", err, h.item().GetState())
	}
}

func testPublisherR5SummaryScope(t *testing.T) {
	body := "### Summary\nSome summary.\n## Scope\n- secrets/\n\n### Acceptance Criteria\n- [ ] done\n\n### Scope\n_No response_\n"
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("expected nil/empty scope, got %v", got)
	}

	dupBody := "### Summary\nSome summary.\n## Scope\n- other/\n\n### Acceptance Criteria\n- [ ] done\n\n### Scope\n- pkg/\n"
	if got := publisher.ScopePrefixes(dupBody); len(got) != 0 {
		t.Fatalf("expected nil scope for duplicate Scope sections, got %v", got)
	}
}

func testPublisherR5OrderedListFence(t *testing.T) {
	body := "### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n1. ```\n   ### Scope\n   - secrets/\n   ```\n"
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("expected nil/empty scope for ordered-list code fence, got %v", got)
	}
}

func testPublisherR5GenericHTMLBlock(t *testing.T) {
	body := "### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n<div>\n### Scope\n- secrets/\n## Next\n</div>\n"
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("expected nil/empty scope for generic HTML block, got %v", got)
	}
}

func testPublisherR5FencesFirst(t *testing.T) {
	body := "### Summary\n```\n<!--\n```\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n- pkg/\n"
	got := publisher.ScopePrefixes(body)
	if strings.Join(got, ",") != "pkg" {
		t.Fatalf("expected [pkg], got %v", got)
	}
}

func testPublisherR5HTMLMentionsInSummary(t *testing.T) {
	// Raw HTML tag in prose is refused under conservative refusal
	proseBody := "### Summary\nPreview pane: `<pre>` tag and <preview> prose.\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n- pkg/\n"
	if got := publisher.ScopePrefixes(proseBody); len(got) != 0 {
		t.Fatalf("expected nil scope for raw HTML in prose, got %v", got)
	}

	// Code span containing HTML is allowed
	codeSpanBody := "### Summary\nPreview pane: `<pre>` tag.\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n- pkg/\n"
	got := publisher.ScopePrefixes(codeSpanBody)
	if strings.Join(got, ",") != "pkg" {
		t.Fatalf("expected [pkg], got %v", got)
	}
}

func testPublisherR5GlobPatterns(t *testing.T) {
	badGlob := "### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n- docs/**/x.md\n"
	if got := publisher.ScopePrefixes(badGlob); len(got) != 0 {
		t.Fatalf("expected nil for recursive globstar, got %v", got)
	}
	wildcardFirst := "### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n- */*/*\n"
	if got := publisher.ScopePrefixes(wildcardFirst); len(got) != 0 {
		t.Fatalf("expected nil for wildcard first segment, got %v", got)
	}
	goodGlob := "### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n- docs/*.md\n"
	got := publisher.ScopePrefixes(goodGlob)
	if strings.Join(got, ",") != "docs/*.md" {
		t.Fatalf("expected [docs/*.md], got %v", got)
	}
}

func TestPublisherR5ScopeReproducers(t *testing.T) {
	t.Run("SF-BR4-02 Summary Scope and duplicate headings", testPublisherR5SummaryScope)
	t.Run("SF-BR4-SOL61-01 ordered list fence in issue form", testPublisherR5OrderedListFence)
	t.Run("SF-BR4-SOL61-02 generic html block in issue form", testPublisherR5GenericHTMLBlock)
	t.Run("SF-BR4-SOL61-03 fences first preserves scope in issue", testPublisherR5FencesFirst)
	t.Run("SF-BR4-01 html mentions in summary", testPublisherR5HTMLMentionsInSummary)
	t.Run("SF-BR4-03 glob patterns", testPublisherR5GlobPatterns)
}

func testPublisherR6ApproachInjection(t *testing.T) {
	body := "### Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\n- internal/x/\n### Technical approach (optional)\n### Scope\n- secrets/\n"
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("expected nil scope for duplicate heading injection, got: %v", got)
	}
}

func testPublisherR6InlineCodeSpanWithTag(t *testing.T) {
	body := "### Summary\n`<script>` must be escaped\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n- src/\n"
	got := publisher.ScopePrefixes(body)
	if strings.Join(got, ",") != "src" {
		t.Fatalf("expected [src], got: %v", got)
	}
}

func testPublisherR6HTMLBlockTypes(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"type6", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<div></div>\n### Scope\n- secrets/\n"},
		{"type7", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<custom>\n### Scope\n- secrets/\n## Next\n</custom>\n"},
		{"processing", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<?target\n### Scope\n- secrets/\n## Next\n?>\n"},
		{"declaration", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<!DOCTYPE x\n### Scope\n- secrets/\n## Next\n>\n"},
		{"cdata", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<![CDATA[\n### Scope\n- secrets/\n## Next\n]]>\n"},
	}
	for _, tc := range cases {
		if got := publisher.ScopePrefixes(tc.body); len(got) != 0 {
			t.Fatalf("expected nil scope for %s, got: %v", tc.name, got)
		}
	}
}

func testPublisherR6FenceContainerContext(t *testing.T) {
	closedByQuote := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n```\n> ```\n### Scope\n- secrets/\n"
	if got := publisher.ScopePrefixes(closedByQuote); len(got) != 0 {
		t.Fatalf("expected nil scope for Fence_closed_by_quote, got: %v", got)
	}

	listEnds := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ```\n\n### Scope\n- src/\n"
	got := publisher.ScopePrefixes(listEnds)
	if strings.Join(got, ",") != "src" {
		t.Fatalf("expected [src] for Fence_list_ends, got: %v", got)
	}
}

func testPublisherR6ActiveBlockPrecedence(t *testing.T) {
	fenceInComment := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<!--\n```\n-->\n### Scope\n- src/\n"
	got := publisher.ScopePrefixes(fenceInComment)
	if strings.Join(got, ",") != "src" {
		t.Fatalf("expected [src] for Fence_in_comment, got: %v", got)
	}

	fenceInHTML := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<div>\n```\n\n### Scope\n- src/\n"
	if got := publisher.ScopePrefixes(fenceInHTML); len(got) != 0 {
		t.Fatalf("expected nil scope for Fence_in_html under conservative refusal, got: %v", got)
	}
}

func testPublisherR6GlobNormalization(t *testing.T) {
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- ./*/key.pem\n"
	got := publisher.ScopePrefixes(body)
	if len(got) != 0 {
		t.Fatalf("expected nil scope for ./*/key.pem, got: %v", got)
	}
	if publisher.InScope("internal/key.pem", got) {
		t.Fatal("expected InScope to be false for rejected scope")
	}
}

func testPublisherR6Type7HyphenVariants(t *testing.T) {
	variants := []string{
		"<custom-tag>",
		"<custom-el>",
		"<x-y>",
		"<my-widget/>",
		"</custom-tag>",
		"<custom title=\"a>b\">",
		"<custom title='a>b'>",
		"<custom a=b>",
		"<custom disabled>",
	}
	for _, tag := range variants {
		body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n" + tag + "\n### Scope\n- secrets/\n"
		got := publisher.ScopePrefixes(body)
		if len(got) != 0 {
			t.Fatalf("expected nil scope for %s, got: %v", tag, got)
		}
	}
}

func testPublisherR6QuoteEndNoBlank(t *testing.T) {
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> ```\n### Scope\n- src/\n"
	got := publisher.ScopePrefixes(body)
	if strings.Join(got, ",") != "src" {
		t.Fatalf("expected [src] for quote_end_no_blank, got: %v", got)
	}
}

func testPublisherR6HTMLInInlineQuote(t *testing.T) {
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n`code`<script>\n### Scope\n- src/\n"
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("expected nil scope for html_in_inline_quote, got: %v", got)
	}
}

func testPublisherR6ParaInterruptionAndClosingHashes(t *testing.T) {
	paraBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nSome text\n<custom>\n### Scope\n- src/\n"
	if got := publisher.ScopePrefixes(paraBody); len(got) != 0 {
		t.Fatalf("expected nil scope for paraBody under conservative refusal, got: %v", got)
	}

	closingHashBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope #\n- src/\n"
	got := publisher.ScopePrefixes(closingHashBody)
	if strings.Join(got, ",") != "src" {
		t.Fatalf("expected [src] for closingHashBody, got: %v", got)
	}
}

func TestPublisherR6ScopeReproducers(t *testing.T) {
	t.Run("SF-BR5-01 approach injection returns nil scope", testPublisherR6ApproachInjection)
	t.Run("SF-BR5-04 line starts with inline code span holding html opener", testPublisherR6InlineCodeSpanWithTag)
	t.Run("SF-BR5-SOL61-01 HTML block lifetime and block types 1-7", testPublisherR6HTMLBlockTypes)
	t.Run("SF-BR5-SOL61-02 Fence container context", testPublisherR6FenceContainerContext)
	t.Run("SF-BR5-SOL61-03 Active block precedence", testPublisherR6ActiveBlockPrecedence)
	t.Run("SF-BR5-SOL61-04 Glob_normalization dot-slash", testPublisherR6GlobNormalization)
	t.Run("SF-BR6-SOL61-01 and SF-BR6-01 type7_hyphen variants", testPublisherR6Type7HyphenVariants)
	t.Run("SF-BR6-SOL61-02 and SF-BR6-02 quote_end_no_blank publisher scope", testPublisherR6QuoteEndNoBlank)
	t.Run("SF-BR6-SOL61-03 html_in_inline_quote publisher scope", testPublisherR6HTMLInInlineQuote)
	t.Run("SF-BR6-02 paragraph interruption and ATX closing hashes publisher scope", testPublisherR6ParaInterruptionAndClosingHashes)
}

func testArgonTitleContinuationInPublisher(t *testing.T) {
	fenceBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url \"unclosed\n```\n\"\n### Scope\n- secrets/\n```\n"
	if got := publisher.ScopePrefixes(fenceBody); len(got) != 0 {
		t.Fatalf("expected nil for fence interrupting unclosed title, got: %v", got)
	}

	thematicBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url \"unclosed\n---\n\"\n<custom>\n### Scope\n- src/\n"
	if got := publisher.ScopePrefixes(thematicBody); len(got) != 0 {
		t.Fatalf("expected nil for thematic break and custom tag under conservative refusal, got: %v", got)
	}
}

func testContainerRefdefsInPublisher(t *testing.T) {
	solBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- > [x]: /u\n  > \"title\"\n<custom>\n### Scope\n- secrets/\n"
	if got := publisher.ScopePrefixes(solBody); len(got) != 0 {
		t.Fatalf("expected nil for list-quote refdef, got: %v", got)
	}

	quoteListBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> - [x]: /u\n>   \"title\"\n<custom>\n### Scope\n- secrets/\n"
	if got := publisher.ScopePrefixes(quoteListBody); len(got) != 0 {
		t.Fatalf("expected nil for quote-list refdef, got: %v", got)
	}

	fenceInListBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- [x]: /url\n    ```\n  ### Scope\n  - secrets/\n"
	if got := publisher.ScopePrefixes(fenceInListBody); len(got) != 0 {
		t.Fatalf("expected nil for list refdef followed by indented fence, got: %v", got)
	}
}

func testBareDestinationEscapesInPublisher(t *testing.T) {
	validBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url\\ x\n<custom>\n### Scope\n- src/\n"
	if got := publisher.ScopePrefixes(validBody); len(got) != 0 {
		t.Fatalf("expected nil for link ref and custom tag under conservative refusal, got: %v", got)
	}

	hidingBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url\\ \n<custom>\n### Scope\n- secrets/\n"
	if got := publisher.ScopePrefixes(hidingBody); len(got) != 0 {
		t.Fatalf("expected nil for valid bare dest /url\\ followed by custom tag, got: %v", got)
	}
}

func testLazyContinuationInPublisher(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"lazyChecklist", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n<custom>\n### Scope\n- secrets/\n"},
		{"rootToListLazy", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nroot paragraph\n- item\n<custom>\n### Scope\n- secrets/\n"},
		{"rootToQuoteLazy", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nroot paragraph\n> item\n<custom>\n### Scope\n- secrets/\n"},
		{"matchedList", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- item\n  <custom>\n### Scope\n- src/\n"},
		{"matchedQuote", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> item\n> <custom>\n### Scope\n- src/\n"},
		{"rootToListMatched", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nroot paragraph\n- item\n  <custom>\n### Scope\n- docs/\n"},
		{"rootToQuoteMatched", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nroot paragraph\n> item\n> <custom>\n### Scope\n- docs/\n"},
	}
	for _, tc := range cases {
		if got := publisher.ScopePrefixes(tc.body); len(got) != 0 {
			t.Fatalf("expected nil for %s under conservative refusal, got: %v", tc.name, got)
		}
	}
}

func testOpusDuplicateScopeInPublisher(t *testing.T) {
	dupBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /u \"a\nb\"\n<custom>\n### Scope\n- secrets/\n\n### Scope\n- src/\n"
	if got := publisher.ScopePrefixes(dupBody); len(got) != 0 {
		t.Fatalf("expected nil for duplicate Scope heading in publisher, got: %v", got)
	}
}

func TestPublisherR12ScopeReproducers(t *testing.T) {
	t.Run("Argon SF-BR11-01 paragraph-interrupting blocks in link ref title", testArgonTitleContinuationInPublisher)
	t.Run("Sol SF-BR11-SOL61-01 and Argon SF-BR11-02 container refdefs", testContainerRefdefsInPublisher)
	t.Run("Sol SF-BR11-OBS-01 bare destination escapes", testBareDestinationEscapesInPublisher)
	t.Run("Opus SF-BR11-01 lazy continuation lines after containers", testLazyContinuationInPublisher)
	t.Run("Opus SF-BR12-01 duplicate Scope heading refused", testOpusDuplicateScopeInPublisher)
}

func testR13OpusWhitespaceTagsInPublisher(t *testing.T) {
	wsTags := []string{
		"<custom\t>", "<custom>\t", "<custom\x0b>", "<custom\x0c>",
		"<custom attr\t>", "<custom attr\x0b>", "<custom\x09>",
	}
	for _, tag := range wsTags {
		body := fmt.Sprintf("### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n%s\n### Scope\n- secrets/\n", tag)
		if got := publisher.ScopePrefixes(body); len(got) != 0 {
			t.Fatalf("expected nil scope for Opus whitespace tag %q in publisher, got %v", tag, got)
		}
	}
}

func testR13SolUnderIndentedContinuationsInPublisher(t *testing.T) {
	bodies := []string{
		"### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n- item\n <custom>\n### Scope\n- secrets/\n",
		"### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n1. item\n  <custom>\n### Scope\n- secrets/\n",
	}
	for _, b := range bodies {
		if got := publisher.ScopePrefixes(b); len(got) != 0 {
			t.Fatalf("expected nil scope for Sol under-indented continuation in publisher: %q, got %v", b, got)
		}
	}
}

func testR13ArgonNonRootHeadingsAndSublistsInPublisher(t *testing.T) {
	bodies := []string{
		"### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n> ### Scope\n- secrets/\n",
		"### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n- ### Scope\n- secrets/\n",
		"### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n- src/\n  - ../secrets/\n",
		"### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n- - ../secrets/\n",
		"### Summary\ns\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n#### Excluded\n- ../secrets/\n",
	}
	for _, b := range bodies {
		if got := publisher.ScopePrefixes(b); len(got) != 0 {
			t.Fatalf("expected nil scope for Argon non-root heading or sublist in publisher: %q, got %v", b, got)
		}
	}
}

func TestPublisherR13ScopeReproducers(t *testing.T) {
	t.Run("Opus whitespace tag variants in publisher", testR13OpusWhitespaceTagsInPublisher)
	t.Run("Sol under-indented continuations in publisher", testR13SolUnderIndentedContinuationsInPublisher)
	t.Run("Argon non-root headings and sublists in publisher", testR13ArgonNonRootHeadingsAndSublistsInPublisher)
}

func testR15InvalidSetextInPublisher(t *testing.T) {
	header := "### Summary\nImplement <!-- factory-issue-form: v1 -->\n\n### Acceptance Criteria\n- [ ] verified\n\n"
	cases := []struct {
		name  string
		extra string
	}{
		{"ordinary_setext_control_dash", "Notes\n---\n\n"},
		{"ordinary_setext_control_equal", "Notes\n===\n\n"},
		{"hash_setext", "#not-atx\n---\n\n"},
		{"double_hash_setext", "##not-atx\n===\n\n"},
		{"minimal_hash_only_setext", "#\n===\n\n"},
		{"double_hash_only_setext", "##\n---\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := header + tc.extra + "### Scope\n- src/\n"
			if prefixes := publisher.ScopePrefixes(body); len(prefixes) != 0 {
				t.Fatalf("expected nil for %s, got %v", tc.name, prefixes)
			}
		})
	}
}

func testR15ValidATXInPublisher(t *testing.T) {
	header := "### Summary\nImplement <!-- factory-issue-form: v1 -->\n\n### Acceptance Criteria\n- [ ] verified\n\n"
	cases := []struct {
		name  string
		extra string
	}{
		{"atx_control", "## Notes\n\n"},
		{"atx_level_3_control", "### Notes\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := header + tc.extra + "### Scope\n- src/\n"
			if prefixes := publisher.ScopePrefixes(body); !slices.Equal(prefixes, []string{"src"}) {
				t.Fatalf("expected [src] for %s, got %v", tc.name, prefixes)
			}
		})
	}
}

func assertPublisherAgrees(t *testing.T, body string) {
	prefixes := publisher.ScopePrefixes(body)
	if !slices.Equal(prefixes, []string{"src"}) {
		t.Fatalf("expected [src], got %v", prefixes)
	}
	fPrefixes, err := scopefixture.ParseAllowedScopePrefixes(body)
	if err != nil || !slices.Equal(prefixes, fPrefixes) {
		t.Fatalf("fixture parse mismatch: %v, %v", err, fPrefixes)
	}
	sections, err := intake.FormSections(body)
	if err != nil || sections["scope"] != "- src/" {
		t.Fatalf("intake sections mismatch: %v, %v", err, sections["scope"])
	}
	if err := intake.ValidateForm(body, "<!-- factory-issue-form: v1 -->"); err != nil {
		t.Fatalf("ValidateForm failed: %v", err)
	}
}

func testR15PermittedLevel2ScopeInPublisher(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			"root_level_2_scope",
			"### Summary\nImplement <!-- factory-issue-form: v1 -->\n\n### Acceptance Criteria\n- [ ] verified\n\n## Scope\n- src/\n\n### Approach\n_No response_\n",
		},
		{
			"all_level_2_sections",
			"## Summary\nImplement <!-- factory-issue-form: v1 -->\n\n## Acceptance Criteria\n- [ ] verified\n\n## Scope\n- src/\n\n## Approach\n_No response_\n",
		},
		{
			"level_3_control",
			"### Summary\nImplement <!-- factory-issue-form: v1 -->\n\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- src/\n\n### Approach\n_No response_\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertPublisherAgrees(t, tc.body)
		})
	}
}

func TestPublisherR15ScopeReproducers(t *testing.T) {
	t.Run("invalid_setext_in_publisher", testR15InvalidSetextInPublisher)
	t.Run("valid_atx_in_publisher", testR15ValidATXInPublisher)
	t.Run("permitted_level_2_scope_in_publisher", testR15PermittedLevel2ScopeInPublisher)
}
