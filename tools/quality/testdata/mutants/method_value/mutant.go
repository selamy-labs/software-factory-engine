package methodvalue

import (
	"context"

	"github.com/selamy-labs/software-factory-engine/internal/trustedrepo"
)

// MutantFunction references a method value of trustedrepo.Git outside internal/trustedrepo.
func MutantFunction(ctx context.Context, g trustedrepo.Git) (string, error) {
	fn := g.Run
	return fn(ctx, "status")
}
