package wrapperfunc

import (
	"context"

	"github.com/selamy-labs/software-factory-engine/internal/trustedrepo"
)

// MutantFunction wraps trustedrepo.Git.Run outside internal/trustedrepo.
func MutantFunction(ctx context.Context, g trustedrepo.Git) (string, error) {
	return g.Run(ctx, "status")
}
