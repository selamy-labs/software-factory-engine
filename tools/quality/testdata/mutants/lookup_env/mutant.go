package lookupenv

import (
	"os"
)

// MutantFunction reads an unreviewed FACTORY_* variable via os.LookupEnv.
func MutantFunction() (string, bool) {
	return os.LookupEnv("FACTORY_CUSTOM_ALLOWLIST")
}
