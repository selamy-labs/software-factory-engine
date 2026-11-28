package publisher

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// feedbackEvent is one event the pass ingested, with its record.
type feedbackEvent struct {
	event  feedback.Event
	record *factoryv1.FeedbackItem
}

func (t *tick) repo() (owner, repo string, err error) {
	return SplitRepository(t.item.GetRequest().GetRepository())
}

// maintain runs on every pass for an item with a pull request: the
// pull request's events are ingested as untrusted feedback keyed to the
// current head (FR-017), and readiness is revoked wherever the pull
// request is marked ready without the item being READY at that exact head
// (FR-015, A7); a READY item whose pull request lost its ready flag gets it
// back once the head is re-read as ready_sha. A pull request closed
// without a merge parks the item (closedUnmerged).
func (t *tick) maintain(ctx context.Context) error {
	if t.item.GetPullRequest() == 0 {
		return nil
	}
	owner, repo, err := t.repo()
	if err != nil {
		return err
	}
	pr, err := t.p.GitHub.PRState(ctx, owner, repo, t.item.GetPullRequest())
	if err != nil {
		return err
	}
	if err := t.ingest(ctx, owner, repo, pr.HeadSHA); err != nil {
		return err
	}
	return t.reconcileReadiness(ctx, owner, repo, pr)
}

func (t *tick) ingest(ctx context.Context, owner, repo, head string) error {
	events, err := t.p.GitHub.ListFeedbackEvents(ctx, owner, repo, t.item.GetPullRequest(), t.item.GetCreateTime().AsTime())
	if err != nil {
		return err
	}
	now := t.p.Now()
	for _, ev := range events {
		if handled, err := t.declineCommand(ctx, ev); handled || err != nil {
			if err != nil {
				return err
			}
			continue
		}
		rec, created, err := feedback.Ingest(ctx, t.p.State, t.item, t.pol.Policy, ev, head, now)
		if errors.Is(err, feedback.ErrInvalidEvent) {
			continue
		}
		if err != nil {
			return err
		}
		if created {
			t.report.act("%s: feedback %s recorded (%s)", t.item.GetName(), rec.GetId(), rec.GetSource())
		}
		t.events = append(t.events, feedbackEvent{event: ev, record: rec})
	}
	return nil
}

func (t *tick) reconcileReadiness(ctx context.Context, owner, repo string, pr github.PullRequest) error {
	ready := t.item.GetState() == factoryv1.Item_STATE_READY
	atReadyHead := ready && t.item.GetReadySha() != "" && pr.HeadSHA == t.item.GetReadySha()
	switch {
	case !pr.Open && !pr.Merged:
		return t.closedUnmerged(ctx, pr)
	case !pr.Open:
		return nil
	case ready && t.item.GetReadySha() != "" && !atReadyHead:
		t.report.act("%s: head %s is not ready_sha %s; moved outside the factory", t.item.GetName(), pr.HeadSHA, t.item.GetReadySha())
		return t.branchMoved(ctx, owner, repo, pr, t.item.GetReadySha())
	case !pr.Draft && !atReadyHead:
		t.report.act("%s: readiness revoked, item is %s", t.item.GetName(), t.item.GetState())
		return t.p.GitHub.SetReady(ctx, owner, repo, pr.Number, false)
	case pr.Draft && atReadyHead:
		return t.announceReady(ctx, owner, repo, pr.HeadSHA)
	}
	return nil
}

// closedUnmerged parks the item (PARKED_REASON_PR_CLOSED) once its pull
// request is closed without a merge: closing the pull request is the
// operator's non-merge exit (contracts/publication.md, *Readiness and
// merge*). Without it a READY item would hold K and the active item
// forever. ready_sha is cleared, so the parked item counts toward no K.
// GitHub's merged flag decides: a merged pull request (by the factory
// after a crash, or outside it) is never parked as closed. An item whose
// attempt is still live (RUNNING, or REVIEW_RUNNING before the controller
// recorded the review's outcome) or whose push is in flight (PUBLISHING)
// waits; the item CAS on the generation read is the fence against the
// controller recording the outcome concurrently. A REVIEW_RUNNING item
// with a terminal review attempt parks here: its receipt is never applied
// to a closed pull request, so it would otherwise stay REVIEW_RUNNING.
func (t *tick) closedUnmerged(ctx context.Context, pr github.PullRequest) error {
	if !protocol.Allowed(t.item.GetState(), protocol.EventPRClosed) || attemptLive(t.item) {
		t.report.act("%s: PR #%d closed unmerged; parks once %s settles", t.item.GetName(), pr.Number, t.item.GetState())
		return nil
	}
	t.report.act("%s: PR #%d closed unmerged", t.item.GetName(), pr.Number)
	t.item.ReadySha = ""
	return t.transition(ctx, protocol.EventPRClosed, factoryv1.ParkedReason_PARKED_REASON_PR_CLOSED)
}

// attemptLive reports whether the item holds the worker slot with an
// attempt whose outcome the controller has not recorded yet.
func attemptLive(item *factoryv1.Item) bool {
	last := lastAttempt(item)
	return protocol.HoldsSlot(item.GetState()) && (last == nil || last.GetOutcome() == factoryv1.Attempt_OUTCOME_UNSPECIFIED)
}

// branchMoved parks an item whose pull request head is no longer the
// commit the item stands on: ready_sha for a READY item, the receipt's
// reviewed_sha for a REVIEW_RUNNING item whose review attempt is terminal
// (applyReceipt). Either commit is the new_sha of the item's latest
// COMPLETED intent (a review is rendered on that head, its manifest must
// name it, and nothing is published from REVIEWING to READY), so a head
// that differs was moved outside the factory: an operator push with a
// ruleset bypass, say. No legitimate factory push can explain it, so
// there is no path back to ADMITTED here. The next work attempt would be
// rendered on the factory's last new_sha while P2 requires the moved head;
// each attempt would be rejected and paid for until ATTEMPT_CAP. The item
// parks PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT (EventBranchMoved), the
// reason a superseded intent parks with (F08); the pull request is turned
// back into a draft when it was ready and ready_sha is cleared, so the
// parked item counts toward no K and frees the active item. The operator
// decides on the moved head (re-file, or merge by hand).
//
// The park is terminal, so it never rests on the pull request's head
// alone: GitHub updates that field asynchronously after a push, while the
// branch ref (BranchHead, which P2 and the merge read) is authoritative. The
// branch is re-read first; when it still stands on stoodOn the pull request
// view is stale, and the pass waits for a later one.
func (t *tick) branchMoved(ctx context.Context, owner, repo string, pr github.PullRequest, stoodOn string) error {
	head, exists, err := t.p.GitHub.BranchHead(ctx, owner, repo, t.item.GetBranch())
	if err != nil {
		return err
	}
	if exists && head == stoodOn {
		t.report.act("%s: pull request head %s is stale, branch is still %s; waiting", t.item.GetName(), pr.HeadSHA, stoodOn)
		return nil
	}
	if !pr.Draft {
		if err := t.p.GitHub.SetReady(ctx, owner, repo, pr.Number, false); err != nil {
			return err
		}
	}
	t.item.ReadySha = ""
	return t.transition(ctx, protocol.EventBranchMoved, factoryv1.ParkedReason_PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT)
}

// convergeCI is the PUBLISHED step: the protected check on the head, read
// from the check run (never from the worker), moves the item to REVIEWING
// on success, back to ADMITTED on failure (a semantic failure of the work
// attempt, D10) and to PARKED (CI_TIMEOUT) when it has not concluded
// within CIBound (D13). Any other conclusion (cancelled, skipped) keeps
// waiting until the bound.
func (t *tick) convergeCI(ctx context.Context) error {
	owner, repo, err := t.repo()
	if err != nil {
		return err
	}
	head, exists, err := t.p.GitHub.BranchHead(ctx, owner, repo, t.item.GetBranch())
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: %s is PUBLISHED without a branch", ErrProtocol, t.item.GetName())
	}
	ci, err := t.p.GitHub.CheckRun(ctx, owner, repo, head, t.pol.CICheckName, t.pol.CIAppID)
	if err != nil {
		return err
	}
	switch ci.GetConclusion() {
	case factoryv1.CiResult_CONCLUSION_SUCCESS:
		return t.transition(ctx, protocol.EventCISucceeded, factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED)
	case factoryv1.CiResult_CONCLUSION_FAILURE:
		return t.ciFailed(ctx, head)
	}
	published := t.item.GetUpdateTime().AsTime()
	if _, park := feedback.Settled(nil, false, true, published, t.p.Now(), t.p.Config.CIBound); park {
		return t.transition(ctx, protocol.EventCapReached, factoryv1.ParkedReason_PARKED_REASON_CI_TIMEOUT)
	}
	return nil
}

// ciFailed counts the failure against the work attempt that published the
// head and moves the item by EventCIFailed, or parks it at the cap.
func (t *tick) ciFailed(ctx context.Context, head string) error {
	attempt := attemptAt(t.item, t.item.GetEpoch())
	if attempt == nil {
		return fmt.Errorf("%w: %s has no attempt for epoch %d", ErrProtocol, t.item.GetName(), t.item.GetEpoch())
	}
	attempt.Outcome = factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE
	attempt.Reason = "ci: failure on " + head
	t.report.act("%s: CI failed on %s", t.item.GetName(), head)
	if semanticFailures(t.item) >= t.p.Config.SemanticCap {
		return t.transition(ctx, protocol.EventCapReached, factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP)
	}
	return t.transition(ctx, protocol.EventCIFailed, factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED)
}

// applyReceipt is the REVIEW_RUNNING step: once the review attempt is
// observed terminal (I7), its receipt is recorded from the critic's
// manifest if absent (recordReceipt; a rejected manifest ends the step),
// then applied only if the pull request is open and its head is still
// reviewed_sha (I13); review.Outcome decides READY, REMEDIATING or PARKED.
// A head that moved off reviewed_sha on an open pull request is handled
// the way READY handles one (branchMoved): the receipt stays recorded as a
// fact about reviewed_sha and the item parks EXTERNAL_BRANCH_MOVEMENT, so
// it is never left in REVIEW_RUNNING with nothing to move it, and no paid
// work attempt is rendered on a parent P2 would reject. A pull request
// closed unmerged never gets here: maintain parks the item first
// (closedUnmerged). One merged outside the factory leaves the item here
// for the operator (`factoryctl park`).
func (t *tick) applyReceipt(ctx context.Context) error {
	attempt := lastAttempt(t.item)
	if attempt == nil || attempt.GetKind() != factoryv1.Attempt_KIND_REVIEW || attempt.GetOutcome() != factoryv1.Attempt_OUTCOME_SUCCEEDED {
		return nil
	}
	if done, err := t.recordReceipt(ctx, attempt); done || err != nil {
		return err
	}
	receipt, err := review.Load(ctx, t.p.State, t.item.GetName(), attempt.GetEpoch())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	owner, repo, err := t.repo()
	if err != nil {
		return err
	}
	pr, err := t.p.GitHub.PRState(ctx, owner, repo, t.item.GetPullRequest())
	if err != nil {
		return err
	}
	if !review.ApplyGuard(review.PRState{Open: pr.Open, HeadSHA: pr.HeadSHA}, receipt.GetReviewedSha()) {
		t.report.act("%s: receipt for %s not applied, PR open=%v head=%s", t.item.GetName(), receipt.GetReviewedSha(), pr.Open, pr.HeadSHA)
		if !pr.Open {
			return nil
		}
		return t.branchMoved(ctx, owner, repo, pr, receipt.GetReviewedSha())
	}
	remaining := review.RemainingAccept(receipt, feedback.Declined(t.item))
	atCap := t.item.GetRemediationRounds() >= t.p.Config.RemediationCap
	switch review.Outcome(len(remaining), atCap) {
	case protocol.EventReceiptClean:
		return t.becomeReady(ctx, owner, repo, receipt, protocol.EventReceiptClean)
	case protocol.EventReceiptAccept:
		return t.remediate(ctx, receipt, remaining)
	}
	return t.transition(ctx, protocol.EventCapReached, factoryv1.ParkedReason_PARKED_REASON_REVIEW_CAP)
}

// becomeReady moves the item to READY at reviewed_sha by event
// (EventReceiptClean from REVIEW_RUNNING, EventDeclinesCleared from
// REMEDIATING) and marks the pull request ready, provided CI on that head
// concluded success (A7); without CI success the receipt waits for the
// next pass.
func (t *tick) becomeReady(ctx context.Context, owner, repo string, receipt *factoryv1.ReviewReceipt, event protocol.Event) error {
	head := receipt.GetReviewedSha()
	ci, err := t.p.GitHub.CheckRun(ctx, owner, repo, head, t.pol.CICheckName, t.pol.CIAppID)
	if err != nil {
		return err
	}
	if ci.GetConclusion() != factoryv1.CiResult_CONCLUSION_SUCCESS {
		t.report.act("%s: receipt clean but CI on %s is %s; waiting", t.item.GetName(), head, ci.GetConclusion())
		return nil
	}
	t.item.ReadySha = head
	if err := t.transition(ctx, event, factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED); err != nil {
		return err
	}
	return t.announceReady(ctx, owner, repo, head)
}

// announceReady writes the deferral ledger of the head's receipt as the
// consolidated comment and marks the pull request ready. It is also the
// repair path: a READY item whose pull request is still a draft at
// ready_sha (the earlier call failed after the item was written) gets
// both again.
func (t *tick) announceReady(ctx context.Context, owner, repo, head string) error {
	receipt, err := review.Load(ctx, t.p.State, t.item.GetName(), t.item.GetEpoch())
	if err != nil {
		return err
	}
	if err := t.p.GitHub.UpsertConsolidatedComment(ctx, owner, repo, t.item.GetPullRequest(), LedgerMarker, LedgerMarker+"\n"+review.DeferralLedger(receipt)); err != nil {
		return err
	}
	return t.markReady(ctx, owner, repo, head)
}

// markReady marks the pull request ready for head, re-reading the head
// immediately before and after the call; a head that moved is revoked
// again (contracts/publication.md, *Readiness and merge*).
func (t *tick) markReady(ctx context.Context, owner, repo, head string) error {
	before, _, err := t.p.GitHub.BranchHead(ctx, owner, repo, t.item.GetBranch())
	if err != nil {
		return err
	}
	if before != head {
		t.report.act("%s: head %s is not %s; not marked ready", t.item.GetName(), before, head)
		return nil
	}
	if err := t.p.GitHub.SetReady(ctx, owner, repo, t.item.GetPullRequest(), true); err != nil {
		return err
	}
	after, _, err := t.p.GitHub.BranchHead(ctx, owner, repo, t.item.GetBranch())
	if err != nil {
		return err
	}
	if after != head {
		t.report.act("%s: head moved to %s during readiness; revoked", t.item.GetName(), after)
		return t.p.GitHub.SetReady(ctx, owner, repo, t.item.GetPullRequest(), false)
	}
	t.report.act("%s: PR #%d ready at %s", t.item.GetName(), t.item.GetPullRequest(), head)
	return nil
}

// remediate records each remaining accept finding as a critic feedback
// item `critic:{receipt_epoch}:{fingerprint}` keyed to reviewed_sha
// (create-only, so a retried pass writes nothing twice; round-scoped, so a
// finding re-raised in a later round is a new record) and moves the item to
// REMEDIATING. remediation_rounds is counted by the controller when the
// remediation attempt is claimed (data-model.md), not here.
func (t *tick) remediate(ctx context.Context, receipt *factoryv1.ReviewReceipt, remaining []*factoryv1.TriagedFinding) error {
	now := timestamppb.New(t.p.Now())
	for _, f := range remaining {
		rec := &factoryv1.FeedbackItem{
			Id: feedback.CriticID(receipt.GetEpoch(), f.GetFingerprint()), Source: factoryv1.FeedbackItem_SOURCE_CRITIC,
			HeadSha: receipt.GetReviewedSha(), Body: criticBody(f.GetFinding()),
			Path: f.GetFinding().GetPath(), Line: f.GetFinding().GetLine(),
			Disposition: factoryv1.FeedbackItem_DISPOSITION_OPEN, CreateTime: now,
		}
		if err := t.createOnce(ctx, feedback.Name(t.item.GetName(), rec.GetId()), rec); err != nil {
			return err
		}
	}
	t.report.act("%s: %d accept findings remain", t.item.GetName(), len(remaining))
	return t.transition(ctx, protocol.EventReceiptAccept, factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED)
}

func criticBody(f *factoryv1.Finding) string {
	body := fmt.Sprintf("%s [%s %s]: %s", f.GetId(), f.GetCriterion(), f.GetFindingClass(), f.GetSummary())
	if f.GetMinimalFix() != "" {
		body += "\n\nMinimal fix: " + f.GetMinimalFix()
	}
	return body
}

func (t *tick) createOnce(ctx context.Context, name string, m proto.Message) error {
	data, err := proto.Marshal(m)
	if err != nil {
		return fmt.Errorf("publisher: marshal %s: %w", name, err)
	}
	_, err = t.p.State.Put(ctx, name, data, 0)
	if err != nil && !errors.Is(err, store.ErrPreconditionFailed) {
		return fmt.Errorf("publisher: write %s: %w", name, err)
	}
	return nil
}

// ready is the READY step. Claimable feedback at ready_sha is looked at
// first: any at all revokes readiness and returns the item to ADMITTED
// (FR-015), even when an operator approval at ready_sha arrived in the
// same pass. The rule is "any claimable feedback blocks the merge", not
// "feedback newer than the approval": it needs no ordering between GitHub
// events, and an operator who wants the merge despite a comment approves
// again once the comment's attempt has run. The body of an approval at
// ready_sha is the approval itself, not a change request, and does not
// count. Only then does an operator approval at ready_sha merge (D20,
// FR-016). Approvals at another commit or by another account were already
// classified by maintain and do nothing.
func (t *tick) ready(ctx context.Context) error {
	if t.item.GetReadySha() == "" {
		return nil
	}
	owner, repo, err := t.repo()
	if err != nil {
		return err
	}
	approved, approvals := false, map[string]bool{}
	for _, fe := range t.events {
		if feedback.Approval(fe.event, t.pol.Policy, t.item.GetReadySha()) {
			approved = true
			approvals[feedback.EventID(fe.event)] = true
		}
	}
	records, _, err := t.feedbackRecords(ctx)
	if err != nil {
		return err
	}
	pending := 0
	for _, rec := range feedback.Claimable(records, t.item.GetReadySha()) {
		if !approvals[rec.GetId()] {
			pending++
		}
	}
	switch {
	case pending == 0 && approved:
		return t.merge(ctx, owner, repo)
	case pending == 0:
		return nil
	}
	if approved {
		t.report.act("%s: approval at %s not merged, %d feedback items claimable", t.item.GetName(), t.item.GetReadySha(), pending)
	}
	if err := t.p.GitHub.SetReady(ctx, owner, repo, t.item.GetPullRequest(), false); err != nil {
		return err
	}
	t.item.ReadySha = ""
	return t.transition(ctx, protocol.EventFeedback, factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED)
}

// errItemChanged: the item's generation moved since the pass read it.
var errItemChanged = errors.New("publisher: item changed since the pass read it")

// merge squash-merges through the merge API with the head required to be
// ready_sha, records the merge commit at MergeName (create-only, so a
// crash after the merge is finished by the next pass without a second
// merge call) and moves the item to MERGED. An item written since the
// pass read it (an operator park, say) is not merged: the pass stops and
// the next one decides on the item as it now is.
func (t *tick) merge(ctx context.Context, owner, repo string) error {
	name := MergeName(t.item.GetName())
	if _, _, err := t.p.State.Get(ctx, name); errors.Is(err, store.ErrNotFound) {
		err := t.squashMerge(ctx, owner, repo, name)
		if errors.Is(err, errItemChanged) {
			t.report.act("%s: not merged, the item changed since it was read", t.item.GetName())
			return nil
		}
		if err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("publisher: read %s: %w", name, err)
	}
	return t.transition(ctx, protocol.EventApproved, factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED)
}

func (t *tick) squashMerge(ctx context.Context, owner, repo, name string) error {
	head, _, err := t.p.GitHub.BranchHead(ctx, owner, repo, t.item.GetBranch())
	if err != nil {
		return err
	}
	if head != t.item.GetReadySha() {
		return fmt.Errorf("%w: %s head %s is not ready_sha %s", github.ErrBranchMoved, t.item.GetName(), head, t.item.GetReadySha())
	}
	// The item is re-read immediately before the merge call, so a park
	// that landed during the pass is honoured; a write between this read
	// and the call is the residual window (contracts/publication.md).
	_, gen, err := t.p.State.Get(ctx, t.item.GetName())
	if err != nil {
		return fmt.Errorf("publisher: read %s: %w", t.item.GetName(), err)
	}
	if gen != t.gen {
		return errItemChanged
	}
	mergeSHA, err := t.p.GitHub.SquashMerge(ctx, owner, repo, t.item.GetPullRequest(), t.item.GetReadySha())
	if errors.Is(err, github.ErrForbidden) {
		// A merge that landed before a crash: the pull request reports
		// its merge commit; nothing is merged twice.
		mergeSHA, err = t.mergedAlready(ctx, owner, repo, err)
	}
	if err != nil {
		return err
	}
	if _, err := t.p.State.Put(ctx, name, []byte(mergeSHA), 0); err != nil {
		return fmt.Errorf("publisher: write %s: %w", name, err)
	}
	t.report.act("%s: merged as %s", t.item.GetName(), mergeSHA)
	return nil
}

func (t *tick) mergedAlready(ctx context.Context, owner, repo string, cause error) (string, error) {
	pr, err := t.p.GitHub.PRState(ctx, owner, repo, t.item.GetPullRequest())
	if err != nil {
		return "", errors.Join(cause, err)
	}
	if !pr.Merged || pr.MergeSHA == "" {
		return "", cause
	}
	return pr.MergeSHA, nil
}
