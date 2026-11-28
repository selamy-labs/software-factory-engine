package raw_syscall

import (
	"syscall"
)

func MutantFunction() (uintptr, uintptr, syscall.Errno) {
	return syscall.RawSyscall(syscall.SYS_EXECVE, 0, 0, 0)
}
