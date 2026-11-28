package fixture

import (
	"fmt"
	"strings"
)

// ValidateIdentity refuses absent or ambiguous serialized Git identity fields.
func ValidateIdentity(name, email string) error {
	if !identityPart(name, "\r\n\x00<>") || !identityPart(email, " \t\r\n\x00<>") {
		return fmt.Errorf("%w: commit identity", ErrInvalidWork)
	}
	return nil
}

func identityPart(value, forbidden string) bool {
	return value != "" && strings.TrimSpace(value) == value && !strings.ContainsAny(value, forbidden)
}

// IdentityEnv sets both signatures; it conveys no trailer or publisher authority.
func IdentityEnv(name, email string) []string {
	return []string{"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + email,
		"GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + email}
}
