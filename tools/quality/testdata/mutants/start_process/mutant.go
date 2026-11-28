package startprocess

import (
	"os"
)

// MutantFunction spawns a process directly via os.StartProcess outside internal/procrun.
func MutantFunction() (*os.Process, error) {
	return os.StartProcess("/usr/bin/git", []string{"git"}, &os.ProcAttr{})
}
