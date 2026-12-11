// SPDX-License-Identifier: Apache-2.0

package passportkeys

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/stateracloud/koinon/internal/audit"
)

// ActionRotateEmergency is the install audit action of the emergency rotation (P1.10).
const ActionRotateEmergency = "passport.key.rotate_emergency"

// RevokeAll is the emergency rotation (P1.9): it sets every published key (next, current and previous) to
// revoked, and writes one install audit event with their kids in the same transaction. The state trigger deletes
// their envelopes. It runs as koinon-api's role, which may set a key to revoked and nothing else, and writes
// nothing else: no State field and no message to the gateway. Each gateway copy finds the change at its next read
// of the key table, drops its cached passports and makes a new key that signs at once ([Keeper.Refresh]). It
// returns the revoked kids, sorted.
func RevokeAll(ctx context.Context, db audit.Beginner, actor audit.Actor) ([]string, error) {
	var kids []string
	_, err := audit.InPgTx(ctx, db, func(tx pgx.Tx, b audit.Batch) error {
		rows, err := tx.Query(ctx, `UPDATE `+KeysTable+` SET state = $1 WHERE state IN ($2, $3, $4) RETURNING kid`,
			Revoked, Next, Current, Previous)
		if err != nil {
			return err
		}
		if kids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		if kids == nil {
			kids = []string{}
		}
		slices.Sort(kids)
		b.Install(audit.InstallEvent{
			Actor: actor, Action: ActionRotateEmergency, TargetKind: "passport_signing_key", TargetID: KeysTable,
			Before: map[string]any{"published": kids},
			After:  map[string]any{"revoked": kids},
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("passportkeys: revoke the published keys: %w", err)
	}
	return kids, nil
}
