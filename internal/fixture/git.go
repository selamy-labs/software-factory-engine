// Package fixture is the deterministic worker and the scripted critic of
// the `model_route: none` / `critic_route: none` path.
package fixture

import (
	"github.com/selamy-labs/software-factory-engine/internal/trustedrepo"
)

// ErrGit wraps every git failure.
var ErrGit = trustedrepo.ErrGit

// Identity settings for commits.
const (
	IdentityName  = trustedrepo.IdentityName
	IdentityEmail = trustedrepo.IdentityEmail
)

// Git runs git with strict security defaults.
type Git = trustedrepo.Git
