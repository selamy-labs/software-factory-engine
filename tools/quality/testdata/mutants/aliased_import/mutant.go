package aliasedimport

import (
	spawner "os/exec"
)

// MutantFunction attempts to spawn a process using an aliased os/exec import.
func MutantFunction() {
	cmd := spawner.Command("ls")
	_ = cmd.Run()
}
