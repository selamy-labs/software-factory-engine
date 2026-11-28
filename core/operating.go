package core

import (
	"context"
	"errors"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/proto"
)

// OperatingControlName is the durable admission and claim hold.
const OperatingControlName = "operating/control"

// ErrPaused means new work has no explicit durable operator release.
var ErrPaused = errors.New("core: operating control is paused or unavailable")

func (s *Service) requireReleased(ctx context.Context) error {
	data, _, err := s.state.Get(ctx, OperatingControlName)
	if err != nil {
		return ErrPaused
	}
	control := &factoryv1.OperatingControl{}
	if proto.Unmarshal(data, control) != nil || control.GetMode() != factoryv1.OperatingControl_MODE_RELEASED {
		return ErrPaused
	}
	return nil
}

// Pause durably holds new admissions and claims without stopping observations.
func (s *Service) Pause(ctx context.Context, reason string) error {
	s.controllerMu.Lock()
	defer s.controllerMu.Unlock()
	_, generation, err := s.state.Get(ctx, OperatingControlName)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	data, err := proto.Marshal(&factoryv1.OperatingControl{Mode: factoryv1.OperatingControl_MODE_PAUSED, Reason: reason})
	if err != nil {
		return err
	}
	_, err = s.state.Put(ctx, OperatingControlName, data, generation)
	return err
}
