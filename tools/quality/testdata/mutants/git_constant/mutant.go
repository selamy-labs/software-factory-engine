package gitconstant

import (
	"context"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

const gitBin = "git"

// MutantFunction invokes git via a named constant outside internal/trustedrepo.
func MutantFunction(ctx context.Context) (procrun.Result, error) {
	return procrun.Run(ctx, procrun.Options{}, gitBin, "status")
}
