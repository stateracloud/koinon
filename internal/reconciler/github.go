// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/connectors"
	"github.com/stateracloud/koinon/internal/agentconfig"
	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/codehost/providers"
	"github.com/stateracloud/koinon/internal/connections"
	"github.com/stateracloud/koinon/internal/connectors/github"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
)

// The repo.read grant (plan item C2) is a gateway egress route: the gateway holds the installation
// token, narrowed to the bound repositories with read-only permissions, and the sandbox holds none
// (EgressRoutes). The token cache mints a new token once one is within its refresh margin of
// expiry (github.DefaultRefreshMargin, 10 of its 60 minutes). What the grant cannot express is listed
// in connectors/README.md.

// GitHubTokens mints the read-only tokens of a code-host connection. The name is historical:
// the interface is provider-neutral (internal/codehost).
type GitHubTokens interface {
	ReadToken(ctx context.Context, conn store.Connection, scope codehost.Scope) (codehost.Token, error)
}

// GitHubApps mints tokens as the connection's App, with the private key read from the
// connection's stored secret fields. Client caches tokens until they near expiry. Hosts
// defaults to the shipped providers with Client as the GitHub client.
type GitHubApps struct {
	Keys   connections.Opener
	Client *github.Client
	Hosts  *codehost.Registry
}

// ReadToken implements GitHubTokens.
func (g GitHubApps) ReadToken(ctx context.Context, conn store.Connection, scope codehost.Scope) (codehost.Token, error) {
	hosts := g.Hosts
	if hosts == nil {
		hosts = providers.New(g.Client)
	}
	p, ok := hosts.Get(conn.Connector)
	if !ok {
		return codehost.Token{}, fmt.Errorf("connection %s is a %s connection, which is not a code host", conn.ID.String(), conn.Connector)
	}
	c, err := connections.Load(ctx, g.Keys, conn)
	if err != nil {
		return codehost.Token{}, err
	}
	acc, err := p.Open(ctx, c, scope)
	if err != nil {
		return codehost.Token{}, err
	}
	return acc.Token(), nil
}

// GitHubRead is what an agent's GitHub grant renders into its sandbox.
type GitHubRead struct {
	// Provider is how messages and the provider profile name the code host: "GitHub", "Gitea".
	Provider string
	// ConnectionID is the bound connection.
	ConnectionID string
	// Repositories are the bound repositories, owner/name.
	Repositories []string
	// Permissions the token is narrowed to; all "read".
	Permissions map[string]string
	// Endpoints are the enforced L7 endpoints the grant allows.
	Endpoints []execution.Endpoint
}

// GitHubReadAccess returns the direct GitHub access cfg grants. ok is false when the grant has
// no allowed scope with network rules, or no repositories are bound: then nothing is rendered
// and the sandbox cannot reach GitHub at all.
func GitHubReadAccess(cfg agentconfig.Config) (read GitHubRead, ok bool, err error) {
	return GitHubReadAccessAt(cfg, "")
}

// GitHubReadAccessAt is GitHubReadAccess for a connection whose host has the given base URL (the
// connection's baseUrl; empty is the connector's default host). The network rules are rendered
// at that host (ADR 0062), so nothing else is reachable.
func GitHubReadAccessAt(cfg agentconfig.Config, baseURL string) (read GitHubRead, ok bool, err error) {
	rg, ok, err := providers.Default().ReadGrant(cfg)
	if err != nil || !ok {
		return GitHubRead{}, false, err
	}
	connector, ct, scopes, b := rg.Connector, rg.Type, rg.Scopes, rg.Binding
	loc, err := ct.Locate(baseURL)
	if err != nil {
		return GitHubRead{}, false, fmt.Errorf("github grant: %w", err)
	}
	hosts, err := ct.NetworkAt(loc, rg.Preset, scopes, b.Targets)
	if err != nil {
		return GitHubRead{}, false, fmt.Errorf("github grant: %w", err)
	}
	perms := ct.Permissions(scopes...)
	for p, level := range perms {
		if level != "read" {
			return GitHubRead{}, false, fmt.Errorf("github grant: scope with network rules asks for %s=%s; tokens in the sandbox are read-only", p, level)
		}
	}
	name := connector
	if c, err := codehost.CapabilitiesOf(ct); err == nil && c.DisplayName != "" {
		name = c.DisplayName
	}
	read = GitHubRead{Provider: name, ConnectionID: b.ConnectionID, Repositories: slices.Clone(b.Targets), Permissions: perms}
	for _, h := range hosts {
		read.Endpoints = append(read.Endpoints, execution.Endpoint{
			Host: h.Host, Port: uint32(h.Port), //nolint:gosec // ports are schema-bounded
			Protocol: "rest", Allow: l7Rules(h.Allow), Deny: l7Rules(h.Deny),
		})
	}
	return read, len(read.Endpoints) > 0, nil
}

func l7Rules(in []connectors.HTTPRule) []execution.L7Rule {
	out := make([]execution.L7Rule, 0, len(in))
	for _, r := range in {
		out = append(out, execution.L7Rule{Method: r.Method, Path: r.Path, Query: r.Query})
	}
	return out
}

// baseURLOf returns the base URL of the host of the agent's code-host connection, empty for the
// default host or an agent with no code-host binding.
func (r *Reconciler) baseURLOf(ctx context.Context, w *work) (string, error) {
	site, err := r.siteOf(ctx, w)
	return site.BaseURL, err
}

// siteOf returns the site of the agent's code-host connection: its base URL (checked against the URL
// policy) and its CA bundle. It is the zero Site for the default host or an agent with no code-host binding.
func (r *Reconciler) siteOf(ctx context.Context, w *work) (codehost.Site, error) {
	connector, b, ok := providers.Default().Binding(w.cfg)
	if !ok || b.ConnectionID == "" {
		return codehost.Site{}, nil
	}
	var id pgtype.UUID
	if err := id.Scan(b.ConnectionID); err != nil || !id.Valid {
		return codehost.Site{}, fmt.Errorf("github grant: bad connection ID %q", b.ConnectionID)
	}
	conn, err := r.q.GetConnection(ctx, store.GetConnectionParams{OrgID: w.org.ID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return codehost.Site{}, nil // ensureGitHub reports a missing connection when the grant needs one
	}
	if err != nil {
		return codehost.Site{}, fmt.Errorf("github grant: read %s connection %s: %w", connector, b.ConnectionID, err)
	}
	site, err := codehost.SiteOf(conn.Config)
	if err != nil {
		return codehost.Site{}, fmt.Errorf("github grant: connection %s: %w", b.ConnectionID, err)
	}
	if site.BaseURL != "" {
		// Checked again at render with a fresh lookup, as for provider URLs.
		if err := r.cfg.URLPolicy.CheckSandboxStrict(ctx, site.BaseURL); err != nil {
			return codehost.Site{}, fmt.Errorf("github grant: connection %s: %w", b.ConnectionID, err)
		}
	}
	return site, nil
}
