package env_var_func

import (
	"os"
)

var ge = os.Getenv

func MutantFunction() string {
	return ge("FACTORY_CUSTOM_ALLOWLIST")
}
