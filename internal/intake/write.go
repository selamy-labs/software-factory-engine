package intake

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Sentinels write returns when a durable fence, not a dependency, refused
// the admission. Admit maps them to rejection reasons.
var (
	errIndexExists  = errors.New("intake: index entry exists")
	errCapacityLost = errors.New("intake: capacity lost at pilot state CAS")
)

var writeRejections = []struct {
	err    error
	reason factoryv1.RejectionReason
}{
	{errIndexExists, factoryv1.RejectionReason_REJECTION_REASON_DUPLICATE},
	{errCapacityLost, factoryv1.RejectionReason_REJECTION_REASON_CAPACITY},
}

// writeRejection maps a fence refusal to its reason.
func writeRejection(err error) (factoryv1.RejectionReason, bool) {
	for _, r := range writeRejections {
		if errors.Is(err, r.err) {
			return r.reason, true
		}
	}
	return factoryv1.RejectionReason_REJECTION_REASON_UNSPECIFIED, false
}

// written is one object an admission created, for rollback.
type written struct {
	name string
	gen  int64
}

// write performs steps 1 to 5 of Admit. Every failure after step 1 rolls
// back what was written, so a refused admission leaves no item.
func write(ctx context.Context, s store.Store, cfg Config, item *factoryv1.Item, v *verdict, spec []byte) error {
	data, err := proto.Marshal(item)
	if err != nil {
		return fmt.Errorf("intake: marshal item: %w", err)
	}
	itemGen, err := s.Put(ctx, item.GetName(), data, 0)
	if err != nil {
		return fmt.Errorf("intake: write item: %w", err)
	}
	done := []written{{item.GetName(), itemGen}}
	issue := IssueName(item.GetName())
	issueGen, err := s.Put(ctx, issue, []byte(v.issue.Body), 0)
	if err != nil {
		return rollback(ctx, s, fmt.Errorf("intake: write issue body: %w", err), done)
	}
	done = append(done, written{issue, issueGen})
	specName := SpecName(item.GetName())
	specGen, err := s.Put(ctx, specName, spec, 0)
	if err != nil {
		return rollback(ctx, s, fmt.Errorf("intake: write spec: %w", err), done)
	}
	done = append(done, written{specName, specGen})
	index := IndexName(v.owner, v.repo, v.request.GetIssueNumber())
	indexGen, err := s.Put(ctx, index, []byte(item.GetName()), 0)
	if err != nil {
		return rollback(ctx, s, indexErr(err), done)
	}
	done = append(done, written{index, indexGen})
	if err := activate(ctx, s, cfg, item.GetName()); err != nil {
		return rollback(ctx, s, err, done)
	}
	return nil
}

func indexErr(err error) error {
	if errors.Is(err, store.ErrPreconditionFailed) {
		return errIndexExists
	}
	return fmt.Errorf("intake: write index: %w", err)
}

// rollback deletes what was written, newest first (the index entry, the
// spec, the issue body, then the item), and returns cause. A failed delete replaces
// cause: the caller must then not treat the outcome as a clean rejection.
func rollback(ctx context.Context, s store.Store, cause error, done []written) error {
	for i := len(done) - 1; i >= 0; i-- {
		if err := s.Delete(ctx, done[i].name, done[i].gen); err != nil {
			return fmt.Errorf("intake: rollback %s after %v: %w", done[i].name, cause, err)
		}
	}
	return cause
}

// casAttempts bounds how often activate re-reads pilot/state after another
// writer (the publisher renewing its lease, say) moved its generation.
const casAttempts = 3

var errPilotStateContended = errors.New("intake: pilot state changed under every CAS attempt")

// activate sets PilotState.active_item by compare-and-swap on the
// generation it read, replacing an active item that is finished (MERGED or
// PARKED) or missing in the same CAS that admits (B3: nothing else clears
// it). Capacity is re-checked against that same read, so the check and the
// write are atomic with respect to every other CAS writer: a
// re-read that shows the slot taken is errCapacityLost (a rejection); a
// generation that keeps moving is errPilotStateContended (an error the
// caller retries). The item records hasCapacity reads are outside the CAS;
// that is bounded (README, contracts/intake.md step 5): anything that
// takes capacity back writes pilot/state, or would be a move of the active
// item, which must be MERGED or PARKED (terminal) for admission, so a stale
// read can only refuse.
func activate(ctx context.Context, s store.Store, cfg Config, item string) error {
	for range casAttempts {
		state, gen, err := readPilotState(ctx, s)
		if err != nil {
			return err
		}
		ok, err := hasCapacity(ctx, s, state, cfg)
		if err != nil {
			return err
		}
		if !ok {
			return errCapacityLost
		}
		state.ActiveItem = item
		data, err := proto.Marshal(state)
		if err != nil {
			return fmt.Errorf("intake: marshal pilot state: %w", err)
		}
		_, err = s.Put(ctx, PilotStateName, data, gen)
		if err == nil {
			return nil
		}
		if !errors.Is(err, store.ErrPreconditionFailed) {
			return fmt.Errorf("intake: write pilot state: %w", err)
		}
	}
	return errPilotStateContended
}
