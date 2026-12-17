// SPDX-License-Identifier: Apache-2.0

package gatewayplan_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
)

var _ = Describe("Substrate actors (issue #1386)", func() {
	withActor := func(a gatewayplan.Agent, uid string) gatewayplan.Agent {
		a.Actor = &gatewayplan.Actor{Atespace: "ws-acme", Name: "ka-" + a.Ref.Name + "-0a1b2c3d", UID: uid}
		return a
	}

	It("puts the actor of each active agent in the state, with its org and agent", func() {
		in := gatewayplan.Input{Now: t0, Orgs: []gatewayplan.Org{acme}, Agents: []gatewayplan.Agent{
			withActor(agent(acme, 1, "a1"), "uid-1"), agent(acme, 2, "a2"),
		}}
		pl := settle(newPlanner(0).Begin(in), nil, nil, &fakeLookups{})
		Expect(pl.State.EgressActors).To(Equal([]gateway.EgressActor{{
			Atespace: "ws-acme", Name: "ka-a1-0a1b2c3d", UID: "uid-1", Org: "acme", Agent: "a1",
			OrgID: execution.UUIDString(acme.ID.Bytes),
		}}))
	})

	It("names the org of each key and actor by its UUID (ADR 0073 amendment 2026-12-14)", func() {
		a := withActor(agent(acme, 1, "a1"), "uid-1")
		a.RunKeys = []gateway.Key{{ID: "run-key-1", Agent: a.Ref, Hash: "sha256:00", Run: "run-1"}}
		g := withActor(agent(globex, 2, "g1"), "uid-2")
		in := gatewayplan.Input{Now: t0, Orgs: []gatewayplan.Org{acme, globex}, Agents: []gatewayplan.Agent{a, g}}
		pl := settle(newPlanner(0).Begin(in), nil, nil, &fakeLookups{})
		want := map[string]string{"acme": execution.UUIDString(acme.ID.Bytes), "globex": execution.UUIDString(globex.ID.Bytes)}
		Expect(pl.State.Keys).NotTo(BeEmpty())
		for _, k := range append(append([]gateway.Key{}, pl.State.Keys...), pl.State.RunKeys...) {
			Expect(k.OrgID).To(Equal(want[k.Agent.Org]), "key %s", k.ID)
		}
		Expect(pl.State.RunKeys).To(HaveLen(1))
		Expect(pl.State.EgressActors).To(HaveLen(2))
		for _, x := range pl.State.EgressActors {
			Expect(x.OrgID).To(Equal(want[x.Org]))
		}
	})

	It("leaves out the actor of an agent that is not active", func() {
		a := withActor(agent(acme, 1, "a1"), "uid-1")
		a.Active = false
		in := gatewayplan.Input{Now: t0, Orgs: []gatewayplan.Org{acme}, Agents: []gatewayplan.Agent{a}}
		pl := settle(newPlanner(0).Begin(in), nil, nil, &fakeLookups{})
		Expect(pl.State.EgressActors).To(BeEmpty())
	})
})
