// SPDX-License-Identifier: Apache-2.0

// Package sealed describes the database columns that hold secretstore envelopes, and walks them.
//
// The owner of a column declares it as a [Column] (ADR 0131). A [Set] is a checked list of columns,
// and its verbs are the only code that reads a column for the key commands: [Set.Usage], [Set.Any],
// [Set.Rewrite], [Set.Read], [Set.Orgs] and [Set.Forget]. Rotation, verify, forget and the trace router
// read the list in internal/sealed/registry; none of them keeps a list of its own.
//
// This package never opens or seals an envelope. A caller passes a function that does, and the verbs
// only choose the rows, hold the row lock and write the result.
package sealed

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/secretstore"
)

// PlatformName is the org and the row name in the binding of a [Column] with Platform set.
const PlatformName = "platform"

// DefaultKey is the column that names a row when [Column.Key] is empty.
const DefaultKey = "id"

// Column is one column that holds envelopes. Its table and column names are part of the AAD of every
// envelope in it, so they must match what the owner's writer binds.
type Column struct {
	// Table and Column name the column. Both are SQL identifiers.
	Table, Column string
	// Key is the column that names a row in the binding's RowID. Empty means [DefaultKey].
	Key string
	// Platform marks the one-row table of the platform: it has no org_id and no Key, it has a boolean
	// column "singleton", and its binding names the org and the row [PlatformName].
	Platform bool
	// Agent, when set, is the column that names the agent that owns the row (the home repository
	// tables). [Set.Forget] reports it for each lost row.
	Agent string
	// Lost says what keys forget does to a row sealed with a lost KEK.
	Lost Lost
	// LostName, when set, gives the name of a lost row in the audit event, from its Key value and its
	// Agent value. Empty means the Key value.
	LostName func(row, agent string) string
	// Secrets, when set, lists the secret strings in the opened value of a row. The trace router
	// scrubs them from traces. A column with no Secrets holds no credential (saved work is files), or
	// it is GatewayOnly.
	Secrets func(plain []byte) []string
	// GatewayOnly marks a column that holds only envelopes v2, sealed to the gateway key (ADR 0097
	// decision 12), and that koinon-api's database role cannot read (the MCP sign-in tokens and
	// client secrets, ADR 0096 A1.4). No verb of a Set reads it: it holds no KEK value to count,
	// rewrite or forget, and koinon-api, which runs the verbs, has no grant to read it. The gateway
	// scrubs its values. It has no Lost and no Secrets. The re-seal Job of a gateway key rotation
	// moves them, except an Install column (gatewaykeys.ResealColumns lists them), and a gateway key
	// that one of their envelopes names cannot retire, because gateway_recipient_key_in_use counts them.
	GatewayOnly bool
	// Install marks a GatewayOnly column of a table that belongs to the install, not to an org: the
	// passport signing keys (ADR 0073, amendment of 2026-12-10, P1.2). The table has no org_id. Its
	// binding names the org [PlatformName] and the row by its Key. It is not a Platform column: the
	// table has many rows. The re-seal Job of a gateway key rotation does not move it, because a
	// gateway key rotation replaces such a key with a new one (P1.7).
	Install bool
}

// Lost is what keys forget does to a row of a [Column] besides it clears the envelope.
type Lost struct {
	// Mark is the SQL assignment that records the loss, for example "credential_lost_at = now()".
	// It is a constant of the owner, never user input.
	Mark string
	// Summary is the key under which the audit event of keys forget lists the row.
	Summary string
	// Notice, for a platform column, is the line keys forget prints when it marks the row lost: what the
	// operator does next.
	Notice string
}

// RowKey is the column that names a row of c in its binding.
func (c Column) RowKey() string {
	if c.Key == "" {
		return DefaultKey
	}
	return c.Key
}

// Binding is the AAD binding of the envelope of the row row of the org org. For a platform column
// both are ignored: the binding names [PlatformName]. For an Install column org is ignored: the
// binding names the org [PlatformName] and the row row.
func (c Column) Binding(org, row string) secretstore.Binding {
	switch {
	case c.Platform:
		org, row = PlatformName, PlatformName
	case c.Install:
		org = PlatformName
	}
	return secretstore.Binding{OrgID: org, Table: c.Table, RowID: row, Column: c.Column}
}

// LostSet is the SET clause of the UPDATE that marks a row of c lost.
func (c Column) LostSet() string { return c.Column + " = NULL, " + c.Lost.Mark }

// Is tells whether c and o name the same column of the same table.
func (c Column) Is(o Column) bool { return c.Table == o.Table && c.Column == o.Column }

func (c Column) String() string { return c.Table + "." + c.Column }

// notV2 is the SQL condition that a stored envelope in col is not a v2 envelope (sealed to a gateway
// key, ADR 0097 decision 12). A v2 envelope names no KEK, so no KEK command counts, lists or changes it.
func notV2(col string) string { return "(" + col + "->>'fmt') IS DISTINCT FROM '2'" }

var identifier = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// Set is a checked list of columns, in the order the verbs walk them. Make one with [NewSet].
type Set struct{ cols []Column }

// NewSet checks the columns and returns them as a Set. It refuses a name that is not a plain SQL
// identifier (the names go into SQL text), a column listed twice, a column with no Lost mark or
// summary, a platform column with a Key or an Agent, a GatewayOnly column with a Lost rule, Secrets or
// Platform, an Install column that is not GatewayOnly or has an Agent, and an empty list.
func NewSet(cols ...Column) (*Set, error) {
	if len(cols) == 0 {
		return nil, errors.New("sealed: a set needs at least one column")
	}
	seen := map[[2]string]bool{}
	for _, c := range cols {
		for _, name := range []string{c.Table, c.Column, c.Key, c.Agent} {
			if name != "" && !identifier.MatchString(name) {
				return nil, fmt.Errorf("sealed: %q in %s is not a plain SQL identifier", name, c)
			}
		}
		if c.Table == "" || c.Column == "" {
			return nil, fmt.Errorf("sealed: a column needs a table and a column name, got %q", c)
		}
		if c.GatewayOnly {
			if c.Lost != (Lost{}) || c.Secrets != nil || c.Platform {
				return nil, fmt.Errorf("sealed: %s is GatewayOnly: no KEK verb reads it, so it has no Lost, no Secrets and is no platform column", c)
			}
		} else if c.Lost.Mark == "" || c.Lost.Summary == "" {
			return nil, fmt.Errorf("sealed: %s has no Lost mark or summary: keys forget would not know what to do", c)
		}
		if c.Install && (!c.GatewayOnly || c.Agent != "") {
			return nil, fmt.Errorf("sealed: %s is an Install column: it is GatewayOnly and has no Agent", c)
		}
		if c.Platform && (c.Key != "" || c.Agent != "") {
			return nil, fmt.Errorf("sealed: %s is a platform column: it has no Key and no Agent", c)
		}
		k := [2]string{c.Table, c.Column}
		if seen[k] {
			return nil, fmt.Errorf("sealed: %s is listed twice", c)
		}
		seen[k] = true
	}
	return &Set{cols: append([]Column(nil), cols...)}, nil
}

// Columns returns the columns in walk order. The caller may change the slice.
func (s *Set) Columns() []Column { return append([]Column(nil), s.cols...) }

// kek is the columns the verbs read, in walk order: every column but the GatewayOnly ones.
func (s *Set) kek() []Column {
	out := make([]Column, 0, len(s.cols))
	for _, c := range s.cols {
		if !c.GatewayOnly {
			out = append(out, c)
		}
	}
	return out
}

// Querier is the part of a pool or a transaction that the read verbs need.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Beginner is a pool: it can read and it can begin a transaction.
type Beginner interface {
	Querier
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Usage counts the stored KEK envelopes per KEK ID. A v2 envelope names no KEK and is not counted.
func (s *Set) Usage(ctx context.Context, db Querier) (map[string]int, error) {
	out := map[string]int{}
	for _, c := range s.kek() {
		rows, err := db.Query(ctx, fmt.Sprintf(
			`SELECT %[2]s->>'kek_id', count(*) FROM %[1]s WHERE %[2]s IS NOT NULL AND `+notV2(c.Column)+` GROUP BY 1`, c.Table, c.Column))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] += n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Any tells whether any stored value is sealed under a KEK, so that some KEK is needed to read it.
func (s *Set) Any(ctx context.Context, db Querier) (bool, error) {
	for _, c := range s.kek() {
		var found bool
		if err := db.QueryRow(ctx, fmt.Sprintf(
			`SELECT EXISTS (SELECT 1 FROM %s WHERE %s IS NOT NULL AND `+notV2(c.Column)+`)`, c.Table, c.Column)).Scan(&found); err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

// Row names one stored envelope.
type Row struct {
	Column Column
	// Org is the org ID as text, or [PlatformName].
	Org string
	// ID is the value of the column's Key as text, or [PlatformName].
	ID string
}

// Binding is the AAD binding of the row's envelope.
func (r Row) Binding() secretstore.Binding { return r.Column.Binding(r.Org, r.ID) }

// Failure is a row that a walk could not handle.
type Failure struct {
	Row Row
	Err error
}

// Report is what a walk did. A walk goes on after the failure of one row; it stops only when it cannot
// list the rows of a column, which it records as a failure with an empty ID, because the database is most
// likely gone for the rest of the run.
type Report struct {
	// Seen counts the rows the function ran on and did not fail.
	Seen int
	// Changed counts the rows that Rewrite wrote.
	Changed int
	// Failures lists the failed rows in walk order.
	Failures []Failure
}

// rows lists the rows of c that hold a KEK envelope, ordered by org and key. A platform column lists
// its one row when it holds one.
func (s *Set) rows(ctx context.Context, db Querier, c Column) ([]Row, error) {
	if c.Platform {
		var found bool
		if err := db.QueryRow(ctx, fmt.Sprintf(
			`SELECT EXISTS (SELECT 1 FROM %s WHERE %s IS NOT NULL AND `+notV2(c.Column)+`)`, c.Table, c.Column)).Scan(&found); err != nil || !found {
			return nil, err
		}
		return []Row{{Column: c, Org: PlatformName, ID: PlatformName}}, nil
	}
	rs, err := db.Query(ctx, fmt.Sprintf(
		`SELECT org_id::text, %[3]s::text FROM %[1]s WHERE %[2]s IS NOT NULL AND `+notV2(c.Column)+` ORDER BY org_id, %[3]s`,
		c.Table, c.Column, c.RowKey()))
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []Row
	for rs.Next() {
		r := Row{Column: c}
		if err := rs.Scan(&r.Org, &r.ID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

// where is the WHERE clause that picks the row r with the arguments $1 (org) and $2 (row). The platform
// row is picked by the flag, and its two arguments are compared with each other so that the numbering
// stays the same.
func where(c Column) string {
	if c.Platform {
		return `WHERE singleton AND $1 = $2`
	}
	return `WHERE org_id = $1 AND ` + c.RowKey() + ` = $2`
}

// RewriteFunc turns the stored bytes of a row into new bytes. It returns nil bytes when the row stays as
// it is. An error fails the row; the walk goes on.
type RewriteFunc func(b secretstore.Binding, stored []byte) ([]byte, error)

// Rewrite runs fn over every KEK envelope. Each row has its own transaction and is locked (FOR UPDATE)
// from its read to its write, so a writer of the row waits and fn sees the value it replaces. A row that
// was deleted or cleared since the listing, and a v2 envelope, are skipped. A failed row is recorded and
// the walk goes on.
func (s *Set) Rewrite(ctx context.Context, db Beginner, fn RewriteFunc) Report {
	var rep Report
	s.walk(ctx, db, &rep, func(r Row) (bool, error) {
		changed := false
		err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			var raw []byte
			err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT %[2]s FROM %[1]s `+where(r.Column)+` FOR UPDATE`, r.Column.Table, r.Column.Column), r.Org, r.ID).Scan(&raw)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && raw == nil) {
				return nil // deleted or cleared meanwhile
			}
			if err != nil {
				return err
			}
			if isV2(raw) {
				return nil
			}
			out, err := fn(r.Binding(), raw)
			if err != nil || out == nil {
				return err
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %[1]s SET %[2]s = $3 `+where(r.Column), r.Column.Table, r.Column.Column), r.Org, r.ID, out); err != nil {
				return err
			}
			changed = true
			return nil
		})
		return changed, err
	}, &rep.Changed)
	return rep
}

// ReadFunc looks at the stored bytes of a row. An error fails the row.
type ReadFunc func(b secretstore.Binding, stored []byte) error

// Read runs fn over every KEK envelope without a lock and without a write. A row that was deleted or
// cleared since the listing, and a v2 envelope, are skipped. A failed row is recorded and the walk goes on.
func (s *Set) Read(ctx context.Context, db Querier, fn ReadFunc) Report {
	var rep Report
	s.walk(ctx, db, &rep, func(r Row) (bool, error) {
		var raw []byte
		err := db.QueryRow(ctx, fmt.Sprintf(`SELECT %[2]s FROM %[1]s `+where(r.Column), r.Column.Table, r.Column.Column), r.Org, r.ID).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && raw == nil) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if isV2(raw) {
			return false, nil
		}
		return false, fn(r.Binding(), raw)
	}, nil)
	return rep
}

// walk lists each column and runs one on each row. Seen counts the rows that did not fail.
func (s *Set) walk(ctx context.Context, db Querier, rep *Report, one func(Row) (bool, error), changed *int) {
	for _, c := range s.kek() {
		rows, err := s.rows(ctx, db, c)
		if err != nil {
			rep.Failures = append(rep.Failures, Failure{Row: Row{Column: c}, Err: err})
			return
		}
		for _, r := range rows {
			ch, err := one(r)
			if err != nil {
				rep.Failures = append(rep.Failures, Failure{Row: r, Err: err})
				continue
			}
			rep.Seen++
			if ch && changed != nil {
				*changed++
			}
		}
	}
}

func isV2(raw []byte) bool {
	f, err := secretstore.EnvelopeFormat(raw)
	return err == nil && f == secretstore.FormatV2
}

// Orgs lists the orgs that own a value sealed with the KEK, in ID order. Platform columns belong to no
// org and are not read.
func (s *Set) Orgs(ctx context.Context, db Querier, kek string) ([]pgtype.UUID, error) {
	var parts []string
	for _, c := range s.kek() {
		if !c.Platform {
			parts = append(parts, fmt.Sprintf(`SELECT org_id FROM %s WHERE %s->>'kek_id' = $1`, c.Table, c.Column))
		}
	}
	if len(parts) == 0 {
		return nil, nil
	}
	rows, err := db.Query(ctx, strings.Join(parts, " UNION ")+" ORDER BY 1", kek)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[pgtype.UUID])
}

// LostRow is a row that [Set.Forget] marked lost.
type LostRow struct {
	Column Column
	// Name is the row as the audit event names it.
	Name string
	// Agent is the agent that owns the row, when the column has an Agent.
	Agent string
}

// Forget marks lost, in tx, every value of the org that is sealed with the KEK: the envelope is cleared
// and the column's Lost mark is set. The columns run in Set order, the rows of a column in the order the
// database returns them. The caller owns the transaction, so it can add what else must stand or fall
// with the marks (the audit event, new repository epochs). Platform columns are not changed here.
func (s *Set) Forget(ctx context.Context, tx Querier, org pgtype.UUID, kek string) ([]LostRow, error) {
	var out []LostRow
	for _, c := range s.kek() {
		if c.Platform {
			continue
		}
		agent := c.Agent
		if agent == "" {
			agent = c.RowKey()
		}
		rows, err := tx.Query(ctx, fmt.Sprintf(`UPDATE %[1]s SET %[3]s WHERE org_id = $1 AND %[2]s->>'kek_id' = $2 RETURNING %[4]s::text, %[5]s::text`,
			c.Table, c.Column, c.LostSet(), c.RowKey(), agent), org, kek)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.Table, err)
		}
		for rows.Next() {
			var row, ag string
			if err := rows.Scan(&row, &ag); err != nil {
				rows.Close()
				return nil, err
			}
			l := LostRow{Column: c, Name: row}
			if c.Agent != "" {
				l.Agent = ag
			}
			if c.LostName != nil {
				l.Name = c.LostName(row, ag)
			}
			out = append(out, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("%s: %w", c.Table, err)
		}
	}
	return out, nil
}
