package core

import (
	"context"
	"errors"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/board"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// OpenObserverService owns the local root and operator identity without recovering
// worker attempts, provisioning credentials, or creating an executor.
func OpenObserverService(ctx context.Context, root string, state store.Store, cfg *factoryv1.BoardConfig, api board.API) (*Service, error) {
	service, err := OpenService(root, state, state, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	token, err := createAuthToken(root)
	if err != nil {
		_ = service.Close()
		return nil, err
	}
	observer, err := board.New(ctx, cfg, state, api)
	if err != nil {
		_ = service.Close()
		return nil, err
	}
	service.authToken, service.observer = token, observer
	return service, nil
}

// RunObservations updates durable evidence without dispatching work.
func (s *Service) RunObservations(ctx context.Context) { s.observer.Run(ctx) }

// InspectBoard is the Core-owned application query consumed by the BFF.
func (s *Service) InspectBoard(ctx context.Context, _ *factoryv1.InspectBoardRequest) (*factoryv1.InspectBoardResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.observer == nil {
		return nil, errors.New("core: observer is not configured")
	}
	return &factoryv1.InspectBoardResponse{View: s.observer.Inspect(ctx, time.Now())}, nil
}

// AuthorizeOperator verifies the same local capability used by the Core CLI.
// Missing identity always fails closed, including services created without auth.
func (s *Service) AuthorizeOperator(values []string) bool {
	return validOperatorToken(s.authToken, values)
}
