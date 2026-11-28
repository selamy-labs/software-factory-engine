package evil_procrun

import (
	"context"
	"os/exec"
)

// MutantFunction invokes exec.CommandContext from a package named evil_procrun.
func MutantFunction(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "echo", "evil")
	return cmd.Run()
}
