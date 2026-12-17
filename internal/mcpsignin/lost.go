// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"context"
	"fmt"

	"github.com/stateracloud/koinon/internal/db/store"
)

// LostError is the last error of a sign-in that MarkLost marked lost. It names no key and no token.
const LostError = "the gateway key that sealed its tokens is lost (retired or unknown): sign in again"

// MarkLost marks lost each sign-in whose access token or refresh token names a gateway key that
// gateway_recipient_keys lists as `retired` or does not list at all (ADR 0096 A1.7). Such a token never opens
// again, and the gateway fails closed (ADR 0097 12.6). The forget of a lost gateway key marks its sign-ins lost in
// its own transaction (ADR 0097, amendment of 2026-12-17); this sweep is the guard. The test
// is on the table, not on the keys this process holds, so a copy that has not loaded a new key yet does not
// drop a good sign-in.
//
// koinon-gateway runs it in its key loop, after each load of its keys: it passes MarkLost to its key loader
// (gatewaykeys.Loader.MarkLost), because gatewaykeys may not import this package. It runs as the gateway's own
// role, which may set the status only to `needs_sign_in` or `lost`. The
// update clears both tokens and the refresh lease, sets the last error, and increases the refresh version, so
// a copy that opened a token of the row drops it (A1.5). It changes only rows in status `active` or
// `needs_sign_in`: a `revoked` row takes no write (koinon-api deletes it), and a `lost` row is done. It returns
// the number of sign-ins it marked. A run parks on a lost sign-in and posts "Sign in again" (slice 5 of #237).
func MarkLost(ctx context.Context, db store.DBTX) (int64, error) {
	tag, err := db.Exec(ctx, `UPDATE `+SignInsTable+` SET status = 'lost', access_token = NULL, refresh_token = NULL,
			refresh_version = refresh_version + 1, lease_holder = NULL, lease_until = NULL, last_error = $1
		WHERE status IN ('active', 'needs_sign_in')
			AND (`+lostKey(AccessTokenColumn)+` OR `+lostKey(RefreshTokenColumn)+`)`, LostError)
	if err != nil {
		return 0, fmt.Errorf("mcpsignin: mark the sign-ins under a lost gateway key: %w", err)
	}
	return tag.RowsAffected(), nil
}

// lostKey is the SQL condition that the envelope in col names a gateway key that is retired or not listed.
func lostKey(col string) string {
	return `(` + col + ` IS NOT NULL AND NOT EXISTS (SELECT 1 FROM gateway_recipient_keys k
		WHERE k.key_id = ` + col + ` ->> 'recipient_key_id' AND k.state <> 'retired'))`
}
