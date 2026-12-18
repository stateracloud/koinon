// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
	"github.com/stateracloud/koinon/internal/registryconn"
)

// registryGrants reads the registry connections that the agents of the pass have a grant of (ADR 0139 decision 9,
// #2005) and returns them by agent. The reconciler never reads a login: its role cannot (migration 00163). The State
// names each sealed login by the org, registryconn.ID and login_hash, which a trigger sets from the stored envelope,
// and a gateway copy reads the envelope with its own role and opens it, as it does the tokens of an MCP sign-in
// (ADR 0096 A1.4).
//
// Nothing uses a connection for a request yet: the State carries it, but no route names it (slice 5 of #1998).
func (r *Reconciler) registryGrants(ctx context.Context, items []*work) (map[agentKey][]gatewayplan.RegistryGrant, error) {
	orgs := map[pgtype.UUID]store.ListOrgsToReconcileRow{}
	agents := map[agentKey]*work{}
	for _, w := range items {
		if w.agent.Status != store.AgentStatusActive {
			continue
		}
		orgs[w.org.ID] = w.org
		agents[agentKey{w.org.ID, w.agent.ID}] = w
	}
	out := map[agentKey][]gatewayplan.RegistryGrant{}
	var errs []error
	for id, org := range orgs {
		rows, err := r.q.ListGrantedRegistryConnections(ctx, id)
		if err != nil {
			errs = append(errs, fmt.Errorf("org %s: read the registry connections: %w", org.Slug, err))
			continue
		}
		for _, row := range rows {
			w, ok := agents[agentKey{id, row.AgentID}]
			if !ok {
				continue
			}
			ref := agentRef(w.org, w.agent.ID)
			out[agentKey{id, row.AgentID}] = append(out[agentKey{id, row.AgentID}], gatewayplan.RegistryGrant{
				Credential: registryconn.CredentialName(ref.Org, ref.Name, row.ID.String()),
				Conn: gateway.RegistryConnection{
					ID: row.ID.String(), Host: row.Host, Port: int(row.Port), PathPrefixes: row.PathPrefixes, Formats: row.Formats,
					DownloadHosts: row.DownloadHosts, GoHosts: row.GoHosts, Placeholders: row.Placeholders,
				},
				OrgID: id.String(), ID: registryconn.ID(row.ID), Hash: row.LoginHash, Scheme: row.LoginScheme, User: row.LoginUser,
			})
		}
	}
	return out, errors.Join(errs...)
}
