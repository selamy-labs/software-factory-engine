package publisher

import (
	"context"
	"errors"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// errLeaseHeld is the casPilot mutation's answer when another live holder
// has the lease.
var errLeaseHeld = errors.New("lease held")

// acquireLease is P0: take or renew `publisher_lease` by CAS with an
// expiry of Config.LeaseTTL from now, holder = PassID. Another holder's
// unexpired lease wins and the pass exits without acting (FR-012, F29,
// F38). An expired lease is taken over: the previous pass is dead or
// stuck past its bound.
func (p *Publisher) acquireLease(ctx context.Context) (bool, error) {
	err := p.casPilot(ctx, func(s *factoryv1.PilotState) error {
		lease := s.GetLease()
		now := p.Now()
		if lease != nil && lease.GetHolder() != p.PassID && lease.GetExpireTime().AsTime().After(now) {
			return errLeaseHeld
		}
		s.Lease = &factoryv1.PilotState_Lease{Holder: p.PassID, ExpireTime: timestamppb.New(now.Add(p.Config.LeaseTTL))}
		return nil
	})
	if errors.Is(err, errLeaseHeld) {
		p.logf("pass=%s lease held by another live pass; exiting", p.PassID)
		return false, nil
	}
	return err == nil, err
}

// renewLease extends the lease before a long step. It fails when the
// lease was lost (another pass took over an expired one): the caller stops
// rather than act without the lease.
func (p *Publisher) renewLease(ctx context.Context) error {
	return p.casPilot(ctx, func(s *factoryv1.PilotState) error {
		if s.GetLease().GetHolder() != p.PassID {
			return errLeaseHeld
		}
		s.Lease.ExpireTime = timestamppb.New(p.Now().Add(p.Config.LeaseTTL))
		return nil
	})
}

// releaseTimeout bounds releasing the lease at the end of a pass.
const releaseTimeout = 10 * time.Second

// releaseLease clears the lease when this pass still holds it, so the
// next tick needs no expiry to run. It runs on a short context of its own
// (keeping ctx's values, not its deadline or cancellation): a pass that
// ran out of time still releases.
func (p *Publisher) releaseLease(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	_ = p.casPilot(ctx, func(s *factoryv1.PilotState) error {
		if s.GetLease().GetHolder() != p.PassID {
			return errSkip
		}
		s.Lease = nil
		return nil
	})
}
