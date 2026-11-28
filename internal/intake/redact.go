package intake

import "regexp"

// Redacted replaces every key-shaped value in the recorded request.
const Redacted = "[redacted]"

// keyPattern matches an OpenRouter key (`sk-or-` followed by at least 16
// key characters) or any 32-plus character run of base64 or hex characters,
// the shape of every API token the factory could meet. The request never
// legitimately carries one (FR-003); a value that looks like one is
// redacted before anything is recorded.
var keyPattern = regexp.MustCompile(`sk-or-[A-Za-z0-9_-]{16,}|[A-Za-z0-9+/=_-]{32,}`)

func redact(s string) string {
	return keyPattern.ReplaceAllLiteralString(s, Redacted)
}
