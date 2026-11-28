package feedback

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Ingest classifies ev under pol and records it, when trusted, for the item as the object
// `items/{item}/feedback/{EventID}`, keyed to headSHA, the branch head the
// publisher re-read on this pass.
//
// The write is create-only, so a redelivered event collapses onto the
// record written first; created is false and the stored record is returned
// (F05). An event the policy classifies as SOURCE_IGNORED is not recorded
// at all: the returned record carries SOURCE_IGNORED and
// DISPOSITION_UNSPECIFIED so the caller can log it, and created is false.
// The same holds for an event with nothing to deliver (an empty body, such
// as a bare approval, which Approval handles; or an unconcluded check run).
//
// Disposition at ingest: an operator conversation comment or review is
// OPEN at headSHA. A line comment is keyed to its commit and a check run to
// its head; each is OPEN when that equals headSHA and STALE otherwise
// (F27).
func Ingest(ctx context.Context, s store.Store, item *factoryv1.Item, pol Policy, ev Event, headSHA string, now time.Time) (*factoryv1.FeedbackItem, bool, error) {
	id := EventID(ev)
	switch {
	case item.GetName() == "":
		return nil, false, fmt.Errorf("%w: item has no name", ErrInvalidItem)
	case id == "":
		return nil, false, fmt.Errorf("%w: kind %d id %d", ErrInvalidEvent, ev.Kind, ev.ID)
	}
	rec := classified(ev, Classify(ev, pol), id, headSHA, now)
	if rec.GetDisposition() == factoryv1.FeedbackItem_DISPOSITION_UNSPECIFIED {
		return rec, false, nil
	}
	data, err := proto.Marshal(rec)
	if err != nil {
		return nil, false, fmt.Errorf("feedback: marshal %s: %w", id, err)
	}
	name := Name(item.GetName(), id)
	if _, err := s.Put(ctx, name, data, 0); err == nil {
		return rec, true, nil
	} else if !errors.Is(err, store.ErrPreconditionFailed) {
		return nil, false, fmt.Errorf("feedback: write %s: %w", name, err)
	}
	existing, _, err := read(ctx, s, name)
	if err != nil {
		return nil, false, err
	}
	return existing, false, nil
}

// classified builds the record Ingest would store. Its disposition is
// UNSPECIFIED when there is nothing to store.
func classified(ev Event, src factoryv1.FeedbackItem_Source, id, headSHA string, now time.Time) *factoryv1.FeedbackItem {
	rec := &factoryv1.FeedbackItem{
		Id:         id,
		Source:     src,
		Body:       ev.Body,
		CreateTime: timestamppb.New(now),
	}
	if rec.GetSource() == factoryv1.FeedbackItem_SOURCE_IGNORED || ev.Body == "" {
		return rec
	}
	rec.HeadSha, rec.Path, rec.Line = anchor(ev, headSHA)
	rec.Disposition = factoryv1.FeedbackItem_DISPOSITION_OPEN
	if rec.GetHeadSha() != headSHA {
		rec.Disposition = factoryv1.FeedbackItem_DISPOSITION_STALE
	}
	return rec
}

// anchor returns the head, path and line a record is keyed to. Only line
// comments and check runs are anchored to their own commit; an operator's
// conversation comment or review refers to the pull request and is keyed
// to the current head.
func anchor(ev Event, headSHA string) (head, path string, line int32) {
	switch ev.Kind {
	case KindReviewComment:
		return ev.CommitID, ev.Path, ev.Line
	case KindCheckRun:
		return ev.HeadSHA, "", 0
	}
	return headSHA, "", 0
}

// CarryForward returns the items as the completion CAS stores them for a
// new head: an OPEN operator conversation comment is re-keyed to newHead;
// every other OPEN item (CI, critic, line comment) not already at newHead
// becomes STALE (F27). Items that are not OPEN are returned unchanged, so
// the function never turns a STALE, CONSUMED or declined item OPEN. The
// inputs are not mutated.
func CarryForward(items []*factoryv1.FeedbackItem, newHead string) []*factoryv1.FeedbackItem {
	out := make([]*factoryv1.FeedbackItem, 0, len(items))
	for _, it := range items {
		c := proto.Clone(it).(*factoryv1.FeedbackItem)
		if c.GetDisposition() == factoryv1.FeedbackItem_DISPOSITION_OPEN {
			carry(c, newHead)
		}
		out = append(out, c)
	}
	return out
}

func carry(c *factoryv1.FeedbackItem, newHead string) {
	switch {
	case isConversation(c):
		c.HeadSha = newHead
	case c.GetHeadSha() != newHead:
		c.Disposition = factoryv1.FeedbackItem_DISPOSITION_STALE
	}
}

// isConversation reports whether the item is an operator comment that
// refers to the pull request rather than to a line of a commit.
func isConversation(it *factoryv1.FeedbackItem) bool {
	return it.GetSource() == factoryv1.FeedbackItem_SOURCE_OPERATOR && it.GetPath() == "" && it.GetLine() == 0
}

// deliverable are the sources a worker may ever receive (A8).
var deliverable = map[factoryv1.FeedbackItem_Source]bool{
	factoryv1.FeedbackItem_SOURCE_OPERATOR: true,
	factoryv1.FeedbackItem_SOURCE_CI:       true,
	factoryv1.FeedbackItem_SOURCE_CRITIC:   true,
}

// Claimable returns, in input order, the items an attempt on headSHA may
// claim: OPEN, unconsumed, from a deliverable source and keyed to headSHA,
// excluding a CI record of a successful conclusion (it is the head's CI
// fact, nothing for a worker to act on).
//
// A declined critic finding is excluded by its disposition alone: Decline
// (and CloseCritic for a critical class declined by ID) writes
// CLOSED_DECLINED on its critic items (I10). Claimable does not filter
// critic items by the declined set, because a record does not carry its
// finding's class: a fingerprint in the declined set never closes a
// critical-class finding, which must keep blocking and reach the worker.
func Claimable(items []*factoryv1.FeedbackItem, headSHA string) []*factoryv1.FeedbackItem {
	var out []*factoryv1.FeedbackItem
	for _, it := range items {
		if claimable(it, headSHA) {
			out = append(out, it)
		}
	}
	return out
}

func claimable(it *factoryv1.FeedbackItem, headSHA string) bool {
	return it.GetDisposition() == factoryv1.FeedbackItem_DISPOSITION_OPEN &&
		it.GetConsumerEpoch() == 0 &&
		deliverable[it.GetSource()] &&
		headSHA != "" && it.GetHeadSha() == headSHA &&
		!isCISuccess(it)
}

// ciSuccess is GitHub's conclusion string for a successful check run, the
// body a SOURCE_CI record of it carries.
const ciSuccess = "success"

// isCISuccess reports whether it records the configured check's success.
func isCISuccess(it *factoryv1.FeedbackItem) bool {
	return it.GetSource() == factoryv1.FeedbackItem_SOURCE_CI && it.GetBody() == ciSuccess
}

// Declined returns the item's declined set (fingerprints of non-critical
// findings and review.DeclineKeyID keys of critical ones) as the map
// review.Triage, review.RemainingAccept and review.Declined take.
func Declined(item *factoryv1.Item) map[string]bool {
	out := make(map[string]bool, len(item.GetDeclinedFingerprints()))
	for _, fp := range item.GetDeclinedFingerprints() {
		out[fp] = true
	}
	return out
}

// Claim marks each ID consumed by the attempt with epoch: it sets
// `consumer_epoch` and DISPOSITION_CONSUMED by compare-and-swap on each
// record's generation. A record already consumed by the same epoch is left
// as it is (a retried pass is idempotent); one consumed by any other epoch
// is ErrAlreadyConsumed (I3); one that is not OPEN is ErrNotClaimable (A8);
// an epoch older than the item's is ErrStaleEpoch. IDs are processed in
// order and the first failure stops the claim, so a retry with the same
// epoch completes it.
func Claim(ctx context.Context, s store.Store, item *factoryv1.Item, ids []string, epoch int64) error {
	switch {
	case item.GetName() == "":
		return fmt.Errorf("%w: item has no name", ErrInvalidItem)
	case epoch < 1 || epoch < item.GetEpoch():
		return fmt.Errorf("%w: epoch %d, item epoch %d", ErrStaleEpoch, epoch, item.GetEpoch())
	}
	for _, id := range ids {
		if err := claimOne(ctx, s, Name(item.GetName(), id), epoch); err != nil {
			return err
		}
	}
	return nil
}

func claimOne(ctx context.Context, s store.Store, name string, epoch int64) error {
	rec, gen, err := read(ctx, s, name)
	if err != nil {
		return err
	}
	switch {
	case rec.GetConsumerEpoch() == epoch:
		return nil
	case rec.GetConsumerEpoch() != 0:
		return fmt.Errorf("%w: %s by epoch %d", ErrAlreadyConsumed, name, rec.GetConsumerEpoch())
	case rec.GetDisposition() != factoryv1.FeedbackItem_DISPOSITION_OPEN:
		return fmt.Errorf("%w: %s is %s", ErrNotClaimable, name, rec.GetDisposition())
	}
	rec.ConsumerEpoch = epoch
	rec.Disposition = factoryv1.FeedbackItem_DISPOSITION_CONSUMED
	return write(ctx, s, name, rec, gen)
}

// read returns the record at name and its generation. An absent record is
// ErrNotClaimable wrapping store.ErrNotFound.
func read(ctx context.Context, s store.Store, name string) (*factoryv1.FeedbackItem, int64, error) {
	data, gen, err := s.Get(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, 0, fmt.Errorf("%w: %s: %w", ErrNotClaimable, name, err)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("feedback: read %s: %w", name, err)
	}
	rec := &factoryv1.FeedbackItem{}
	if err := proto.Unmarshal(data, rec); err != nil {
		return nil, 0, fmt.Errorf("feedback: decode %s: %w", name, err)
	}
	return rec, gen, nil
}

// write stores the record by compare-and-swap on gen.
func write(ctx context.Context, s store.Store, name string, rec *factoryv1.FeedbackItem, gen int64) error {
	data, err := proto.Marshal(rec)
	if err != nil {
		return fmt.Errorf("feedback: marshal %s: %w", name, err)
	}
	if _, err := s.Put(ctx, name, data, gen); err != nil {
		return fmt.Errorf("feedback: write %s: %w", name, err)
	}
	return nil
}
