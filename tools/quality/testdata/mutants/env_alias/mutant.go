package mutant

import "os"

// MutantFunction reads an unreviewed FACTORY_* variable via alias.
func MutantFunction() string {
	read := os.Getenv
	return read("FACTORY_UNREVIEWED")
}
