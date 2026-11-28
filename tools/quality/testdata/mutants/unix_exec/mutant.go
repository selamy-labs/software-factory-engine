package mutant

import u "golang.org/x/sys/unix"

// MutantFunction executes a process via golang.org/x/sys/unix.
func MutantFunction() error {
	return u.Exec("/bin/sh", []string{"sh"}, nil)
}
