// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"fmt"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

// environmentRoutes returns the gateway routes of the active host patterns in the agent's environment spec
// (ADR 0129 decision 8): operator patterns and approved requests. The gateway applies them live from the
// State stream, so a granted host works without a sandbox restart. A fault in the rows or the routes gives
// the agent no pattern route at all: it closes the patterns and opens nothing (ADR 0120 2.2). The agent's
// other routes are not affected.
func (r *Reconciler) environmentRoutes(ctx context.Context, w *work) ([]route.Route, error) {
	rows, err := r.q.ListActiveAgentEnvironmentEntries(ctx, store.ListActiveAgentEnvironmentEntriesParams{
		OrgID: w.org.ID, AgentID: w.agent.ID,
	})
	if err != nil {
		return nil, fmt.Errorf("read the agent environment: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	spec, err := agentenv.SpecOf(agentenv.Level(w.agent.EnvironmentLevel), r.environmentCeiling(), rows)
	if err != nil {
		return nil, err
	}
	if len(spec.Dropped) > 0 {
		// A host that the platform ceiling denies now gets no route, and an operator can see why.
		r.m.PassErrors.WithLabelValues(errKindAgentPrepare).Inc()
		r.log.Warn("agent environment hosts denied by the platform ceiling get no route", "org", w.org.Slug, "agent", agentRef(w.org, w.agent.ID).Name, "hosts", spec.Dropped)
	}
	if len(spec.Patterns) == 0 {
		return nil, nil
	}
	return agentenv.Routes(agentRef(w.org, w.agent.ID), spec.Patterns, r.environmentCeiling().Blocked)
}

func (r *Reconciler) environmentCeiling() agentenv.Ceiling {
	if r.cfg.EnvironmentCeiling == nil {
		return agentenv.Ceiling{}
	}
	return r.cfg.EnvironmentCeiling()
}

// withEnvironmentRoutes adds the agent's pattern routes to its egress routes. A fault is logged and counted
// and leaves the egress routes as they are.
func (r *Reconciler) withEnvironmentRoutes(ctx context.Context, w *work, egress []route.Route) []route.Route {
	env, err := r.environmentRoutes(ctx, w)
	if err != nil {
		r.m.PassErrors.WithLabelValues(errKindAgentPrepare).Inc()
		r.log.Error("the agent has no environment routes; they fail closed", "org", w.org.Slug, "agent", agentRef(w.org, w.agent.ID).Name, "err", err)
		return egress
	}
	if len(env) == 0 {
		return egress
	}
	out := append(append([]route.Route(nil), egress...), env...)
	// One compile of the union, so a name clash or a credential rule that the two sets break between them
	// cannot reach the gateway, where egress.Merge would refuse every org route.
	if _, err := route.Compile(out); err != nil {
		r.m.PassErrors.WithLabelValues(errKindAgentPrepare).Inc()
		r.log.Error("the agent's environment routes do not fit its other routes; they fail closed", "org", w.org.Slug, "agent", agentRef(w.org, w.agent.ID).Name, "err", err)
		return egress
	}
	w.environmentRoutes = true
	return out
}
