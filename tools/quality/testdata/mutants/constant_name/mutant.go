package constantname

import (
	"os"
)

const k = "FACTORY_CUSTOM_ALLOWLIST"

// MutantFunction reads an unreviewed FACTORY_* environment variable via constant expression.
func MutantFunction() string {
	return os.Getenv(k)
}
