package dotgit_dynamic_tolower

import (
	"os"
	"path/filepath"
	"strings"
)

func MutantFunction(clone string) ([]byte, error) {
	return os.ReadFile(filepath.Join(clone, strings.ToLower(".GIT"), "HEAD"))
}
