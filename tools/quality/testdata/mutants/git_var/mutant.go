package gitvar

import (
	"context"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

var gitBin = "git"

// MutantFunction invokes git via a variable outside internal/trustedrepo.
func MutantFunction(ctx context.Context) (procrun.Result, error) {
	return procrun.Run(ctx, procrun.Options{}, gitBin, "status")
}
