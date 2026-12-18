// SPDX-License-Identifier: Apache-2.0

package egressclass_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentconfig"
	"github.com/stateracloud/koinon/internal/codehost/providers"
	"github.com/stateracloud/koinon/internal/egressclass"
	"github.com/stateracloud/koinon/templates"
)

var _ = Describe("the sources of an agent", func() {
	isCodeHost := func(c string) bool { _, ok := providers.Default().Get(c); return ok }

	It("has none for a version with no grant, no link and no direct message trigger", func() {
		cfg := agentconfig.Config{Triggers: []templates.Trigger{{ID: "daily", Type: templates.TriggerSchedule}}}
		Expect(egressclass.SourcesOf(cfg, isCodeHost, egressclass.Links{})).To(BeEmpty())
	})

	It("names each source of decision 6 once", func() {
		cfg := agentconfig.Config{
			Grants:   []templates.Grant{{Connector: "github"}, {Connector: "gitea"}, {Connector: "chat-tool"}},
			Bindings: []agentconfig.Binding{{Connector: "github", ConnectionID: "c1"}, {Connector: "tickets"}},
			Triggers: []templates.Trigger{{ID: "dm", Type: templates.TriggerDirectMessage}},
		}
		got := egressclass.SourcesOf(cfg, isCodeHost, egressclass.Links{
			MCPServers: []string{"search", "crm"}, RemoteAgents: []string{"partner"},
			RegistryConnections: []string{"artifactory"}, SharedMemories: []string{"team-notes"},
		})
		Expect(got).To(Equal([]egressclass.Source{
			{Kind: egressclass.SourceCodeHost, Name: "gitea"},
			{Kind: egressclass.SourceCodeHost, Name: "github"},
			{Kind: egressclass.SourceConnector, Name: "chat-tool"},
			{Kind: egressclass.SourceConnector, Name: "tickets"},
			{Kind: egressclass.SourceMCPServer, Name: "crm"},
			{Kind: egressclass.SourceMCPServer, Name: "search"},
			{Kind: egressclass.SourceRegistryConnection, Name: "artifactory"},
			{Kind: egressclass.SourceRemoteAgent, Name: "partner"},
			{Kind: egressclass.SourceSharedMemory, Name: "team-notes"},
			{Kind: egressclass.SourceUnidentifiedSender, Name: "direct_message"},
		}))
	})

	It("gives the same facts to the API and the reconciler, and unknown sources when a fact is missing", func() {
		cfg := agentconfig.Config{Triggers: []templates.Trigger{{ID: "dm", Type: templates.TriggerDirectMessage}}}
		links := []egressclass.Link{{Kind: "mcp_server", Name: "crm"}, {Kind: "remote_agent", Name: "helper"}}
		sources, known := egressclass.SourceFacts(cfg, true, links)
		Expect(known).To(BeTrue())
		Expect(sources).To(ConsistOf(
			egressclass.Source{Kind: egressclass.SourceUnidentifiedSender, Name: "direct_message"},
			egressclass.Source{Kind: egressclass.SourceMCPServer, Name: "crm"},
			egressclass.Source{Kind: egressclass.SourceRemoteAgent, Name: "helper"},
		))
		_, known = egressclass.SourceFacts(agentconfig.Config{}, false, nil)
		Expect(known).To(BeFalse(), "a config that cannot be read")
		_, known = egressclass.SourceFacts(agentconfig.Config{}, true, []egressclass.Link{{Kind: "a_new_kind", Name: "x"}})
		Expect(known).To(BeFalse(), "a link of a kind that this package does not know")
		Expect(egressclass.Of(egressclass.Facts{SourcesKnown: false, Home: egressclass.HomeClean}).Class).To(Equal(egressclass.Listed))
	})

	It("counts a code-host grant as a connector when Koinon cannot tell the type", func() {
		cfg := agentconfig.Config{Grants: []templates.Grant{{Connector: "github"}}}
		Expect(egressclass.SourcesOf(cfg, nil, egressclass.Links{})).To(ConsistOf(egressclass.Source{Kind: egressclass.SourceConnector, Name: "github"}))
	})
})
