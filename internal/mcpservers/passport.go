// SPDX-License-Identifier: Apache-2.0

package mcpservers

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
)

// ActionPassportSet is the org audit action of a change of a server's passport setting.
const ActionPassportSet = "mcp_server.passport.set" //nolint:gosec // an audit action name, not a credential

// SetPassport turns the agent passport of a server on or off (ADR 0073 decision 8): when it is on, koinon-gateway
// sends the server a passport with each call. It is off for every server that an org registers. It works for every
// source: a declared server's Secret does not carry it, and the Secret's next apply leaves it alone. A change writes
// one org audit event, mcp_server.passport.set, with the setting before and after; no change writes none.
func (s *Service) SetPassport(ctx context.Context, org pgtype.UUID, actor audit.Actor, id string, on bool) (Server, error) {
	sid, err := parseID(id)
	if err != nil {
		return Server{}, err
	}
	var out store.McpServer
	err = s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		cur, err := q.GetMCPServer(ctx, store.GetMCPServerParams{OrgID: org, ID: sid})
		if err != nil {
			return err
		}
		if out, err = q.SetMCPServerPassport(ctx, store.SetMCPServerPassportParams{OrgID: org, ID: sid, Passport: on}); err != nil {
			return err
		}
		if cur.Passport == out.Passport {
			return nil
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: ActionPassportSet, TargetKind: "mcp_server", TargetID: id,
			Before: map[string]any{"name": cur.Name, "passport": cur.Passport},
			After:  map[string]any{"name": out.Name, "passport": out.Passport},
		})
		return nil
	})
	if err != nil {
		return Server{}, mapErr(err)
	}
	return toServer(out), nil
}
