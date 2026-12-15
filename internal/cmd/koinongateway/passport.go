// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stateracloud/koinon/internal/gatewaykeys"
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

// startAssertionKeys reads the client-assertion keys of private_key_jwt in the background, as startPassportKeys
// reads the passport keys: the same table, rotation and sealing, with the purpose client_assertion (ADR 0096,
// amendment of 2026-12-14 for #1806, item 2). The sign-in requests of a private_key_jwt client sign with the
// current key of the returned keeper.
func startAssertionKeys(ctx context.Context, pool *pgxpool.Pool, keys *gatewaykeys.Loader, log *slog.Logger) *passportkeys.Keeper {
	k := passportkeys.NewKeeper(passportkeys.Gateway{
		DB: pool, Keyring: keys.Keyring, Version: project.Version, Purpose: passportkeys.PurposeClientAssertion,
	}, log.With("purpose", string(passportkeys.PurposeClientAssertion)))
	safego.Go(ctx, log, "client-assertion-keys", func(ctx context.Context) {
		k.Run(ctx, passportkeys.Interval)
	})
	return k
}
