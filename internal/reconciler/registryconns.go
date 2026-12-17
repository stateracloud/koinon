// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
	"github.com/stateracloud/koinon/internal/registryconn"
)

// registryGrants reads the registry connections that the agents of the pass have a grant of (ADR 0139 decision 9,
// #2005) and returns them by agent, with the sealed envelopes of their logins for the State. The login is the
// ciphertext that koinon-api stored: the reconciler copies it and never opens it (it holds no gateway key). An
// envelope that is not a v2 envelope is skipped with an error, so its connection is not in the State.
//
// Nothing uses a connection for a request yet: the State carries it, and the gateway fetches and checks the login,
// but no route names it (slice 5 of #1998).
func (r *Reconciler) registryGrants(ctx context.Context, items []*work) (map[agentKey][]gatewayplan.RegistryGrant, []staterev.Envelope, error) {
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
	var envs []staterev.Envelope
	seen := map[gateway.SealedRef]bool{}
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
			env, err := registryEnvelope(id, row)
			if err != nil {
				errs = append(errs, fmt.Errorf("org %s: registry connection %s: %w", org.Slug, row.ID.String(), err))
				continue
			}
			if !seen[env.Ref] {
				seen[env.Ref] = true
				envs = append(envs, env)
			}
			ref := agentRef(w.org, w.agent.ID)
			out[agentKey{id, row.AgentID}] = append(out[agentKey{id, row.AgentID}], gatewayplan.RegistryGrant{
				Credential: registryconn.CredentialName(ref.Org, ref.Name, row.ID.String()),
				Conn: gateway.RegistryConnection{
					ID: row.ID.String(), Host: row.Host, Port: int(row.Port), PathPrefixes: row.PathPrefixes, Formats: row.Formats,
					DownloadHosts: row.DownloadHosts, GoHosts: row.GoHosts, Placeholders: row.Placeholders,
				},
				OrgID: env.Ref.OrgID, ID: env.Ref.ID, Hash: env.Ref.Hash, Scheme: row.LoginScheme, User: row.LoginUser,
			})
		}
	}
	return out, envs, errors.Join(errs...)
}

// registryEnvelope is the State envelope of the stored login of one connection: the bytes as stored, named by the
// org, registryconn.ID and their hash, and sealed to the key that the envelope names.
func registryEnvelope(org pgtype.UUID, row store.ListGrantedRegistryConnectionsRow) (staterev.Envelope, error) {
	if row.LoginKeyID == "" {
		return staterev.Envelope{}, errors.New("the stored login names no gateway key")
	}
	e := staterev.Envelope{
		Ref:  gateway.SealedRef{OrgID: org.String(), ID: registryconn.ID(row.ID), Hash: forgecredfile.Hash(row.Login)},
		Kind: gateway.KindRegistry, RecipientKeyID: row.LoginKeyID, Bytes: row.Login,
	}
	return e, e.Validate()
}
