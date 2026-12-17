// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"

	"github.com/stateracloud/koinon/internal/agentconfig"
	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/codehost/providers"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/egressclass"
)

// The class of an agent (ADR 0139 decision 6, issue #2004): the RPCs that show it and the choice of an org admin
// to make an agent stricter. No route and no policy uses the class yet.

// GetAgentEgressClass implements AgentService.
func (s *Server) GetAgentEgressClass(ctx context.Context, req *agentv1alpha1.GetAgentEgressClassRequest) (*agentv1alpha1.GetAgentEgressClassResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	a, err := s.q.GetAgent(ctx, store.GetAgentParams{OrgID: c.org, ID: id})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	view, err := s.egressClassView(ctx, s.q, a)
	if err != nil {
		return nil, s.dbError(err, "agent class")
	}
	return &agentv1alpha1.GetAgentEgressClassResponse{EgressClass: view}, nil
}

// SetAgentEgressClassStrict implements AgentService.
func (s *Server) SetAgentEgressClassStrict(ctx context.Context, req *agentv1alpha1.SetAgentEgressClassStrictRequest) (*agentv1alpha1.SetAgentEgressClassStrictResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	a, err := s.environmentAgent(ctx, c.org, id)
	if err != nil {
		return nil, err
	}
	var na store.Agent
	err = s.inAuditTx(ctx, func(q *store.Queries, b audit.Batch) error {
		na, err = q.SetAgentEgressClassStrict(ctx, store.SetAgentEgressClassStrictParams{OrgID: c.org, ID: id, Strict: req.GetStrict()})
		if err != nil {
			return err
		}
		if na.EgressClassStrict == a.EgressClassStrict {
			return nil
		}
		b.Org(audit.Event{
			Org: c.org, Actor: c.auditActor(), Action: "agent.egress_class.strict", TargetKind: "agent", TargetID: id.String(),
			Before: map[string]any{"strict": a.EgressClassStrict},
			After:  map[string]any{"strict": na.EgressClassStrict},
		})
		return nil
	})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	view, err := s.egressClassView(ctx, s.q, na)
	if err != nil {
		return nil, s.dbError(err, "agent class")
	}
	return &agentv1alpha1.SetAgentEgressClassStrictResponse{EgressClass: view}, nil
}

// egressClassView builds the view of the agent page: the class, its reasons and the known-host list in effect.
func (s *Server) egressClassView(ctx context.Context, q *store.Queries, a store.Agent) (*agentv1alpha1.AgentEgressClass, error) {
	facts, err := s.egressClassFacts(ctx, q, a)
	if err != nil {
		return nil, err
	}
	r := egressclass.Of(facts)
	out := &agentv1alpha1.AgentEgressClass{
		Class: string(r.Class), AdminOpened: r.AdminOpened, Strict: a.EgressClassStrict, UnrestrictedEnabled: facts.UnrestrictedEnabled,
	}
	for _, reason := range r.Reasons {
		out.Reasons = append(out.Reasons, &agentv1alpha1.EgressClassReason{
			Code: string(reason.Code), SourceKind: string(reason.Source.Kind), SourceName: reason.Source.Name,
		})
	}
	hosts := s.knownHosts
	if hosts == nil {
		hosts = egressclass.DefaultKnownHosts()
	}
	for _, h := range hosts {
		out.KnownHosts = append(out.KnownHosts, &agentv1alpha1.KnownHost{Host: h.Host, Kind: string(h.Kind), Source: h.Source})
	}
	return out, nil
}

// egressClassFacts reads the facts of the class of an agent from the store. A fact that Koinon cannot read from
// a row (a config that does not parse) is missing, which gives listed; a failed database read is an error.
func (s *Server) egressClassFacts(ctx context.Context, q *store.Queries, a store.Agent) (egressclass.Facts, error) {
	f := egressclass.Facts{
		SourcesKnown: true, Strict: a.EgressClassStrict, Level: agentenv.Level(a.EnvironmentLevel),
		UnrestrictedEnabled: s.environmentCeiling().UnrestrictedEnabled,
	}
	var cfg agentconfig.Config
	if a.ActiveVersionID.Valid {
		v, err := q.GetAgentVersion(ctx, store.GetAgentVersionParams{OrgID: a.OrgID, ID: a.ActiveVersionID})
		if err != nil {
			return f, err
		}
		if cfg, err = agentconfig.Parse(v.Config); err != nil {
			f.SourcesKnown = false
		}
	}
	rows, err := q.ListAgentEgressLinks(ctx, store.ListAgentEgressLinksParams{OrgID: a.OrgID, AgentID: a.ID})
	if err != nil {
		return f, err
	}
	var links egressclass.Links
	for _, r := range rows {
		switch egressclass.SourceKind(r.Kind) {
		case egressclass.SourceMCPServer:
			links.MCPServers = append(links.MCPServers, r.Name)
		case egressclass.SourceRemoteAgent:
			links.RemoteAgents = append(links.RemoteAgents, r.Name)
		default:
			f.SourcesKnown = false
		}
	}
	f.Sources = egressclass.SourcesOf(cfg, isCodeHost, links)
	sb, err := q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: a.OrgID, AgentID: a.ID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// The reconciler makes the row before the first sandbox and never deletes it: no row, no home ever.
		f.Home = egressclass.HomeClean
	case err != nil:
		return f, err
	default:
		f.Home = egressclass.HomeOfRow(sb)
	}
	return f, nil
}

// isCodeHost reports whether a connector type is a code host.
func isCodeHost(connector string) bool {
	_, ok := providers.Default().Get(connector)
	return ok
}
