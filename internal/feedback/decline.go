package feedback

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Decline records the operator's decline of a critic finding (contracts/
// review.md, I10). Only a configured operator account may decline
// (ErrNotOperator); findingID, fingerprint and reason must be set
// (ErrInvalidDecline). class is the finding's class from its receipt: it
// decides what the decline closes.
//
//   - A non-critical class is declined by fingerprint: the key added to the
//     declined set is the fingerprint, and the critic items of that
//     fingerprint of every round are closed. The fingerprint covers the
//     class, so those items are all of this class.
//   - A critical class (review.Critical: CRASH, SECURITY, DATA_CORRUPTION,
//     ACCEPTANCE) is declined only by its own ID: the key is
//     review.DeclineKeyID(findingID) and no item is closed by fingerprint,
//     because a later finding with the same fingerprint is a different
//     finding that still blocks and must still reach the worker. The caller
//     closes the declined round's critic item with CloseCritic once no
//     undeclined accept finding of that round shares the fingerprint.
//
// Three writes, in this order, each idempotent so a crashed or redelivered
// decline is finished by running it again:
//
//  1. The item: the key is appended to `declined_fingerprints` by
//     compare-and-swap on the item's current generation (re-read here, so
//     the caller's copy may be stale; the stored item is returned). Triage
//     and RemainingAccept exclude the finding from then on.
//  2. The decline record `items/{item}/feedback/decline:{findingID}`:
//     SOURCE_OPERATOR, DISPOSITION_CLOSED_DECLINED, body = reason,
//     create-only; an existing record is left as written.
//  3. For a non-critical class, the critic items
//     `critic:{receipt_epoch}:{fingerprint}` of every round that are OPEN or
//     STALE are set to CLOSED_DECLINED by compare-and-swap; this
//     disposition is what keeps them from any claim. A CONSUMED one keeps
//     its consumer epoch (it was delivered); when none exists nothing is
//     needed, the next receipt's triage closes the finding.
func Decline(ctx context.Context, s store.Store, item *factoryv1.Item, pol Policy, findingID, fingerprint string, class factoryv1.FindingClass, reason, by string, now time.Time) (*factoryv1.Item, error) {
	if err := validateDecline(item, pol, findingID, fingerprint, reason, by); err != nil {
		return nil, err
	}
	critical := review.Critical(class)
	key := fingerprint
	if critical {
		key = review.DeclineKeyID(findingID)
	}
	stored, err := declineOnItem(ctx, s, item.GetName(), key)
	if err != nil {
		return nil, err
	}
	rec := &factoryv1.FeedbackItem{
		Id:          DeclineID(findingID),
		Source:      factoryv1.FeedbackItem_SOURCE_OPERATOR,
		Body:        reason,
		Disposition: factoryv1.FeedbackItem_DISPOSITION_CLOSED_DECLINED,
		CreateTime:  timestamppb.New(now),
	}
	if err := createOnce(ctx, s, Name(item.GetName(), rec.GetId()), rec); err != nil {
		return nil, err
	}
	if critical {
		return stored, nil
	}
	if err := closeCritics(ctx, s, item.GetName(), fingerprint); err != nil {
		return nil, err
	}
	return stored, nil
}

func validateDecline(item *factoryv1.Item, pol Policy, findingID, fingerprint, reason, by string) error {
	switch {
	case item.GetName() == "":
		return fmt.Errorf("%w: item has no name", ErrInvalidItem)
	case findingID == "" || fingerprint == "" || reason == "":
		return fmt.Errorf("%w: finding ID, fingerprint and reason are required", ErrInvalidDecline)
	case !pol.IsOperator(by):
		return fmt.Errorf("%w: %q", ErrNotOperator, by)
	}
	return nil
}

// declineOnItem appends the declined-set key to the stored item's
// declined_fingerprints by CAS and returns the stored item.
func declineOnItem(ctx context.Context, s store.Store, name, fingerprint string) (*factoryv1.Item, error) {
	data, gen, err := s.Get(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("feedback: read %s: %w", name, err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		return nil, fmt.Errorf("feedback: decode %s: %w", name, err)
	}
	if slices.Contains(item.GetDeclinedFingerprints(), fingerprint) {
		return item, nil
	}
	item.DeclinedFingerprints = append(item.DeclinedFingerprints, fingerprint)
	data, err = proto.Marshal(item)
	if err != nil {
		return nil, fmt.Errorf("feedback: marshal %s: %w", name, err)
	}
	if _, err := s.Put(ctx, name, data, gen); err != nil {
		return nil, fmt.Errorf("feedback: write %s: %w", name, err)
	}
	return item, nil
}

// createOnce writes rec create-only; an existing record is not an error.
func createOnce(ctx context.Context, s store.Store, name string, rec *factoryv1.FeedbackItem) error {
	data, err := proto.Marshal(rec)
	if err != nil {
		return fmt.Errorf("feedback: marshal %s: %w", name, err)
	}
	_, err = s.Put(ctx, name, data, 0)
	if err != nil && !errors.Is(err, store.ErrPreconditionFailed) {
		return fmt.Errorf("feedback: write %s: %w", name, err)
	}
	return nil
}

// closeCritics closes the critic items of every round whose fingerprint is
// fingerprint.
func closeCritics(ctx context.Context, s store.Store, item, fingerprint string) error {
	names, err := s.List(ctx, Name(item, criticPrefix))
	if err != nil {
		return fmt.Errorf("feedback: list critic items: %w", err)
	}
	for _, name := range names {
		fp, _ := criticFingerprint(strings.TrimPrefix(name, Name(item, "")))
		if fp != fingerprint {
			continue
		}
		if err := closeCritic(ctx, s, name); err != nil {
			return err
		}
	}
	return nil
}

// closeCritic sets the critic item at name to CLOSED_DECLINED when it is
// OPEN or STALE.
func closeCritic(ctx context.Context, s store.Store, name string) error {
	rec, gen, err := read(ctx, s, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !closable[rec.GetDisposition()] {
		return nil
	}
	rec.Disposition = factoryv1.FeedbackItem_DISPOSITION_CLOSED_DECLINED
	return write(ctx, s, name, rec, gen)
}

var closable = map[factoryv1.FeedbackItem_Disposition]bool{
	factoryv1.FeedbackItem_DISPOSITION_OPEN:  true,
	factoryv1.FeedbackItem_DISPOSITION_STALE: true,
}

// DeclineCommand starts an operator decline comment (contracts/review.md,
// *Triage*): `/factory decline <finding-id> <reason…>`, the whole comment
// body after leading and trailing white space is trimmed. The finding ID is
// the first white-space-delimited word after the command; the reason is
// the rest of the body (it may span lines) and must not be empty.
const DeclineCommand = "/factory decline"

// ParseDecline reads a comment body as a decline command. isCommand is
// true when the trimmed body starts with DeclineCommand followed by white
// space or nothing: such a comment is a command, never feedback, whether
// or not it is well formed. findingID and reason are both set only for a
// well-formed command.
func ParseDecline(body string) (findingID, reason string, isCommand bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(body), DeclineCommand)
	if !ok || (rest != "" && !unicode.IsSpace(rune(rest[0]))) {
		return "", "", false
	}
	fields := strings.Fields(rest)
	if len(fields) < 2 {
		return "", "", true
	}
	id := fields[0]
	reason = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), id))
	return id, reason, true
}

// CloseCritic sets the critic item of one round,
// `critic:{receiptEpoch}:{fingerprint}`, to CLOSED_DECLINED when it is OPEN
// or STALE; an absent item needs nothing. Decline closes the critic items of
// a declined non-critical fingerprint; a critical-class finding is declined
// by its own ID (review.DeclineKeyID), so the caller closes that round's
// item with this once no undeclined accept finding of the round shares the
// fingerprint.
func CloseCritic(ctx context.Context, s store.Store, item string, receiptEpoch int64, fingerprint string) error {
	return closeCritic(ctx, s, Name(item, CriticID(receiptEpoch, fingerprint)))
}
