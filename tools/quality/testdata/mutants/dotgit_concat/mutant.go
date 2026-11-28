package dotgitconcat

import (
	"os"
)

// MutantFunction reads .git/HEAD via string concatenation outside internal/trustedrepo.
func MutantFunction(clone string) ([]byte, error) {
	return os.ReadFile(clone + "/.git/HEAD")
}
