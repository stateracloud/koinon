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
	// Purpose is the purpose of the keys that the table gives: PurposePassport (the zero value) for the JWK set
	// at /.well-known/jwks.json and Koinon's verifier, PurposeClientAssertion for the JWK set of the OAuth
	// clients that use private_key_jwt (ADR 0096, amendment for #1806).
	Purpose Purpose
}

// PassportKeys returns the public JWKs of the published ES256 keys, oldest first. A row whose JWK is not a public
// ES256 key on P-256 with its RFC 7638 kid is left out: it can verify nothing. The RSA client-assertion keys are not
// in a JWK set: an admin uploads them to the authorization server (UploadKeys; ADR 0096, amendment for #1931).
func (t Table) PassportKeys(ctx context.Context) ([]jws.JWK, error) {
	purpose := t.Purpose
	if purpose == "" {
		purpose = PurposePassport
	}
	rows, err := t.DB.Query(ctx, `SELECT public_jwk FROM `+KeysTable+` WHERE purpose = $4 AND alg = $5 AND state IN ($1, $2, $3) ORDER BY created_at, kid`,
		Next, Current, Previous, string(purpose), jws.AlgES256)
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
