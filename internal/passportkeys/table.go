// SPDX-License-Identifier: Apache-2.0

package passportkeys

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/jws"
)

// Table is the key table as a key source (passport.KeySource): the public keys of the published keys, the keys
// in state next, current and previous (P1.6). koinon-api serves them as the JWK set (P3.5), and Koinon's own
// verifier reads them with the role of its process, not the JWK set that koinon-api serves (P3.6). It reads the
// public columns only, which koinon_app may read.
type Table struct {
	DB store.DBTX
}

// PassportKeys returns the public JWKs of the published keys, oldest first. A row whose JWK is not a public ES256
// key on P-256 with its RFC 7638 kid is left out: it can verify nothing.
func (t Table) PassportKeys(ctx context.Context) ([]jws.JWK, error) {
	rows, err := t.DB.Query(ctx, `SELECT public_jwk FROM `+KeysTable+` WHERE state IN ($1, $2, $3) ORDER BY created_at, kid`,
		Next, Current, Previous)
	if err != nil {
		return nil, fmt.Errorf("passportkeys: read the published keys: %w", err)
	}
	defer rows.Close()
	keys := []jws.JWK{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("passportkeys: read a published key: %w", err)
		}
		var j jws.JWK
		if err := json.Unmarshal(raw, &j); err != nil {
			continue
		}
		if _, err := j.PublicKey(); err != nil {
			continue
		}
		keys = append(keys, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("passportkeys: read the published keys: %w", err)
	}
	return keys, nil
}
