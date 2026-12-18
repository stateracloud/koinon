// SPDX-License-Identifier: Apache-2.0

package gateway

import "github.com/stateracloud/koinon/internal/gateway/route"

// SealedRef names one sealed envelope that the State refers to (route.SealedRef).
type SealedRef = route.SealedRef

// KindForge is the kind of a sealed forge credential. The kind decides which half of a gateway copy may fetch
// the envelope: the forge credentials of the egress routes ride on the MCP half (a copy acks them with it, and
// only a copy that loads the gateway keys for the MCP path can open them).
const KindForge = route.KindForge

// KindRegistry is the kind of the sealed login of a registry connection (ADR 0139 decision 9, #2005). It rides on
// the MCP half too, with the egress routes. The opener of the egress routes refuses it: no request uses it yet.
const KindRegistry = route.KindRegistry

// MaxFetchRefs is the most credentials one FetchCredentials call names.
const MaxFetchRefs = 64

// RegistryConnection is one grant of a registry connection to one agent in the State (ADR 0139 decision 9, #2005):
// the registry and the name of its login in EgressState.EgressCredentials (kind KindRegistry). It holds no value.
// Nothing uses it for a request yet.
type RegistryConnection struct {
	// ID is the UUID of the connection.
	ID string
	// Org is the org slug, OrgID its UUID and Agent the agent's name at the gateway.
	Org, OrgID, Agent string
	// Host and Port are where the registry is.
	Host string
	Port int
	// PathPrefixes, Formats, DownloadHosts, GoHosts and Placeholders are as the admin entered them.
	PathPrefixes, Formats, DownloadHosts, GoHosts, Placeholders []string
	// Credential is the name of the login in EgressState.EgressCredentials.
	Credential string
}
