// SPDX-License-Identifier: Apache-2.0

package pgtest

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Find returns the "table" or "table.column" names of the public schema whose rows hold needle: as text in the
// JSON form of a row (every column but bytea), or as bytes in a bytea column. A spec uses it to prove that a
// planted secret is stored nowhere in clear text; its control plants the clear value and expects to find it.
func Find(ctx context.Context, db *pgxpool.Pool, needle string) ([]string, error) {
	rows, err := db.Query(ctx, `SELECT c.table_name, c.column_name, c.data_type
		FROM information_schema.columns c
		JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name
		WHERE c.table_schema = 'public' AND t.table_type = 'BASE TABLE'
		ORDER BY c.table_name, c.ordinal_position`)
	if err != nil {
		return nil, err
	}
	type col struct{ table, column, typ string }
	cols, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (col, error) {
		var c col
		return c, r.Scan(&c.table, &c.column, &c.typ)
	})
	if err != nil {
		return nil, err
	}
	var tables []string
	var found []string
	for _, c := range cols {
		ident := pgx.Identifier{c.table}.Sanitize()
		if !slices.Contains(tables, c.table) {
			tables = append(tables, c.table)
			var hit bool
			if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+ident+` x WHERE strpos(row_to_json(x)::text, $1) > 0)`, needle).Scan(&hit); err != nil {
				return nil, err
			}
			if hit {
				found = append(found, c.table)
			}
		}
		if c.typ == "bytea" {
			var hit bool
			q := `SELECT EXISTS (SELECT 1 FROM ` + ident + ` WHERE position($1::bytea IN ` + pgx.Identifier{c.column}.Sanitize() + `) > 0)`
			if err := db.QueryRow(ctx, q, []byte(needle)).Scan(&hit); err != nil {
				return nil, err
			}
			if hit {
				found = append(found, c.table+"."+c.column)
			}
		}
	}
	return found, nil
}
