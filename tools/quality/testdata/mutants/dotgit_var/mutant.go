package dotgitvar

import (
	"os"
	"path/filepath"
)

var dotGit = ".git"

// MutantFunction reads .git metadata via a variable outside internal/trustedrepo.
func MutantFunction(clone string) ([]byte, error) {
	return os.ReadFile(filepath.Join(clone, dotGit, "HEAD"))
}
