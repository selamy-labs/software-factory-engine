package alternateswrite

import (
	"os"
	"path/filepath"
)

// MutantFunction writes to alternates file outside internal/trustedrepo.
func MutantFunction(store string) error {
	return os.WriteFile(filepath.Join(store, "objects", "info", "alternates"), []byte("data"), 0o644)
}
