package syscallforkexec

import (
	"syscall"
)

// MutantFunction spawns a process directly via syscall.ForkExec outside internal/procrun.
func MutantFunction() (int, error) {
	return syscall.ForkExec("/bin/sh", []string{"/bin/sh"}, &syscall.ProcAttr{})
}
