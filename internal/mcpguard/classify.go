// SPDX-License-Identifier: Apache-2.0

package mcpguard

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/orgsettings"
	"github.com/stateracloud/koinon/internal/sinkclass"
)

// The one place the guard reads old issue 350's surface: the org's leak-guard settings, the code-host scope
// (per code-host connection) and sinkclass.Classify. Everything else in the package sees a class and a threshold only, so a
// change to how the scope is keyed (org-wide or per connection) is an edit here.

// orgPolicy is what the guard needs of an org's settings, and of the calling agent's active version,
// for one call.
type orgPolicy struct {
	settings orgsettings.LeakGuard
	// agentHosts are the fetch hosts the agent's active version declares (#1894); empty when the org
	// forbids them, when the agent has no active version, or when the policy was loaded without an agent.
	agentHosts orgsettings.FetchHostList
}

// loadPolicy reads the org's leak-guard settings and, when agent is not nil, the fetch hosts that the
// agent's active version declares. Only the active version counts: a proposed version's hosts take
// effect when an admin or owner activates it (ADR 0020). A policy loaded without an agent has the
// org's list as its trusted set, which holds more calls for a person, never fewer.
func loadPolicy(ctx context.Context, q *store.Queries, org store.Org, agent *store.Agent) (orgPolicy, error) {
	lg, err := orgsettings.LeakGuardOf(ctx, q, org.ID)
	if err != nil {
		return orgPolicy{}, err
	}
	p := orgPolicy{settings: lg}
	if agent == nil || !agent.ActiveVersionID.Valid || lg.ForbidAgentFetchHosts {
		return p, nil
	}
	raw, err := q.GetAgentVersionFetchHosts(ctx, store.GetAgentVersionFetchHostsParams{OrgID: org.ID, ID: agent.ActiveVersionID})
	if err != nil {
		return orgPolicy{}, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p.agentHosts); err != nil {
			return orgPolicy{}, fmt.Errorf("mcpguard: the fetch hosts of agent version %s: %w", agent.ActiveVersionID.String(), err)
		}
	}
	return p, nil
}

// hosts is the org's fetch-trusted hosts: a fetched URL to one of them carries data only after its host.
// The hosts an agent declares are not here: a fetch to one of them stays external-low.
func (p orgPolicy) hosts() sinkclass.HostTrust { return p.settings }

// trusted is the trusted set of ADR 0091 amendment 2026-12-13: the hosts a both-legs session may
// reach through external-low without an approval. It is the org's fetch-trusted list and the fetch
// hosts the agent's active version declares (amendment 2026-12-14, #1894).
func (p orgPolicy) trusted() sinkclass.HostTrust {
	return trustedSet{org: p.settings, agent: p.agentHosts}
}

// trustedSet is the union of the org's fetch-trusted list and an agent's declared fetch hosts.
type trustedSet struct {
	org   orgsettings.LeakGuard
	agent orgsettings.FetchHostList
}

func (t trustedSet) TrustsHost(host string) bool {
	return t.org.TrustsHost(host) || t.agent.TrustsHost(host)
}

// destination returns what the both-legs bound reads of an external-low call: whether it goes to a
// search server, and whether an address argument is an http or https URL to a host outside the
// trusted set.
func (p orgPolicy) destination(srv store.McpServer, args Args) (search, untrustedHost bool) {
	trust := p.trusted()
	for _, v := range args.Address {
		if h, ok := sinkclass.FetchHost(v); ok && !trust.TrustsHost(h) {
			untrustedHost = true
		}
	}
	return srv.Kind == store.McpServerKindSearch, untrustedHost
}

// threshold is the org's match threshold (0: the default).
func (p orgPolicy) threshold() int { return p.settings.MatchThreshold }

// classify returns the sink class of one call to a tool of srv under declaration d, from the
// call's address arguments only (ADR 0091 decision 3). A code-host tool's repository is looked up
// in the list of the code-host connection srv is linked to; an unlinked server ("") makes it
// external-high.
func (p orgPolicy) classify(srv store.McpServer, d sinkclass.Declaration, address map[string]string, now time.Time) sinkclass.Class {
	return sinkclass.Classify(d, address, srv.CodeHostConnectionID.String(), p.settings.Scope(), p.settings, now)
}

// thresholdOf is an org's match threshold (0: the default), for agentd's feed.
func thresholdOf(ctx context.Context, q *store.Queries, org pgtype.UUID) (int, error) {
	lg, err := orgsettings.LeakGuardOf(ctx, q, org)
	if err != nil {
		return 0, err
	}
	return orgPolicy{settings: lg}.threshold(), nil
}
