package config

import "os"

// unset reports that env is set but the variable is empty or missing.
func ResolveSecret(plain, env string) (value string, unset bool) {
	if env == "" {
		return plain, false
	}

	value = os.Getenv(env)

	return value, value == ""
}
