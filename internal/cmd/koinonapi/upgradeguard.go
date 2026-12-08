// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrV1MCPCredentials means the upgrade preflight found MCP credentials that are not yet sealed to the
// gateway key.
var ErrV1MCPCredentials = errors.New("stored MCP credentials are still envelope v1")

// checkNoV1MCPCredentials is the upgrade preflight. It reads the envelope header of every stored MCP
// credential (never a value) and fails while any is not v2. "koinon-api migrate" runs it by default (ADR 0097
// decision 12 slice 5): no component of this release serves a v1 credential, so an upgrade that left one would
// take that server's tools away until someone moves it. A database with no mcp_servers table yet is a
// fresh install: nothing is stored, so nothing blocks.
func checkNoV1MCPCredentials(ctx context.Context, db *sql.DB) error {
	var n int64
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM mcp_servers WHERE credential IS NOT NULL AND (credential->>'fmt') IS DISTINCT FROM '2'`).Scan(&n)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("count the v1 MCP credentials: %w", err)
	}
	if n > 0 {
		return fmt.Errorf("%w: %d credential(s), and this release serves none of them. With the release that runs now, "+
			"run \"koinon-api keys seal-mcp\" (try --dry-run first) and check that \"koinon-api keys verify\" reports 0 in v1, "+
			"then upgrade again; no migration was applied", ErrV1MCPCredentials, n)
	}
	return nil
}
