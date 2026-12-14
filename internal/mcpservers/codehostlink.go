// SPDX-License-Identifier: Apache-2.0

package mcpservers

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/connectors"
	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/db/store"
)

// The link of a server to a code-host connection (ADR 0091 decision 3) makes the server's code-host
// tools count a repository of that connection's list as inside. A server linked to the connection of
// another host would turn calls to that host into inside calls, so every write of a link checks that
// the server's URL names a host known to act on the connection's host (connectors.Type.ServesMCP,
// #117). The writes are Create and SetDataClass; a URL change clears the link (UpdateMCPServer,
// UpdateDeclaredMCPServer), and a change of a declared connection's host clears the links it no longer
// serves (UnlinkMismatchedServers).

// linkTarget is the connection a declaration links to, read and locked before the server row is
// written; nil when d links none.
type linkTarget struct{ conn *store.Connection }

// lockLinkTarget reads the connection d names and keeps it locked (FOR SHARE) until the transaction
// ends, so its host cannot change under the link. It takes the connection's lock before the
// server's, the order UnlinkMismatchedServers takes them in.
func lockLinkTarget(ctx context.Context, q *store.Queries, org pgtype.UUID, d Declaration) (linkTarget, error) {
	if d.CodeHostConnection == "" {
		return linkTarget{}, nil
	}
	conn, err := q.GetConnectionForMCPLink(ctx, store.GetConnectionForMCPLinkParams{OrgID: org, ID: connectionParam(d)})
	if errors.Is(err, pgx.ErrNoRows) {
		return linkTarget{}, invalid("codeHostConnectionId is not a connection of this org")
	}
	if err != nil {
		return linkTarget{}, err
	}
	return linkTarget{conn: &conn}, nil
}

// check refuses the link of a server at serverURL, the URL of the row as written.
func (l linkTarget) check(serverURL string) error {
	if l.conn == nil {
		return nil
	}
	if err := servesMCP(*l.conn, serverURL); err != nil {
		return invalid("codeHostConnectionId: %s", err.Error())
	}
	return nil
}

// servesMCP checks that a server at serverURL may act through conn. A connection that is not a code
// host, or whose host cannot be resolved, serves no server.
func servesMCP(conn store.Connection, serverURL string) error {
	t, ok := connectors.Get(conn.Connector)
	if !ok || t.Spec.Capabilities == nil {
		return fmt.Errorf("the connection %q is not a code-host connection", conn.DisplayName)
	}
	site, err := codehost.SiteOf(conn.Config)
	if err != nil {
		return fmt.Errorf("the connection %q has no readable host: %w", conn.DisplayName, err)
	}
	loc, err := site.Location(t)
	if err != nil {
		return fmt.Errorf("the connection %q has no readable host: %w", conn.DisplayName, err)
	}
	return t.ServesMCP(loc, conn.McpHosts, serverURL)
}

// MismatchedServers lists the servers of conn's org linked to conn that conn, as it is, does not
// serve: the servers UnlinkMismatchedServers would unlink. It writes nothing. The rows are locked
// (FOR UPDATE) until the transaction ends.
func MismatchedServers(ctx context.Context, q *store.Queries, conn store.Connection) ([]store.McpServer, error) {
	linked, err := q.ListMCPServersLinkedToConnectionForUpdate(ctx, store.ListMCPServersLinkedToConnectionForUpdateParams{OrgID: conn.OrgID, ConnectionID: conn.ID})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(linked, func(cur store.McpServer) bool { return servesMCP(conn, cur.Url) == nil }), nil
}

// UnlinkMismatchedServers clears the code-host link of every server of org linked to conn that conn,
// as it is now, does not serve: called in the transaction that changed the connection's hosts (a
// declared connection's baseUrl or mcpHosts, or an admin's extra MCP host removed, #240, #644), after
// the change. Each unlink is audited as mcp_server.data_class.reset with the given reason
// (connection_host_changed, connection_declared_mcp_hosts_changed, connection_mcp_host_removed); the
// servers' kind and legs stay. It returns the servers it unlinked.
func UnlinkMismatchedServers(ctx context.Context, q *store.Queries, b audit.Batch, actor audit.Actor, conn store.Connection, reason string) ([]store.McpServer, error) {
	mismatched, err := MismatchedServers(ctx, q, conn)
	if err != nil {
		return nil, err
	}
	for _, cur := range mismatched {
		out, err := q.SetMCPServerDataClass(ctx, store.SetMCPServerDataClassParams{
			OrgID: cur.OrgID, ID: cur.ID, Kind: cur.Kind,
			ExposesUntrustedInput: cur.ExposesUntrustedInput, ExposesPrivateData: cur.ExposesPrivateData,
		})
		if err != nil {
			return nil, err
		}
		before, after := declarationOf(cur), declarationOf(out)
		b.Org(audit.Event{
			Org: cur.OrgID, Actor: actor, Action: "mcp_server.data_class.reset", TargetKind: "mcp_server", TargetID: cur.ID.String(),
			Before: map[string]any{"name": cur.Name, "kind": before.Kind, "dataClass": before.Legs, "codeHostConnectionId": before.CodeHostConnection},
			After: map[string]any{
				"name": out.Name, "kind": after.Kind, "dataClass": after.Legs, "codeHostConnectionId": after.CodeHostConnection,
				"reason": reason,
			},
		})
	}
	return mismatched, nil
}

// ExtraHostClaim says why host, parsed by connectors.ParseMCPHost, cannot be an extra MCP host of the
// connection self (#240): it is one of own (the connection's own web and API hosts, which it serves
// already; as an extra host it would outlive a base URL change and keep servers of the old code host
// linked), a host of an embedded connector type, or the web or API host or an extra host of another
// connection of the org, removed ones included (a removed declared connection returns with its
// Secret). One host name is one operator, so it serves one code host. The admin's API and the
// declarative importer both check each host with it; the caller holds the org's MCP host lock
// (LockOrgMCPHosts), so two changes cannot both pass. Empty means free.
func ExtraHostClaim(ctx context.Context, q *store.Queries, org, self pgtype.UUID, own []string, host string) (string, error) {
	if slices.Contains(own, host) {
		return fmt.Sprintf("%s is already a host of this connection (its own web or API host)", host), nil
	}
	if name, ok := connectors.ReservedMCPHost(host); ok {
		return fmt.Sprintf("%s is a host of the %s connector", host, name), nil
	}
	rows, err := q.ListConnections(ctx, org)
	if err != nil {
		return "", err
	}
	for _, other := range rows {
		if other.ID == self {
			continue
		}
		t, ok := connectors.Get(other.Connector)
		if !ok || t.Spec.Capabilities == nil {
			continue
		}
		site, err := codehost.SiteOf(other.Config)
		if err != nil {
			return "", fmt.Errorf("the connection %q has no readable host: %w", other.DisplayName, err)
		}
		loc, err := site.Location(t)
		if err != nil {
			return "", fmt.Errorf("the connection %q has no readable host: %w", other.DisplayName, err)
		}
		if slices.Contains(t.MCPHosts(loc, other.McpHosts), host) {
			return fmt.Sprintf("%s is already a host of the connection %q", host, other.DisplayName), nil
		}
	}
	return "", nil
}

// ExtraHostsClaim checks a whole list of extra MCP hosts (connectors.ParseMCPHosts made it) for the
// connection self of type t at loc, with ExtraHostClaim: the reason for the first host that is
// taken, or empty.
func ExtraHostsClaim(ctx context.Context, q *store.Queries, org, self pgtype.UUID, t *connectors.Type, loc connectors.Location, hosts []string) (string, error) {
	own := t.MCPHosts(loc, nil)
	for _, h := range hosts {
		why, err := ExtraHostClaim(ctx, q, org, self, own, h)
		if why != "" || err != nil {
			return why, err
		}
	}
	return "", nil
}

// OwnHostClash says why a connection of type t at loc cannot own the hosts it would serve (#240): one
// of them is an extra MCP host of another connection of the org, removed ones included, or is in its
// own extra list (redundant: after a base URL change that extra host would keep servers of the old
// code host linked). Two connections that share a web host stay allowed; only a clash with an extra
// list is refused. The caller holds the org's MCP host lock (LockOrgMCPHosts), so an add of an extra
// host and a create or base URL change cannot both pass. Empty means free.
func OwnHostClash(ctx context.Context, q *store.Queries, org, self pgtype.UUID, t *connectors.Type, loc connectors.Location, ownExtra []string) (string, error) {
	own := t.MCPHosts(loc, nil)
	for _, h := range own {
		if slices.Contains(ownExtra, h) {
			return fmt.Sprintf("%s is already an extra MCP host of this connection; remove it from the connection's MCP hosts first", h), nil
		}
	}
	rows, err := q.ListConnections(ctx, org)
	if err != nil {
		return "", err
	}
	for _, other := range rows {
		if other.ID == self {
			continue
		}
		for _, h := range own {
			if slices.Contains(other.McpHosts, h) {
				return fmt.Sprintf("%s is already an extra MCP host of the connection %q; one host name is one operator and serves one code host", h, other.DisplayName), nil
			}
		}
	}
	return "", nil
}
