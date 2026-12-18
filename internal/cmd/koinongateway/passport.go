// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/gateway/passportroute"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/passport"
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

// signerReady is the gauge koinon_gateway_passport_signer_ready: 1 while this copy can sign passports, that is it
// has a passport issuer and its keeper holds a current key; 0 otherwise. It is registered in every setup of the
// gateway, so an alert on 0 also sees a copy that runs no keeper.
type signerReady struct {
	issuer string
	keeper atomic.Pointer[passportkeys.Keeper]
}

// newSignerReady registers the gauge with reg (nil: not registered).
func newSignerReady(issuer string, reg prometheus.Registerer) *signerReady {
	r := &signerReady{issuer: issuer}
	g := prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "koinon_gateway_passport_signer_ready",
		Help: "1 while this copy can sign passports: it has a passport issuer and a current passport signing key.",
	}, r.value)
	if reg != nil {
		reg.MustRegister(g)
	}
	return r
}

func (r *signerReady) value() float64 {
	if k := r.keeper.Load(); r.issuer != "" && k != nil && k.Current() != nil {
		return 1
	}
	return 0
}

// newPassportMinter builds the passport mint client of this copy (ADR 0073, amendment of 2026-12-10, P2.4): it asks
// koinon-api for each payload on the internal listener, checks it, signs it with the keeper's current key, and
// gives the passport out only when the verifier on the key table accepts it. The verifier reads the published keys
// with the gateway's own database role (P3.6). Without --passport-issuer it builds no client, and the MCP path refuses
// every call to a target that wants a passport (ADR 0073 amendment 2026-12-14, D6).
func newPassportMinter(cfg config, copyID string, pool *pgxpool.Pool, keeper *passportkeys.Keeper, log *slog.Logger) (*passportroute.Client, error) {
	if cfg.passportIssuer == "" || keeper == nil {
		log.Info("the passport signer is off: no --passport-issuer or no passport signing keys")
		return nil, nil
	}
	// The base verifier's audience is never used: each check names its audience (Verifier.WithAudience).
	verifier, err := passport.NewVerifier(passport.Config{Issuer: cfg.passportIssuer, Audience: cfg.passportIssuer, Keys: passportkeys.Table{DB: pool}})
	if err != nil {
		return nil, err
	}
	c, err := passportroute.NewClient(passportroute.ClientConfig{
		URL: cfg.stateURL, Token: func() (string, error) { return readToken(cfg.stateTokenFile) }, CopyID: copyID,
		Issuer: cfg.passportIssuer, Keys: keeper, Verifier: verifier, Log: log,
	})
	if err != nil {
		return nil, err
	}
	log.Info("the passport signer is configured; it signs while it holds a current passport signing key (koinon_gateway_passport_signer_ready)", "issuer", cfg.passportIssuer)
	return c, nil
}

// passportSource gives the MCP path its passports (ADR 0073 amendment 2026-12-14): a cache in front of the mint client,
// so one Mint call serves a run, audience, scope and tool for 75 % of the passport's lifetime (P2.5).
type passportSource struct{ cache *passportroute.Cache }

func newPassportSource(c *passportroute.Client, keeper *passportkeys.Keeper) passportSource {
	return passportSource{cache: passportroute.NewCache(c, keeper, nil)}
}

func (s passportSource) Passport(ctx context.Context, r mcpgateway.PassportRequest) (mcpgateway.Passport, error) {
	p, err := s.cache.Get(ctx, passportroute.Request{
		Org: r.OrgID, Agent: r.Agent, Run: r.Run, Audience: r.Audience, Scope: r.Scope, Tool: r.Tool,
		Approval: r.Approval, ArgsSHA256: r.ArgsSHA256, Discovery: r.Discovery,
	})
	if err != nil {
		return mcpgateway.Passport{}, passportErrorOf(err)
	}
	return mcpgateway.Passport{Token: p.Token, ID: p.ID}, nil
}

// passportErrorOf gives the MCP path an error of the cache: a refusal with a fixed reason becomes a
// *mcpgateway.PassportError with the class of the reason. Any other error stays as it is: the MCP path refuses with
// passport_unavailable, which is transient.
func passportErrorOf(err error) error {
	reason := passportroute.Reason(err)
	if reason == "" {
		return err
	}
	transient, _ := passportroute.Transient(reason)
	return &mcpgateway.PassportError{Reason: reason, Transient: transient, Err: err}
}

// noteSigner logs one error when the MCP path has no passport source (ADR 0073 amendment 2026-12-14, D6): without the
// gateway key, or with keys that load no signer, every call to a target that wants a passport is refused.
func noteSigner(log *slog.Logger, src mcpgateway.PassportSource) {
	if src != nil {
		return
	}
	log.Error("no agent passport signer: every call to Koinon's own tool servers, and to an org's server with the passport on, is refused (passport_unavailable); the MCP path needs the gateway key (gateway.mcp.koinon.recipientKey.enabled)")
}
