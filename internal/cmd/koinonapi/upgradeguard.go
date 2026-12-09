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
// gateway recipient key.
var ErrV1MCPCredentials = errors.New("stored MCP credentials are still envelope v1")

// The required upgrade stop for the v1 MCP credentials. Every release from firstSealStop to requiredStop still
// reads v1, has gateway_recipient_keys and keys seal-mcp, and activates a gateway recipient key with the chart's
// default values. v0.1.0-rc.28 and rc.29 have the command too, but their chart activates no key by default.
const (
	firstSealStop = "v0.1.0-rc.30"
	requiredStop  = "v0.1.0-rc.41"
	lastNoSeal    = "v0.1.0-rc.27"
)

// checkNoV1MCPCredentials is the upgrade preflight. It reads the envelope header of every stored MCP
// credential (never a value) and fails while any is not v2. "koinon-api migrate" runs it by default (ADR 0097
// decision 12 slice 5): no component of this release serves a v1 credential, so an upgrade that left one would
// take that server's tools away until someone moves it. The check is strict: it refuses whatever the schema has
// and whether or not a gateway recipient key is active, and the error names the required stop, a release that
// still serves v1 while keys seal-mcp moves the credentials, or, for an install already past that stop, its own
// release. It does not check which release wrote the schema. A database with no mcp_servers table yet is a fresh
// install: nothing is stored, so nothing blocks.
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
		return fmt.Errorf("%w: %d credential(s), and this release serves none of them; no migration was applied. "+
			"Seal them at a required stop first: upgrade to %s (any release from %s to %s works, so an install on one "+
			"of them stays where it is), with gateway.mcp.koinon.recipientKey.enabled=true, and wait until a gateway "+
			"recipient key is active (with the switch off, no key is ever active and keys seal-mcp cannot run). Then run "+
			"\"koinon-api keys seal-mcp\" (try --dry-run first), check that \"koinon-api keys verify\" reports 0 in v1, "+
			"and upgrade to this release again. An install that already runs a release after %s runs keys seal-mcp with "+
			"that release instead. An upgrade from %s or earlier straight to this release is not supported",
			ErrV1MCPCredentials, n, requiredStop, firstSealStop, requiredStop, requiredStop, lastNoSeal)
	}
	return nil
}
