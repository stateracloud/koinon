// SPDX-License-Identifier: Apache-2.0

// Package cli holds what Koinon's binaries share on the command line: flags settable from
// KOINON_* environment variables.
package cli

import (
	"flag"
	"fmt"
	"os"
	"strings"
)

// EnvPrefix starts the environment variable of every flag.
const EnvPrefix = "KOINON_"

// EnvName is the environment variable of a flag: --substrate-ca-file is
// KOINON_SUBSTRATE_CA_FILE.
func EnvName(flagName string) string {
	return EnvPrefix + strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))
}

// BindEnv sets each flag of fs whose environment variable (EnvName) is set. Call it before
// fs.Parse, so that command-line flags win. getenv is os.LookupEnv when nil. The first value
// that does not parse is returned as an error naming its variable.
func BindEnv(fs *flag.FlagSet, getenv func(string) (string, bool)) error {
	if getenv == nil {
		getenv = os.LookupEnv
	}
	var envErr error
	fs.VisitAll(func(f *flag.Flag) {
		key := EnvName(f.Name)
		if v, ok := getenv(key); ok {
			if err := f.Value.Set(v); err != nil && envErr == nil {
				envErr = fmt.Errorf("%s: %w", key, err)
			}
		}
	})
	return envErr
}
