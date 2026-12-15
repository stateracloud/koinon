// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/project"
	"github.com/stateracloud/koinon/internal/safego"
)

// startPassportKeys reads the passport signing keys in the background, at once and then every 10 s (ADR 0073
// P1.5): it makes the first key (P1.1, P1.8), runs the rotation (P1.7) and holds the current key. The gateway
// makes each key pair and seals the private key to its own active gateway key. It waits until the key-admin Job
// activated a gateway key that this copy loaded. The returned keeper raises the "current key changed" signal
// (P1.9).
func startPassportKeys(ctx context.Context, pool *pgxpool.Pool, keys *gatewaykeys.Loader, log *slog.Logger) *passportkeys.Keeper {
	k := passportkeys.NewKeeper(passportkeys.Gateway{DB: pool, Keyring: keys.Keyring, Version: project.Version}, log)
	safego.Go(ctx, log, "passport-keys", func(ctx context.Context) {
		k.Run(ctx, passportkeys.Interval)
	})
	return k
}

// assertionKeys holds the current client-assertion key of each algorithm (mcpsignin.AssertionKeys).
type assertionKeys map[string]*passportkeys.AssertionKeeper

// Signer is the current key of the algorithm alg, or nil.
func (a assertionKeys) Signer(alg string) jws.AssertionSigner {
	if k, ok := a[alg]; ok {
		return k.Current()
	}
	return nil
}

// assertionAlgs are the algorithms of the client-assertion keys: ES256 (#1806), and PS256 and RS256 for the
// authorization servers that take an uploaded RSA key (#1931). Each signs with its own key (RFC 8725 section 3.1).
var assertionAlgs = []string{jws.AlgES256, jws.AlgPS256, jws.AlgRS256}

// startAssertionKeys reads the client-assertion keys of private_key_jwt in the background, as startPassportKeys
// reads the passport keys: the same table, rotation and sealing, with the purpose client_assertion, and one key for
// each algorithm (ADR 0096, amendments of 2026-12-14 for #1806, item 2, and of 2026-12-15 for #1931). The sign-in
// requests of a private_key_jwt client sign with the current key of the algorithm that the client and the
// authorization server choose.
func startAssertionKeys(ctx context.Context, pool *pgxpool.Pool, keys *gatewaykeys.Loader, log *slog.Logger) assertionKeys {
	out := assertionKeys{}
	for _, alg := range assertionAlgs {
		k := passportkeys.NewAssertionKeeper(passportkeys.Gateway{
			DB: pool, Keyring: keys.Keyring, Version: project.Version, Purpose: passportkeys.PurposeClientAssertion, Alg: alg,
		}, log.With("purpose", string(passportkeys.PurposeClientAssertion), "alg", alg))
		safego.Go(ctx, log, "client-assertion-keys-"+alg, func(ctx context.Context) {
			k.Run(ctx, passportkeys.Interval)
		})
		out[alg] = k
	}
	return out
}
