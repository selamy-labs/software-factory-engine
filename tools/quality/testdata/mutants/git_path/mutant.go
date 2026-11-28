package gitpath

import (
	"context"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

// MutantFunction invokes git via an absolute path outside internal/trustedrepo.
func MutantFunction(ctx context.Context) (procrun.Result, error) {
	return procrun.Run(ctx, procrun.Options{}, "/usr/bin/git", "status")
}
