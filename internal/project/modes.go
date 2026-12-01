// SPDX-License-Identifier: Apache-2.0

package project

import "fmt"

// PostgresMode is the chart's postgres.mode: where Koinon's database comes from.
type PostgresMode string

// Postgres modes.
const (
	// PostgresCNPG has the chart create a CloudNativePG Cluster.
	PostgresCNPG PostgresMode = "cnpg"
	// PostgresExternal uses a database the operator provides.
	PostgresExternal PostgresMode = "external"
)

func (m PostgresMode) String() string { return string(m) }

// Type implements pflag.Value.
func (PostgresMode) Type() string { return "postgres-mode" }

// Set implements flag.Value and accepts only the Postgres modes.
func (m *PostgresMode) Set(s string) error {
	switch v := PostgresMode(s); v {
	case PostgresCNPG, PostgresExternal:
		*m = v
		return nil
	}
	return fmt.Errorf("postgres mode %q is neither %s nor %s", s, PostgresCNPG, PostgresExternal)
}

// UnmarshalText implements encoding.TextUnmarshaler, for config files.
func (m *PostgresMode) UnmarshalText(b []byte) error { return m.Set(string(b)) }
