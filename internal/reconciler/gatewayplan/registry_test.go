// SPDX-License-Identifier: Apache-2.0

package gatewayplan_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
)

var _ = Describe("Registry connections (ADR 0139 decision 9, #2005)", func() {
	var lk *fakeLookups
	BeforeEach(func() { lk = &fakeLookups{} })

	hash := "sha256:" + "bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22bb22"
	withGrant := func(a gatewayplan.Agent) gatewayplan.Agent {
		a.Registry = []gatewayplan.RegistryGrant{{
			Credential: "org/acme/agent/" + a.Ref.Name + "/registry/c1",
			Conn:       gateway.RegistryConnection{ID: "c1", Host: "artifactory.example.com", Port: 443, Formats: []string{"npm"}, Placeholders: []string{"NPM_TOKEN"}},
			OrgID:      "org-uuid", ID: "registry-c1", Hash: hash, Scheme: route.SchemeBearer,
		}}
		return a
	}
	in := func(agents ...gatewayplan.Agent) gatewayplan.Input {
		return gatewayplan.Input{Now: t0, Orgs: []gatewayplan.Org{acme}, Agents: agents}
	}

	It("names the login as a credential of kind registry, with the connection, and puts it on no route", func() {
		pl := settle(newPlanner(0).Begin(in(withGrant(agent(acme, 1, "a1")))), nil, nil, lk)
		Expect(pl.State.EgressCredentials).To(Equal([]route.Credential{{
			Name: "org/acme/agent/a1/registry/c1", Kind: route.KindRegistry, Org: "acme", Agent: "a1", Scheme: route.SchemeBearer,
			OrgID: "org-uuid", ID: "registry-c1", Hash: hash,
		}}))
		Expect(pl.State.EgressRegistryConnections).To(Equal([]gateway.RegistryConnection{{
			ID: "c1", Org: "acme", OrgID: "org-uuid", Agent: "a1", Host: "artifactory.example.com", Port: 443,
			Formats: []string{"npm"}, Placeholders: []string{"NPM_TOKEN"}, Credential: "org/acme/agent/a1/registry/c1",
		}}))
		for _, r := range pl.State.EgressRoutes {
			Expect(r.Credential).NotTo(Equal("org/acme/agent/a1/registry/c1"))
		}
	})

	It("leaves out the grants of an agent that is not active", func() {
		a := withGrant(agent(acme, 1, "a1"))
		a.Active = false
		pl := settle(newPlanner(0).Begin(in(a)), nil, nil, lk)
		Expect(pl.State.EgressCredentials).To(BeEmpty())
		Expect(pl.State.EgressRegistryConnections).To(BeEmpty())
	})
})
