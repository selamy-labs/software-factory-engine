package gogitimport

import (
	"github.com/go-git/go-git/v5/plumbing"
)

// MutantFunction inspects a git repository using go-git outside internal/trustedrepo.
func MutantFunction() plumbing.Hash {
	return plumbing.ZeroHash
}
