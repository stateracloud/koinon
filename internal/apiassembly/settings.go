// SPDX-License-Identifier: Apache-2.0

package apiassembly

import (
	"context"
	"crypto/tls"
	"net/netip"
	"time"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/egressclass"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/sandboxres"
	"github.com/stateracloud/koinon/internal/services"
)

// Settings is what Assemble reads from the flags and nothing else. The flag set owns its parsing;
// each field here is a value already split and typed.
type Settings struct {
	// SandboxResources is the platform's sandbox sizing policy (ADR 0083); a per-agent override
	// must stay inside its bounds.
	SandboxResources sandboxres.Policy
	// EgressAllowedHosts are the internal hosts that providers and MCP servers may name.
	EgressAllowedHosts []string
	// Resolver looks names up for the egress policy. Empty is the system resolver; a test sets it so a spec does not
	// depend on real DNS.
	Resolver func(ctx context.Context, host string) ([]netip.Addr, error)
	// ClusterDomain is the cluster's DNS domain (the chart value clusterDomain). The connector URL check reads it
	// to know which full Service name a sandbox guest resolves (#1054). Empty means catalog.DefaultClusterDomain.
	ClusterDomain string
	// Namespace is the namespace of the secrets Koinon reads and writes.
	Namespace string
	// AgentEnvironment is the platform ceiling of the agent environment requests (ADR 0129 decision 5): the
	// install config of the chart, never a hard-coded list.
	AgentEnvironment agentenv.Ceiling
	// KnownHosts is the known-host list in effect (ADR 0139 decision 7): the list of Koinon with the hosts of the
	// platform admin. Nil: the list of Koinon.
	KnownHosts []egressclass.KnownHost
	// GatewayMCPURL is koinon-gateway's MCP endpoint as koinon-api reaches it, for approved MCP calls.
	GatewayMCPURL string
	// GatewayURL is koinon-gateway's model listener, for the provider echo check.
	GatewayURL string
	// MCPRecipient is the gateway public key a stored MCP credential is sealed to (ADR 0097 decision 12,
	// ADR 0132). koinon-api always sets it. Nil refuses every MCP credential (mcpservers.ErrNoGatewayKey): no
	// component reads one sealed any other way (slice 5).
	MCPRecipient mcpservers.RecipientSource
	// GatewayProbe tests a connection's code host through koinon-gateway, as agents reach it (issue #1787).
	// Nil: the connection test gives a warning that it could not test that path.
	GatewayProbe services.GatewayProber
	// GatewaySignIn is the sign-in listener of koinon-gateway (issue #1798): it redeems the code of an MCP sign-in
	// and registers a client by DCR (issue #1799). Nil: an MCP sign-in cannot start (mcpsignin.ErrNoGateway).
	GatewaySignIn mcpsignin.GatewayCalls
	// MCPSignIn turns MCP sign-in on (ADR 0096): the add of a server that asks each user to sign in with OAuth,
	// and the start and the callback of a sign-in (mcpsignin.FlowConfig.Enabled). It is the one switch of both.
	// Off by default: an operator turns it on (the chart value api.mcpSignIn.enabled; issue #1805).
	MCPSignIn bool
	// MCPSignInTLS is the TLS of the calls to authorization servers (mcpsignin.TLSConfig). Nil: the system roots.
	MCPSignInTLS *tls.Config
	// OutwardProbeLimit is the outward probes per minute that one org may cause: the add-time check of a remote MCP
	// server and DiscoverOAuthClient share it (internal/probelimit; issue #1857). 0: probelimit.DefaultLimit.
	OutwardProbeLimit int
	// GitHubAPIURL is the base URL of the GitHub API.
	GitHubAPIURL string
	// WatchPoll is the backstop poll interval of WatchRun.
	WatchPoll time.Duration
	// WatchHeartbeat is how often an idle WatchRun stream sends a heartbeat; 0 keeps the default.
	WatchHeartbeat time.Duration
	// WatchCancelGrace is how long WatchRun waits for late events of a canceled run; 0 keeps the
	// default, a negative value turns the grace off.
	WatchCancelGrace time.Duration
	// TrustedOrigins are extra origins that may make state-changing requests.
	TrustedOrigins []string
	// RestoreHold starts the install held (issue #462): nothing acts until the operator releases it.
	RestoreHold bool

	// GuardByteCap is the byte threshold per run of the MCP leak guard: over it the guard records one
	// event and refuses nothing (ADR 0091, amendment 2026-11-17).
	GuardByteCap int
	// The restore status reads these three: where the install is configured to be reached, and
	// whether the declarative removals a restore brought in are accepted (ADR 0110).
	PublicURL, OIDCIssuer, OIDCRedirectURL string
	AcceptImporterDeletions                bool
	// PassportIssuer is the issuer of the agent passports, an origin, or "" (ADR 0073 amendment 2026-12-14, D6).
	PassportIssuer string
}

// InputError is a Settings value that no start can use. Setting names it; a caller shows it
// to the operator as a configuration error, not as a failure of the platform.
type InputError struct {
	Setting string
	Err     error
}

// Error is the text of the wrapped error as it is, so the message an operator sees does not change.
func (e *InputError) Error() string { return e.Err.Error() }
func (e *InputError) Unwrap() error { return e.Err }

// Validate reports the first setting that no start can use, as an *InputError.
func (s Settings) Validate() error {
	if err := catalog.ValidateAllowedHosts(s.EgressAllowedHosts); err != nil {
		return &InputError{Setting: "egress allowed hosts", Err: err}
	}
	if err := catalog.ValidateClusterDomain(s.ClusterDomain); err != nil {
		return &InputError{Setting: "cluster domain", Err: err}
	}
	return nil
}
