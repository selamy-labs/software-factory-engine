package git_dynamic_tolower

import (
	"context"
	"strings"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

func MutantFunction(ctx context.Context) (procrun.Result, error) {
	return procrun.Run(ctx, procrun.Options{}, strings.ToLower("GIT"), "status")
}
