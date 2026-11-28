package mutant

import "os"

// MutantFunction reads an unreviewed FACTORY_* variable via ExpandEnv.
func MutantFunction() string {
	return os.ExpandEnv("${FACTORY_UNREVIEWED}")
}
