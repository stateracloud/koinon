// SPDX-License-Identifier: Apache-2.0

// Package egressclass is the class of an agent of ADR 0139 decision 6: listed or open. What an agent may
// reach follows from what it can read. An agent with a source of private data, now or in its present home,
// is listed: it reaches the known-host list (decision 7), the hosts of its grants and the hosts that a
// person approved. An agent with none is open: it reaches any public host.
//
// [Of] is a pure function of the facts: the sources of the agent, what its present home has held, and the
// choice of an admin. A fact that is missing gives listed. The platform computes the class and shows it;
// the agent cannot change it. No route and no policy uses the class yet (issue #2004): a later slice of
// #1998 does.
package egressclass

import (
	"github.com/stateracloud/koinon/internal/agentenv"
)

// Class is the class of an agent.
type Class string

// Classes.
const (
	// Listed: the agent has a source of private data, or Koinon cannot tell.
	Listed Class = "listed"
	// Open: the agent has no source of private data, or an admin opened it.
	Open Class = "open"
)

// SourceKind is a kind of source of private data (ADR 0139 decision 6). The set is fixed, so it is safe as
// a metric label (ADR 0023).
type SourceKind string

// Source kinds.
const (
	// SourceCodeHost: a grant to a code host (a connector type of the code-host registry).
	SourceCodeHost SourceKind = "code_host"
	// SourceRegistryConnection: a registry connection of the org (ADR 0139 decision 9, issue #2005).
	SourceRegistryConnection SourceKind = "registry_connection"
	// SourceMCPServer: an MCP server of the org that the agent can call. Each one counts, also one that the
	// org marked as without private data: Koinon does not check that mark (decision on issue #2004).
	SourceMCPServer SourceKind = "mcp_server"
	// SourceConnector: a grant to a connector that is not a code host.
	SourceConnector SourceKind = "connector"
	// SourceSharedMemory: a memory that the agent shares with others (ADR 0033).
	SourceSharedMemory SourceKind = "shared_memory"
	// SourceRemoteAgent: a remote agent that the agent can call.
	SourceRemoteAgent SourceKind = "remote_agent"
	// SourceListedAgent: a listed agent that the agent can call or that can send it work.
	SourceListedAgent SourceKind = "listed_agent"
	// SourceUnidentifiedSender: the agent accepts work from a sender that Koinon cannot identify (the
	// direct_message trigger, which the A2A edge also serves). Koinon cannot tell a person from a remote
	// agent there, so the agent is listed (decision on issue #2004). The reason can go when the edge can
	// tell them apart.
	SourceUnidentifiedSender SourceKind = "unidentified_sender"
)

// Source is one source of private data of an agent. Name says which one for a person (a connector type, a
// server name); it is never a metric label.
type Source struct {
	Kind SourceKind
	Name string
}

// HomeState is what the present home of the agent has held.
type HomeState string

// Home states.
const (
	// HomeUnknown: Koinon cannot tell (no mark, a mark of another home, a row from before the mark). Listed.
	HomeUnknown HomeState = "unknown"
	// HomeHeld: the home has held private data. Listed until the agent has a new, empty home.
	HomeHeld HomeState = "held"
	// HomeClean: the home started empty and has held no private data.
	HomeClean HomeState = "clean"
)

// Facts are the inputs of [Of]. The zero value is listed: each fact that is missing counts as private.
type Facts struct {
	// Sources are the sources of private data that the agent has now.
	Sources []Source
	// SourcesKnown is true when every read of the sources worked. False: Koinon cannot tell.
	SourcesKnown bool
	// Home is what the present home of the agent has held.
	Home HomeState
	// Strict is the choice of an org admin to make the agent listed.
	Strict bool
	// Level is the package access level of the agent (ADR 0113 decision 4).
	Level agentenv.Level
	// UnrestrictedEnabled says that the platform admin enabled the unrestricted level.
	UnrestrictedEnabled bool
}

// ReasonCode says why an agent has its class. The set is fixed.
type ReasonCode string

// Reason codes.
const (
	// ReasonSource: the agent has a source of private data (Reason.Source names it).
	ReasonSource ReasonCode = "source"
	// ReasonSourcesUnknown: a read of the sources failed, so Koinon cannot tell.
	ReasonSourcesUnknown ReasonCode = "sources_unknown"
	// ReasonHomeHeld: the present home of the agent has held private data.
	ReasonHomeHeld ReasonCode = "home_held"
	// ReasonHomeUnknown: Koinon cannot tell what the present home has held.
	ReasonHomeUnknown ReasonCode = "home_unknown"
	// ReasonAdminStricter: an org admin made the agent listed.
	ReasonAdminStricter ReasonCode = "admin_stricter"
	// ReasonAdminOpened: an org admin chose the unrestricted level, which the platform admin enabled, for an
	// agent with private data (ADR 0139 decision 6, ADR 0113 decision 6).
	ReasonAdminOpened ReasonCode = "admin_opened"
	// ReasonNoPrivateData: the agent has no source of private data and its home has held none.
	ReasonNoPrivateData ReasonCode = "no_private_data"
)

// Reason is one reason of a class.
type Reason struct {
	Code ReasonCode
	// Source is set for ReasonSource.
	Source Source
}

// Result is the class of an agent and why.
type Result struct {
	Class   Class
	Reasons []Reason
	// AdminOpened marks an agent that is open only because an admin chose it. It gets the badge of ADR 0113
	// decision 6; an agent that is open by its grants does not.
	AdminOpened bool
}

// Of gives the class of an agent from the facts. It is a pure function.
//
// The rules, in order: the choice of an admin to make the agent stricter gives listed. An agent with private
// data (a source, a home that held some, or a fact that is missing) is listed, unless an admin chose the
// unrestricted level and the platform admin enabled it. Else the agent is open. One more source never turns
// listed into open.
func Of(f Facts) Result {
	var private []Reason
	for _, s := range f.Sources {
		private = append(private, Reason{Code: ReasonSource, Source: s})
	}
	if !f.SourcesKnown {
		private = append(private, Reason{Code: ReasonSourcesUnknown})
	}
	switch f.Home {
	case HomeClean:
	case HomeHeld:
		private = append(private, Reason{Code: ReasonHomeHeld})
	default:
		private = append(private, Reason{Code: ReasonHomeUnknown})
	}
	switch {
	case f.Strict:
		return Result{Class: Listed, Reasons: append([]Reason{{Code: ReasonAdminStricter}}, private...)}
	case len(private) == 0:
		return Result{Class: Open, Reasons: []Reason{{Code: ReasonNoPrivateData}}}
	case f.Level == agentenv.LevelUnrestricted && f.UnrestrictedEnabled:
		return Result{Class: Open, Reasons: append([]Reason{{Code: ReasonAdminOpened}}, private...), AdminOpened: true}
	}
	return Result{Class: Listed, Reasons: private}
}
