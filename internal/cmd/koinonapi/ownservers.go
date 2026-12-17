// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/mcpask"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/passportcheck"
	"github.com/stateracloud/koinon/internal/passportkeys"
)

// ownServerCheck returns the passport check of Koinon's own tool servers (ADR 0073 amendment 2026-12-14): it wraps one
// server's handler with the server's audience. Without an issuer it refuses every tools/call and tools/list (D6.2).
func ownServerCheck(cfg config, pool *pgxpool.Pool) (func(audience func(*http.Request) string, next http.Handler) http.Handler, error) {
	var v *passport.Verifier
	if cfg.passportIssuer != "" {
		var err error
		// The base audience is never used: the check names the audience of each request (Verifier.WithAudience).
		v, err = passport.NewVerifier(passport.Config{Issuer: cfg.passportIssuer, Audience: cfg.passportIssuer, Keys: passportkeys.Table{DB: pool}})
		if err != nil {
			return nil, fmt.Errorf("the passport check of Koinon's own tool servers: %w", err)
		}
	} else {
		slog.Error("no passport issuer: Koinon's own tool servers refuse every tool call and list")
	}
	q := store.New(pool)
	orgID := func(ctx context.Context, slug string) (string, error) {
		org, err := q.GetOrgBySlug(ctx, slug)
		if err != nil {
			return "", err
		}
		return execution.UUIDString(org.ID.Bytes), nil
	}
	return func(audience func(*http.Request) string, next http.Handler) http.Handler {
		return passportcheck.Handler(passportcheck.Config{Verifier: v, Audience: audience, OrgID: orgID}, next)
	}, nil
}

// fixedAudience is the audience of a server with one URL: the URL that koinon-gateway has for it, "" for none.
func fixedAudience(url string) func(*http.Request) string {
	return func(*http.Request) string { return url }
}

// askAudience is the audience of the approval-gated proxy of one org's server: <mcp-ask-url>/<server name>, the URL
// that koinon-gateway has for its ask target (P2.3).
func askAudience(base string) func(*http.Request) string {
	return func(r *http.Request) string {
		name, ok := strings.CutPrefix(r.URL.Path, mcpask.Path)
		if base == "" || !ok || name == "" || strings.Contains(name, "/") {
			return ""
		}
		return strings.TrimRight(base, "/") + "/" + name
	}
}
