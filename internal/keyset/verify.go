// SPDX-License-Identifier: Apache-2.0

package keyset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/stateracloud/koinon/internal/secretstore"
)

// ErrVerifyFailed is returned by Verify when at least one stored value does not open.
var ErrVerifyFailed = errors.New("some stored values do not open with the key set")

// Verify opens every sealed value with the key set and reports how many open. It is read-only: it
// takes no row lock, writes no row and no audit event, and the plaintext is cleared at once. It is
// the check after a restore (docs: Back up and restore): the database and the keys come from two
// backups, and a pair that do not match shows as values that do not open, which this finds before a
// run needs one. It reads the key set and the rows it is given; it never wraps a key, so a KMS that
// is down shows as failures of the kind "unknown_kek" or "open", not as a changed row.
//
// It returns ErrVerifyFailed (joined with nothing else) when a value does not open, after it has
// printed one line per failing value: the table, the org and the row, and why. It also returns it when
// the MCP sign-in counts cannot be read, after one line with the class of that error. Nothing printed is
// secret. A value marked lost (keys forget) has no envelope and is not counted.
func (t *Tool) Verify(ctx context.Context) error {
	ks, err := t.Store.Load(ctx)
	if err != nil {
		return err
	}
	defer func() {
		for _, k := range ks.Keys {
			clear(k)
		}
	}()
	ring, err := t.ring(ks)
	if err != nil {
		return err
	}
	opened, failed := 0, 0
	kinds := map[string]int{}
	rep := t.set().Read(ctx, t.Pool, func(b secretstore.Binding, raw []byte) error {
		var env secretstore.Envelope
		if err := json.Unmarshal(raw, &env); err != nil || secretstore.UnsupportedFormat(env) {
			return errUnreadable
		}
		plain, err := ring.Open(b, env)
		if err != nil {
			return err
		}
		clear(plain)
		opened++
		return nil
	})
	for _, f := range rep.Failures {
		c := f.Row.Column
		if f.Row.ID == "" {
			return fmt.Errorf("list %s.%s: %w", c.Table, c.Column, f.Err)
		}
		failed++
		kind := failureKind(f.Err)
		kinds[kind]++
		_, _ = fmt.Fprintf(t.Out, "FAIL %s.%s org %s row %s: %s\n", c.Table, c.Column, f.Row.Org, f.Row.ID, kind)
	}
	// The sign-in counts read the database only. An error of them is not a value, so it is not in the
	// failed count: it has its own line with the class of the error, never its text, which can quote data.
	countsErr := t.signInUsage(ctx)
	if countsErr != nil {
		_, _ = fmt.Fprintf(t.Out, "FAIL MCP sign-in counts: %s (%s)\n", databaseErrorClass(countsErr), verifyHint("database"))
	}
	_, _ = fmt.Fprintf(t.Out, "%d value(s) opened, %d failed.\n", opened, failed)
	// The v1 MCP credentials count (ADR 0097 12.5 step 3): zero means the move is done. v2 values need the
	// gateway key, which this command does not hold, so they are counted, not opened.
	if v2, v1, err := t.V2Usage(ctx); err == nil {
		n := 0
		for _, c := range v2 {
			n += c
		}
		_, _ = fmt.Fprintf(t.Out, "MCP credentials: %d in v1, %d in v2 (counted, not opened here).\n", v1, n)
	}
	if failed > 0 {
		for _, k := range []string{"unknown_kek", "open", "envelope", "database"} {
			if kinds[k] > 0 {
				_, _ = fmt.Fprintf(t.Out, "  %s: %d (%s)\n", k, kinds[k], verifyHint(k))
			}
		}
		return ErrVerifyFailed
	}
	if countsErr != nil {
		return ErrVerifyFailed
	}
	return nil
}

// databaseErrorClass names a database error without its text: "database", and the SQLSTATE when Postgres sent
// one. The message and detail of a Postgres error can quote a row, so they are never printed.
func databaseErrorClass(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return "database, SQLSTATE " + pg.Code
	}
	return "database"
}

// verifyHint says what a failure kind usually means after a restore.
func verifyHint(kind string) string {
	switch kind {
	case "unknown_kek":
		return "the key set lacks the KEK that sealed the value: restore the key backup that holds it, then run keys status"
	case "open":
		return "the KEK is there but the value does not open: the keys and the database come from different installs or the value changed"
	case "envelope":
		return "the stored value is not a sealed envelope this build reads"
	}
	return "the database could not be read"
}

// signInUsage prints the MCP sign-ins by status and the sign-in flows (ADR 0096 A1.7). koinon-api cannot read a
// sign-in token (it is sealed to the gateway key, and its role has no grant on the column), so the sign-ins are
// counted, not opened. The PKCE verifier of a flow is under the KEK: Verify opened it above. A flow with no
// verifier lost it to keys forget and cannot complete. A pending flow waits for its callback: it has not expired
// and no callback claimed it. A claimed flow is being redeemed now, or koinon-api stopped during its callback; it
// is never redeemed again, and it is deleted when it expires. A database without the tables (before migration
// 00135, SQLSTATE 42P01) prints nothing; any other error is returned.
func (t *Tool) signInUsage(ctx context.Context) error {
	var active, needs, lost, revoked, pending, claimed, expired, noVerifier int
	err := t.Pool.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE status = 'active'), count(*) FILTER (WHERE status = 'needs_sign_in'),
			count(*) FILTER (WHERE status = 'lost'), count(*) FILTER (WHERE status = 'revoked')
		FROM mcp_sign_ins`).Scan(&active, &needs, &lost, &revoked)
	if err == nil {
		err = t.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE expires_at > now() AND claimed_at IS NULL),
			count(*) FILTER (WHERE expires_at > now() AND claimed_at IS NOT NULL), count(*) FILTER (WHERE expires_at <= now()),
			count(*) FILTER (WHERE code_verifier IS NULL) FROM mcp_sign_in_flows`).Scan(&pending, &claimed, &expired, &noVerifier)
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "42P01" {
		return nil
	}
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(t.Out, "MCP sign-ins: %d active, %d need a sign-in, %d lost, %d revoked (tokens sealed to the gateway key: counted, not opened here).\n",
		active, needs, lost, revoked)
	_, _ = fmt.Fprintf(t.Out, "MCP sign-in flows: %d pending, %d claimed by a callback, %d expired; %d lost its PKCE verifier (keys forget).\n",
		pending, claimed, expired, noVerifier)
	return nil
}
