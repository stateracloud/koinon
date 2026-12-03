// SPDX-License-Identifier: Apache-2.0

package gatewayplan_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
)

var _ = Describe("Forge credentials (#1086 part C, slice 1d of #1610)", func() {
	var lk *fakeLookups
	BeforeEach(func() { lk = &fakeLookups{} })

	hash := "sha256:" + "aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11"
	withForge := func(a gatewayplan.Agent) gatewayplan.Agent {
		a.Forge = &gatewayplan.ForgeCredential{
			Name: "org/acme/agent/" + a.Ref.Name + "/codehost", OrgID: "org-uuid", ID: "forge-" + a.Ref.Name, Hash: hash,
			Scheme: route.SchemeBasic, User: "x-access-token",
		}
		return a
	}
	in := func(now time.Time, agents ...gatewayplan.Agent) gatewayplan.Input {
		return gatewayplan.Input{Now: now, Orgs: []gatewayplan.Org{acme}, Agents: agents}
	}

	It("names the sealed envelope of each active agent in the state, and writes no file", func() {
		d := newPlanner(0).Begin(in(t0, withForge(agent(acme, 1, "a1"))))
		Expect(d.Files).To(BeEmpty())
		pl := settle(d, nil, nil, lk)
		Expect(pl.State.EgressCredentials).To(Equal([]route.Credential{{
			Name: "org/acme/agent/a1/codehost", Org: "acme", Agent: "a1", Scheme: route.SchemeBasic, User: "x-access-token",
			OrgID: "org-uuid", ID: "forge-a1", Hash: hash,
		}}))
	})

	It("leaves out the credential of an agent that is not active", func() {
		a := withForge(agent(acme, 1, "a1"))
		a.Active = false
		pl := settle(newPlanner(0).Begin(in(t0, a)), nil, nil, lk)
		Expect(pl.State.EgressCredentials).To(BeEmpty())
	})

	It("names the new envelope at once: the gateway fetches it, so no file has to settle", func() {
		p := newPlanner(time.Minute)
		pl := settle(p.Begin(in(t0, withForge(agent(acme, 1, "a1")))), nil, nil, lk)
		Expect(pl.State.EgressCredentials).To(HaveLen(1))
	})

	It("is no MCP key file: a forge credential has no file name", func() {
		Expect(gatewayplan.IsMCPFile("forgev2-anything")).To(BeFalse())
	})
})
