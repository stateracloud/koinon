// SPDX-License-Identifier: Apache-2.0

package codehost

import (
	"strings"

	"github.com/stateracloud/koinon/connectors"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

// What a connection's host adds to the git setup of a sandbox (ADR 0062). The harness images
// carry git's configuration for the default host (harnesses/common/etc/koinon/git/config) and
// include SandboxGitConfig, which koinon-agentd writes before every harness start.
const (
	// SandboxGitConfig is the git configuration rendered from the connection's host.
	SandboxGitConfig = "/sandbox/.koinon/git/config"
	// SandboxGitCA is the CA file git trusts for the connection's host: the sandbox's system
	// roots plus the connection's CA bundle.
	SandboxGitCA = "/sandbox/.koinon/git/ca.pem"
	// CredentialHelper is git's credential helper in the harness images. It takes --host.
	//nolint:gosec // a path, not a credential
	CredentialHelper = "/usr/local/bin/koinon-git-credential"
)

// GitConfig renders the sandbox's git configuration for a connection at loc: the credential
// helper scoped to the connection's host and, with a CA bundle, http.sslCAInfo for it. For the
// default host the image's own configuration already holds the credential section, so only the
// CA is added; for the default host without a CA the file only says so. It holds nothing secret
// (the helper prints a placeholder, a CA bundle is public).
func GitConfig(loc connectors.Location, hasCA bool) []byte {
	var b strings.Builder
	b.WriteString("# SPDX-License-Identifier: Apache-2.0\n#\n")
	b.WriteString("# Rendered by koinon-agentd from the connection's host before every run; changes are lost.\n")
	b.WriteString("# Nothing secret: credentials come from koinon-git-credential, and a CA bundle is public.\n")
	url := "https://" + loc.Web.Authority()
	if !loc.Default {
		b.WriteString("[credential \"" + url + "\"]\n")
		b.WriteString("\t# The empty value drops any helper configured before this one.\n")
		b.WriteString("\thelper =\n")
		b.WriteString("\thelper = " + CredentialHelper + " --host " + loc.Web.Authority() + "\n")
		b.WriteString("\tuseHttpPath = false\n")
	}
	if hasCA {
		b.WriteString("[http \"" + url + "/\"]\n")
		b.WriteString("\tsslCAInfo = " + SandboxGitCA + "\n")
	}
	return []byte(b.String())
}

// The egress prefix of the Koinon gateway (ADR 0097, #1086 part C2). When the gateway serves the
// forge routes, git in the sandbox reaches the code host through <gateway>/egress/<host>/ and sends
// the public placeholder in the actor token header. The egress layer outside the guest replaces it with
// the actor's token (Agent Substrate, ADR 0120 amendment of 2026-11-26), so no token is in the guest.
const (
	// ActorTokenHeader is the header that carries the actor token (route.TokenHeader).
	//nolint:gosec // a header name, not a credential
	ActorTokenHeader = "Koinon-Actor-Token"
)

// GitScriptMarker is in the first line of every script that writes git configuration into a
// sandbox, for logs and for tests that fake the sandbox.
const GitScriptMarker = "koinon-gitconfig"

// EgressPrefix returns the gateway URL that git uses for the code host at loc: base is the gateway's
// egress listener (http://host:port, no trailing slash).
func EgressPrefix(base string, loc connectors.Location) string {
	return strings.TrimRight(base, "/") + "/egress/" + loc.Web.Authority() + "/"
}

// EgressPlaceholderGitConfig renders what SandboxGitConfig adds when git goes through the gateway and
// the actor identity is added outside the guest (Agent Substrate, issue #1386, ADR 0120 amendment of
// 2026-11-26): git sends the public actortoken.Placeholder in the actor token header to the
// gateway's egress prefix, and atenet-egress replaces it with the actor's token on its way out of the guest. No token is in the guest. It holds
// nothing secret.
func EgressPlaceholderGitConfig(base string, loc connectors.Location) []byte {
	var b strings.Builder
	b.WriteString("# Git reaches the code host through the Koinon gateway, which attaches the credential.\n")
	b.WriteString("# The egress layer outside the guest replaces the placeholder with the actor's token.\n")
	writeEgressRewrite(&b, base, loc)
	b.WriteString("[http \"" + strings.TrimRight(base, "/") + "/egress/\"]\n")
	b.WriteString("\textraHeader = " + ActorTokenHeader + ": " + actortoken.Placeholder + "\n")
	return []byte(b.String())
}

// writeEgressRewrite writes the URL rewrite of the code host at loc to the gateway prefix and the
// empty credential helper for the gateway, so no helper is asked for a credential that only the
// gateway holds.
func writeEgressRewrite(b *strings.Builder, base string, loc connectors.Location) {
	b.WriteString("[url \"" + EgressPrefix(base, loc) + "\"]\n")
	b.WriteString("\tinsteadOf = https://" + loc.Web.Authority() + "/\n")
	b.WriteString("[credential \"" + strings.TrimRight(base, "/") + "/egress/\"]\n")
	b.WriteString("\thelper =\n")
}

// NPMRegistryHost is the registry that plugin installs read from, and the host of the gateway's registry route.
// The gate accepts the scoped package names of this host only (route.NPMRegistryHost).
const NPMRegistryHost = route.NPMRegistryHost

// SandboxNPMConfig is npm's user configuration in the sandbox's home (HOME=/sandbox, the default userconfig).
const SandboxNPMConfig = "/sandbox/.npmrc"

// NPMScriptMarker is in the first line of the script that writes SandboxNPMConfig, and NPMConfigMarker is the
// first line of the file it writes. A file without the marker is the agent's own and is never replaced.
const (
	NPMScriptMarker = "koinon-npmrc"
	NPMConfigMarker = "# " + NPMScriptMarker + ": written by koinon-agentd, replaced at every run"
)

// EgressNPMConfig renders npm's configuration for a registry through the gateway (issue #1086, ADR 0120
// section 2): npm sends its registry requests to <base>/egress/<host>/, and sends the public actor token
// placeholder as its bearer token. atenet-egress, outside the guest, replaces the whole Authorization header
// with "Bearer <actor JWT>" on the egress listener's rule, as it does for git's actor token header, and
// the gateway attaches whatever credential the route has. The file holds nothing secret. base is the gateway's
// egress listener (http://host:port, no trailing slash) and host the registry's (registry.npmjs.org).
func EgressNPMConfig(base, host string) []byte {
	base = strings.TrimRight(base, "/")
	prefix := base + "/egress/" + host + "/"
	var b strings.Builder
	b.WriteString(NPMConfigMarker + "\n")
	b.WriteString("registry=" + prefix + "\n")
	// The key is the registry URL without its scheme: npm's "nerf dart" of the registry above.
	b.WriteString("//" + strings.TrimPrefix(strings.TrimPrefix(prefix, "http://"), "https://") + ":_authToken=" + actortoken.Placeholder + "\n")
	return []byte(b.String())
}
