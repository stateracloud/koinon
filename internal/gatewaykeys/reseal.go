// SPDX-License-Identifier: Apache-2.0

package gatewaykeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/mcpcredfile"
	"github.com/stateracloud/koinon/internal/sealed"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// Resealer moves every stored value that is sealed to an older gateway key to the active key (ADR 0097 12.4,
// spec 6; ADR 0096 A1.7): the MCP credentials (mcp_servers.credential), the two tokens of each MCP sign-in and
// the client secret and registration access token of each OAuth client. It runs under the gateway's identity:
// only the gateway holds the private keys. Each value is its own write, a compare-and-swap on the envelope that
// was read, so a value that the API or a gateway refresh writes meanwhile is never lost: the row is skipped and a
// rerun moves it. The old key can retire once no value names it.
//
// A revoked sign-in takes no write but its delete (the status trigger of migration 00135), so its tokens are
// skipped and counted in Revoked. They keep the old key in use until koinon-api deletes the row.
type Resealer struct {
	DB store.DBTX
	// Keyring holds the private keys of the active key and every older key a value still names.
	Keyring *secretstore.RecipientKeyring
	// Declared is the sealed columns that their owners declare (registry.Columns, ADR 0131). The run walks the
	// GatewayOnly ones among them. The caller passes them in: the owner of the sign-in columns (mcpsignin)
	// imports this package, so this package cannot read the registry. Run refuses a list with no GatewayOnly column.
	Declared []sealed.Column
	// Org limits the run to one org (a UUID); empty means every org.
	Org    string
	DryRun bool
}

// ResealReport is the result of a run: counts and key IDs, never a value.
type ResealReport struct {
	KeyID     string         // the active key the values move to
	Moved     int            // values written
	WouldMove int            // dry run only
	Skipped   int            // values changed or removed by another writer during the run
	Revoked   int            // tokens of a revoked sign-in, which the run may not change
	Failed    int            // values that did not move
	Failures  map[string]int // by kind: unknown_key, open, format, database
	From      map[string]int // moved (or would move) values by the key they left
	Columns   map[string]int // moved (or would move) values by column, as "table.column"
}

// ErrNoActive is what Run returns with no active key to move to.
var ErrNoActive = errors.New("gatewaykeys: no gateway key is active, so there is nothing to re-seal to")

// ResealColumns are the columns that hold only envelopes sealed to the gateway key, in the order the re-seal
// walks them: the MCP credential, then the GatewayOnly columns of declared, the columns that their owners
// declare (ADR 0131). The re-seal role's grant names exactly these (migrations.go, gatewayResealGrants). An
// Install column is not among them: a gateway key rotation replaces a passport signing key with a new one sealed
// to the new gateway key, and never re-seals it (ADR 0073 P1.7).
func ResealColumns(declared []sealed.Column) []sealed.Column {
	cols := []sealed.Column{{Table: mcpcredfile.ServersTable, Column: mcpcredfile.CredentialColumn}}
	for _, c := range declared {
		if c.GatewayOnly && !c.Install {
			cols = append(cols, c)
		}
	}
	return cols
}

// Run re-seals. It returns the report and, when a row failed, an error after it did the rest.
func (r Resealer) Run(ctx context.Context) (ResealReport, error) {
	rep := ResealReport{Failures: map[string]int{}, From: map[string]int{}, Columns: map[string]int{}}
	cols := ResealColumns(r.Declared)
	if len(cols) == 1 {
		// A caller that does not pass the registry would move the MCP credentials only, and the sign-in tokens
		// and client secrets would keep the old key in use.
		return rep, errors.New("gatewaykeys: the re-seal has no GatewayOnly column to walk: pass the declared sealed columns (registry.Columns)")
	}
	rows, err := List(ctx, r.DB)
	if err != nil {
		return rep, err
	}
	var act *Row
	for i := range rows {
		if rows[i].State == Active {
			act = &rows[i]
		}
	}
	if act == nil {
		return rep, ErrNoActive
	}
	pub, err := act.PublicKey()
	if err != nil {
		return rep, err
	}
	rep.KeyID = pub.ID()
	if !r.Keyring.Has(pub.ID()) {
		return rep, fmt.Errorf("gatewaykeys: this process does not hold the private key of the active key %s", pub.ID())
	}
	for _, c := range cols {
		if err := r.column(ctx, c, pub, &rep); err != nil {
			return rep, err
		}
	}
	if rep.Failed > 0 {
		return rep, fmt.Errorf("gatewaykeys: %d sealed value(s) did not move; the rest did", rep.Failed)
	}
	return rep, nil
}

type resealResult int

const (
	resealNone resealResult = iota
	resealWrote
	resealDry
	resealRevoked
)

var (
	errUnreadable = errors.New("unreadable envelope")
	errSeal       = errors.New("seal the value")
)

// resealKind names why a row failed, from a fixed set (the same kinds the gateway counts).
func resealKind(err error) string {
	switch {
	case errors.Is(err, errUnreadable), errors.Is(err, secretstore.ErrUnsupportedFormat):
		return ReasonFormat
	case errors.Is(err, secretstore.ErrUnknownRecipientKey):
		return ReasonUnknownKey
	case errors.Is(err, secretstore.ErrOpen), errors.Is(err, errSeal):
		return ReasonOpen
	}
	return "database"
}

// column re-seals every value of c that names another key than pub, and adds to rep.
func (r Resealer) column(ctx context.Context, c sealed.Column, pub secretstore.RecipientPublicKey, rep *ResealReport) error {
	q := fmt.Sprintf(`SELECT org_id::text, %[3]s::text FROM %[1]s
		WHERE %[2]s IS NOT NULL AND (%[2]s->>'fmt') = '2' AND (%[2]s->>'recipient_key_id') IS DISTINCT FROM $1`, c.Table, c.Column, c.RowKey())
	args := []any{pub.ID()}
	if r.Org != "" {
		q += ` AND org_id = $2`
		args = append(args, r.Org)
	}
	rs, err := r.DB.Query(ctx, q+` ORDER BY org_id, `+c.RowKey(), args...)
	if err != nil {
		return fmt.Errorf("gatewaykeys: list the values of %s to re-seal: %w", c, err)
	}
	type ref struct{ org, id string }
	var refs []ref
	for rs.Next() {
		var x ref
		if err := rs.Scan(&x.org, &x.id); err != nil {
			rs.Close()
			return err
		}
		refs = append(refs, x)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return err
	}
	for _, x := range refs {
		from, moved, err := r.one(ctx, c, x.org, x.id, pub)
		switch {
		case err != nil:
			rep.Failed++
			rep.Failures[resealKind(err)]++
		case moved == resealWrote:
			rep.Moved++
			rep.From[from]++
			rep.Columns[c.String()]++
		case moved == resealDry:
			rep.WouldMove++
			rep.From[from]++
			rep.Columns[c.String()]++
		case moved == resealRevoked:
			rep.Revoked++
		default:
			rep.Skipped++
		}
	}
	return nil
}

func (r Resealer) one(ctx context.Context, c sealed.Column, org, id string, pub secretstore.RecipientPublicKey) (string, resealResult, error) {
	var old []byte
	err := r.DB.QueryRow(ctx, fmt.Sprintf(`SELECT %s FROM %s WHERE org_id = $1 AND %s = $2`, c.Column, c.Table, c.RowKey()), org, id).Scan(&old)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && old == nil) {
		return "", resealNone, nil
	}
	if err != nil {
		return "", resealNone, err
	}
	var env secretstore.EnvelopeV2
	if err := json.Unmarshal(old, &env); err != nil || env.Format != secretstore.FormatV2 {
		return "", resealNone, errUnreadable
	}
	if env.RecipientKeyID == pub.ID() {
		return "", resealNone, nil // moved by an earlier run, or sealed to the active key by its writer
	}
	b := c.Binding(org, id)
	plain, err := r.Keyring.Open(b, env)
	if err != nil {
		return "", resealNone, err
	}
	defer clear(plain)
	if r.DryRun {
		// A dry run writes nothing, and the re-seal role may not read the status of a sign-in: a revoked
		// sign-in counts as a value that would move.
		return env.RecipientKeyID, resealDry, nil
	}
	ne, err := secretstore.SealV2(pub, b, plain)
	if err != nil {
		return "", resealNone, fmt.Errorf("%w: %w", errSeal, err)
	}
	nb, err := json.Marshal(ne)
	if err != nil {
		return "", resealNone, err
	}
	tag, err := r.DB.Exec(ctx, fmt.Sprintf(`UPDATE %[1]s SET %[2]s = $3 WHERE org_id = $1 AND %[3]s = $2 AND %[2]s = $4::jsonb`,
		c.Table, c.Column, c.RowKey()), org, id, nb, bytes.TrimSpace(old))
	if revokedSignIn(err) {
		return env.RecipientKeyID, resealRevoked, nil
	}
	if err != nil {
		return "", resealNone, err
	}
	if tag.RowsAffected() != 1 {
		return "", resealNone, nil
	}
	return env.RecipientKeyID, resealWrote, nil
}

// revokedSignIn tells whether err is the refusal of the sign-in status trigger: for the re-seal role it
// refuses only the write to a `revoked` row (migration 00135, mcp_sign_ins_status_guard). The test reads the
// name of that trigger function from the error context: a migration that renames the function must change
// this test too, or the re-seal counts a revoked sign-in as a failure.
func revokedSignIn(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "42501" && strings.Contains(pg.Where, "mcp_sign_ins_status_guard")
}
