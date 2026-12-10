// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/project"
	"github.com/stateracloud/koinon/internal/safego"
)

// passportKeyInterval is how often the gateway tries again to make the first passport key, while no gateway key
// that it holds is active. It is the read interval of the key table (ADR 0073 P1.5).
const passportKeyInterval = 10 * time.Second

// startPassportKey makes the first passport signing key in the background (ADR 0073 P1.1, P1.8): the gateway makes
// the key pair and seals the private key to its own active gateway key, and the key signs at once. It waits until
// the key-admin Job activated a gateway key that this copy loaded. With a key already there it opens it and
// checks it against its row (P1.5).
func startPassportKey(ctx context.Context, pool *pgxpool.Pool, keys *gatewaykeys.Loader, log *slog.Logger) {
	g := passportkeys.Gateway{DB: pool, Keyring: keys.Keyring, Version: project.Version}
	safego.Go(ctx, log, "passport-keys", func(ctx context.Context) {
		ensurePassportKey(ctx, g.Ensure, passportKeyInterval, log)
	})
}

// ensurePassportKey calls ensure until it returns a signer, every interval, and returns it; nil when ctx ends. A
// missing gateway key is the normal state of a new install, so only other errors are logged.
func ensurePassportKey(ctx context.Context, ensure func(context.Context) (*jws.PassportSigner, error), interval time.Duration, log *slog.Logger) *jws.PassportSigner {
	for {
		s, err := ensure(ctx)
		if err == nil {
			log.Info("the current passport signing key is loaded", "kid", s.KeyID())
			return s
		}
		if !errors.Is(err, passportkeys.ErrNoGatewayKey) && ctx.Err() == nil {
			log.Warn("passport signing key", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}
