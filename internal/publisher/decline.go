package publisher

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// declineCommand handles an event whose body is a decline command
// (feedback.ParseDecline): it is never ingested as feedback. A well-formed
// command by an operator account for a finding ID some receipt of the item
// carries is applied by feedback.Decline (contracts/review.md, *Triage*);
// any other is ignored and logged. handled is false when ev is not a
// command at all.
func (t *tick) declineCommand(ctx context.Context, ev feedback.Event) (handled bool, err error) {
	if !commentKind[ev.Kind] {
		return false, nil
	}
	findingID, reason, isCommand := feedback.ParseDecline(ev.Body)
	switch {
	case !isCommand:
		return false, nil
	case !t.pol.IsOperator(ev.Author):
		t.ignoreDecline("by non-operator %q", ev.Author)
		return true, nil
	case findingID == "":
		t.ignoreDecline("malformed (%s %s)", feedback.EventID(ev), feedback.DeclineCommand+" <finding-id> <reason>")
		return true, nil
	}
	receipt, triaged, err := t.findFinding(ctx, findingID)
	if err != nil || triaged == nil {
		if err == nil {
			t.ignoreDecline("of unknown finding %q", findingID)
		}
		return true, err
	}
	return true, t.decline(ctx, ev, receipt, triaged, reason)
}

// commentKind are the events that carry an author's text.
var commentKind = map[feedback.Kind]bool{
	feedback.KindConversationComment: true,
	feedback.KindReviewComment:       true,
	feedback.KindReview:              true,
}

func (t *tick) ignoreDecline(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	t.report.act("%s: decline ignored: %s", t.item.GetName(), msg)
	t.p.logf("item=%s pass=%s decline ignored: %s", t.item.GetName(), t.p.PassID, msg)
}

// decline applies one operator decline through feedback.Decline with the
// finding's class from its receipt: a non-critical finding is declined by
// fingerprint (its critic items of every round are closed); a critical one
// only by its ID (review.DeclineKeyID), and nothing is closed by
// fingerprint. Decline writes `decline:{finding-id}` as CLOSED_DECLINED
// (never delivered). The receipt round's critic item is then closed here
// once no undeclined accept finding of the round shares the fingerprint,
// which is what closes a critical finding's item. The tick's item is
// re-read, since Decline wrote it.
func (t *tick) decline(ctx context.Context, ev feedback.Event, receipt *factoryv1.ReviewReceipt, f *factoryv1.TriagedFinding, reason string) error {
	stored, err := feedback.Decline(ctx, t.p.State, t.item, t.pol.Policy, f.GetFinding().GetId(), f.GetFingerprint(), f.GetFinding().GetFindingClass(), reason, ev.Author, t.p.Now())
	if err != nil {
		return err
	}
	if !hasFingerprint(review.RemainingAccept(receipt, feedback.Declined(stored)), f.GetFingerprint()) {
		if err := feedback.CloseCritic(ctx, t.p.State, t.item.GetName(), receipt.GetEpoch(), f.GetFingerprint()); err != nil {
			return err
		}
	}
	item, gen, err := t.p.readItem(ctx, t.item.GetName())
	if err != nil {
		return err
	}
	if !proto.Equal(item, t.item) {
		t.report.act("%s: %s declined by %s", t.item.GetName(), f.GetFinding().GetId(), ev.Author)
	}
	t.item, t.gen = item, gen
	return nil
}

// hasFingerprint reports whether any of findings has fingerprint.
func hasFingerprint(findings []*factoryv1.TriagedFinding, fingerprint string) bool {
	for _, f := range findings {
		if f.GetFingerprint() == fingerprint {
			return true
		}
	}
	return false
}

// findFinding returns the receipt in which the critic reported findingID
// and that finding; nil when no receipt carries it. Manifest validation
// keeps finding IDs unique per item (contracts/review.md, *Manifest
// validation*), so the ID names one finding: the earliest receipt carrying
// it is where it was reported, and a later receipt carries only its
// RESOLVED or CLOSED_DECLINED copy. Two different findings under one ID
// (receipts recorded before IDs were checked) are ambiguous and match
// nothing.
func (t *tick) findFinding(ctx context.Context, findingID string) (*factoryv1.ReviewReceipt, *factoryv1.TriagedFinding, error) {
	receipts, err := t.receipts(ctx)
	if err != nil {
		return nil, nil, err
	}
	var (
		origin *factoryv1.ReviewReceipt
		found  *factoryv1.TriagedFinding
	)
	for _, receipt := range receipts {
		for _, f := range receipt.GetFindings() {
			switch {
			case f.GetFinding().GetId() != findingID:
			case found == nil:
				origin, found = receipt, f
			case !proto.Equal(f.GetFinding(), found.GetFinding()):
				return nil, nil, nil
			}
		}
	}
	return origin, found, nil
}

// receipts loads every review receipt of the item, by ascending epoch.
func (t *tick) receipts(ctx context.Context) ([]*factoryv1.ReviewReceipt, error) {
	prefix := strings.TrimSuffix(review.ReceiptName(t.item.GetName(), 0), "0")
	names, err := t.p.State.List(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("publisher: list receipts: %w", err)
	}
	var epochs []int64
	for _, name := range names {
		if epoch, err := strconv.ParseInt(strings.TrimPrefix(name, prefix), 10, 64); err == nil {
			epochs = append(epochs, epoch)
		}
	}
	slices.Sort(epochs)
	out := make([]*factoryv1.ReviewReceipt, 0, len(epochs))
	for _, epoch := range epochs {
		receipt, err := review.Load(ctx, t.p.State, t.item.GetName(), epoch)
		if err != nil {
			return nil, err
		}
		out = append(out, receipt)
	}
	return out, nil
}

// remediating is the REMEDIATING step: when operator declines leave the
// receipt that sent the item here with no remaining accept findings and
// nothing else is claimable at its reviewed_sha, the item moves to READY
// by EventDeclinesCleared without a work attempt (contracts/review.md,
// *Outcomes*), through the same readiness path as a clean receipt: the
// pull request must be open at reviewed_sha (I13) and CI on it must have
// concluded success (A7), and the head is re-read around marking ready.
func (t *tick) remediating(ctx context.Context) error {
	attempt := lastAttempt(t.item)
	if attempt == nil || attempt.GetKind() != factoryv1.Attempt_KIND_REVIEW {
		return nil
	}
	receipt, err := review.Load(ctx, t.p.State, t.item.GetName(), attempt.GetEpoch())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(review.RemainingAccept(receipt, feedback.Declined(t.item))) != 0 {
		return nil
	}
	records, _, err := t.feedbackRecords(ctx)
	if err != nil {
		return err
	}
	if n := len(feedback.Claimable(records, receipt.GetReviewedSha())); n != 0 {
		t.report.act("%s: declines cleared the receipt but %d feedback items remain claimable", t.item.GetName(), n)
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
	if !review.ApplyGuard(review.PRState{Open: pr.Open, HeadSHA: pr.HeadSHA}, receipt.GetReviewedSha()) {
		t.report.act("%s: declines cleared the receipt for %s but PR open=%v head=%s", t.item.GetName(), receipt.GetReviewedSha(), pr.Open, pr.HeadSHA)
		return nil
	}
	return t.becomeReady(ctx, owner, repo, receipt, protocol.EventDeclinesCleared)
}
