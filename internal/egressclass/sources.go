// SPDX-License-Identifier: Apache-2.0

package egressclass

import (
	"slices"

	"github.com/stateracloud/koinon/internal/agentconfig"
	"github.com/stateracloud/koinon/internal/codehost/providers"
	"github.com/stateracloud/koinon/templates"
)

// Links are the sources of private data that are stored apart from the agent version: an admin edits
// them on the agent directly. Each slice holds names for a person.
type Links struct {
	// MCPServers are the org MCP servers that the agent can call (agent_mcp_servers).
	MCPServers []string
	// RemoteAgents are the remote agents that the agent can call (agent_remote_agents).
	RemoteAgents []string
	// RegistryConnections are the registry connections of the agent (ADR 0139 decision 9). Issue #2005
	// adds them; empty until then.
	RegistryConnections []string
	// SharedMemories are the memories that the agent shares with others (ADR 0033). Koinon has none yet.
	SharedMemories []string
}

// Add adds a link of the kind that ListAgentEgressLinks and ListEgressLinkedAgents give. It reports false
// for a kind it does not know: the caller then takes the sources as unknown.
func (l *Links) Add(kind, name string) bool {
	switch SourceKind(kind) {
	case SourceMCPServer:
		l.MCPServers = append(l.MCPServers, name)
	case SourceRemoteAgent:
		l.RemoteAgents = append(l.RemoteAgents, name)
	case SourceRegistryConnection:
		l.RegistryConnections = append(l.RegistryConnections, name)
	case SourceSharedMemory:
		l.SharedMemories = append(l.SharedMemories, name)
	default:
		return false
	}
	return true
}

// Link is one row of ListAgentEgressLinks or ListEgressLinkedAgents: a source that an admin links to the agent.
type Link struct {
	Kind, Name string
}

// SourceFacts gives the sources of private data of an agent and whether Koinon knows all of them. The API
// (Facts.Sources and Facts.SourcesKnown) and the reconciler (the home mark) both call it, so they count the same
// sources. cfgKnown is false when the config of the active version cannot be read; a link of a kind that this
// package does not know also makes the sources unknown. Unknown sources give listed.
func SourceFacts(cfg agentconfig.Config, cfgKnown bool, links []Link) (sources []Source, known bool) {
	known = cfgKnown
	var l Links
	for _, k := range links {
		if !l.Add(k.Kind, k.Name) {
			known = false
		}
	}
	return SourcesOf(cfg, IsCodeHost, l), known
}

// IsCodeHost reports whether a connector type is a code host of the shipped providers. The service and the
// reconciler both pass it to SourcesOf, so they count the same sources.
func IsCodeHost(connector string) bool {
	_, ok := providers.Default().Get(connector)
	return ok
}

// SourcesOf gives the sources of private data of an agent from the config of its active version and its
// links. isCodeHost reports whether a connector type is a code host (providers.Default().Get). The result
// is sorted and has no duplicates.
func SourcesOf(cfg agentconfig.Config, isCodeHost func(connector string) bool, l Links) []Source {
	var out []Source
	connector := func(c string) {
		if c == "" {
			return
		}
		kind := SourceConnector
		if isCodeHost != nil && isCodeHost(c) {
			kind = SourceCodeHost
		}
		out = append(out, Source{Kind: kind, Name: c})
	}
	// A binding with no grant still ties the agent to a connection: it counts too.
	for _, g := range cfg.Grants {
		connector(g.Connector)
	}
	for _, b := range cfg.Bindings {
		connector(b.Connector)
	}
	for _, t := range cfg.Triggers {
		if t.Type == templates.TriggerDirectMessage {
			out = append(out, Source{Kind: SourceUnidentifiedSender, Name: string(t.Type)})
		}
	}
	add := func(kind SourceKind, names []string) {
		for _, n := range names {
			out = append(out, Source{Kind: kind, Name: n})
		}
	}
	add(SourceMCPServer, l.MCPServers)
	add(SourceRemoteAgent, l.RemoteAgents)
	add(SourceRegistryConnection, l.RegistryConnections)
	add(SourceSharedMemory, l.SharedMemories)
	slices.SortFunc(out, func(a, b Source) int {
		if a.Kind != b.Kind {
			if a.Kind < b.Kind {
				return -1
			}
			return 1
		}
		switch {
		case a.Name < b.Name:
			return -1
		case a.Name > b.Name:
			return 1
		}
		return 0
	})
	return slices.Compact(out)
}
