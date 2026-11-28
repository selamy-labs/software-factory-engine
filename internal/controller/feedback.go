package controller

import (
	"context"
	"fmt"
	"regexp"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// workInput is what a claim pass decides before it takes the slot: the
// commit the attempt starts from and, for a work attempt, the feedback it
// claims and the rendered feedback.json.
type workInput struct {
	parent string
	// ids are the claimed feedback IDs (Attempt.claimed_feedback_ids);
	// nil for a review attempt.
	ids []string
	// delivery is what credentials.json delivers: for a work attempt its
	// feedback.json; for a review attempt only the critic's own earlier
	// findings on the item (review.RenderEarlierFindings), never operator,
	// CI or other feedback (critic independence, contracts/review.md,
	// *Critic protocol* 1), and nil before the item's first receipt.
	delivery []byte
}

// prepareInput computes the claim's input. ok is false when the claim must
// not proceed this pass: a work claim after a publication whose head is not
// settled (contracts/publication.md, *Settled set*). The CI_TIMEOUT park
// past the bound is the publisher's (it owns the PUBLISHED step, where CI
// is awaited); here an unsettled head only skips the claim.
//
// The claimed IDs are fixed here, from the records present at the claim:
// feedback recorded while the attempt runs is not in them and is delivered
// to the next attempt (F20). Nothing is marked consumed: the publisher's
// completion CAS consumes exactly these IDs (P5, I3).
func (c *Controller) prepareInput(ctx context.Context, item *factoryv1.Item) (in workInput, ok bool, err error) {
	parent, published, err := c.head(ctx, item)
	if err != nil {
		return workInput{}, false, err
	}
	in.parent = parent
	if kindFor(item.GetState()) != factoryv1.Attempt_KIND_WORK {
		in.delivery, err = c.earlierFindings(ctx, item.GetName())
		return in, err == nil, err
	}
	records, err := c.feedbackRecords(ctx, item.GetName())
	if err != nil {
		return workInput{}, false, err
	}
	if published {
		settled, err := c.settled(ctx, item.GetName(), parent, records)
		if err != nil || !settled {
			return workInput{}, false, err
		}
	}
	claimed := feedback.Claimable(records, parent)
	delivery, err := feedback.RenderDelivery(claimed)
	if err != nil {
		return workInput{}, false, err
	}
	in.ids = make([]string, 0, len(claimed))
	for _, it := range claimed {
		in.ids = append(in.ids, it.GetId())
	}
	in.delivery = delivery
	return in, true, nil
}

// earlierFindings renders the findings of every receipt of the item for a
// review attempt, or nil when the item has none yet.
func (c *Controller) earlierFindings(ctx context.Context, item string) ([]byte, error) {
	receipts, err := c.receipts(ctx, item)
	if err != nil || len(receipts) == 0 {
		return nil, err
	}
	return review.RenderEarlierFindings(review.EarlierFindings(receipts))
}

// receipts reads every review receipt of the item, in listing order.
func (c *Controller) receipts(ctx context.Context, item string) ([]*factoryv1.ReviewReceipt, error) {
	names, err := c.State.List(ctx, item+"/reviewReceipts/")
	if err != nil {
		return nil, fmt.Errorf("controller: list receipts: %w", err)
	}
	var out []*factoryv1.ReviewReceipt
	for _, name := range names {
		if !receiptPattern.MatchString(name) {
			continue
		}
		receipt := &factoryv1.ReviewReceipt{}
		if err := c.readMessage(ctx, name, receipt); err != nil {
			return nil, err
		}
		out = append(out, receipt)
	}
	return out, nil
}

// feedbackRecords reads every record under `items/{item}/feedback/`, in
// the store's listing order.
func (c *Controller) feedbackRecords(ctx context.Context, item string) ([]*factoryv1.FeedbackItem, error) {
	names, err := c.State.List(ctx, feedback.Name(item, ""))
	if err != nil {
		return nil, fmt.Errorf("controller: list feedback: %w", err)
	}
	records := make([]*factoryv1.FeedbackItem, 0, len(names))
	for _, name := range names {
		rec := &factoryv1.FeedbackItem{}
		if err := c.readMessage(ctx, name, rec); err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	return records, nil
}

var receiptPattern = regexp.MustCompile(`^items/[a-z0-9-]+/reviewReceipts/[0-9]+$`)

// settled is the *Settled set* gate for a work claim on a published head:
// the conclusion of the protected check on head, as the publisher recorded
// it (a SOURCE_CI record keyed to head, or the ci_result of a receipt for
// head), and whether a receipt for head exists, through feedback.Settled.
func (c *Controller) settled(ctx context.Context, item, head string, records []*factoryv1.FeedbackItem) (bool, error) {
	ci := ciFromRecords(records, head)
	receipts, err := c.receipts(ctx, item)
	if err != nil {
		return false, err
	}
	receiptExists := false
	for _, receipt := range receipts {
		if receipt.GetReviewedSha() != head {
			continue
		}
		receiptExists = true
		if ci.GetConclusion() == factoryv1.CiResult_CONCLUSION_UNSPECIFIED && receipt.GetCiResult().GetHeadSha() == head {
			ci = receipt.GetCiResult()
		}
	}
	now := c.Clock.Now()
	// ciStarted = now: the park half of Settled belongs to the publisher.
	ok, _ := feedback.Settled(ci, receiptExists, true, now, now, feedback.DefaultCIBound)
	return ok, nil
}

// ciConclusions maps a recorded check-run conclusion (the record's body,
// GitHub's conclusion string) to the proto enum; any other non-empty
// conclusion is OTHER (cancelled, skipped, timed out).
var ciConclusions = map[string]factoryv1.CiResult_Conclusion{
	"success": factoryv1.CiResult_CONCLUSION_SUCCESS,
	"failure": factoryv1.CiResult_CONCLUSION_FAILURE,
}

// ciFromRecords returns the latest recorded conclusion of the protected
// check on head, or nil when none is recorded. Records of every
// disposition count: a conclusion claimed by an earlier attempt at the same
// head is still the head's CI fact.
func ciFromRecords(records []*factoryv1.FeedbackItem, head string) *factoryv1.CiResult {
	var latest *factoryv1.FeedbackItem
	for _, rec := range records {
		if rec.GetSource() != factoryv1.FeedbackItem_SOURCE_CI || rec.GetHeadSha() != head || rec.GetBody() == "" {
			continue
		}
		if latest == nil || !rec.GetCreateTime().AsTime().Before(latest.GetCreateTime().AsTime()) {
			latest = rec
		}
	}
	if latest == nil {
		return nil
	}
	conclusion, known := ciConclusions[latest.GetBody()]
	if !known {
		conclusion = factoryv1.CiResult_CONCLUSION_OTHER
	}
	return &factoryv1.CiResult{HeadSha: head, Conclusion: conclusion}
}

// readMessage reads and decodes the object at name into m.
func (c *Controller) readMessage(ctx context.Context, name string, m proto.Message) error {
	data, _, err := c.State.Get(ctx, name)
	if err != nil {
		return fmt.Errorf("controller: read %s: %w", name, err)
	}
	if err := proto.Unmarshal(data, m); err != nil {
		return fmt.Errorf("controller: decode %s: %w", name, err)
	}
	return nil
}
