package gitshell

import (
	"context"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

// MutantFunction invokes git via a shell wrapper command outside internal/trustedrepo.
func MutantFunction(ctx context.Context) (procrun.Result, error) {
	return procrun.Run(ctx, procrun.Options{}, "/bin/sh", "-c", "git status")
}
