package envexpandvar

import "os"

// MutantFunction reads an unreviewed FACTORY_* secret via os.Expand and os.Getenv.
func MutantFunction() string {
	return os.Expand("${FACTORY_UNREVIEWED_SECRET}", os.Getenv)
}
