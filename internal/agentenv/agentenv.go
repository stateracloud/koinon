// SPDX-License-Identifier: Apache-2.0

// Package agentenv is the agent environment spec of ADR 0129: the host patterns, tools, environment
// variables and setup steps of one agent, the policy that decides a request for a change (auto, ask or
// deny), and the translation of the host patterns into gateway routes.
//
// The spec is server-side state. The agent home never holds policy, so no file the guest can write
// opens egress (ADR 0120 section 3). The decision is a pure function of the request, the agent's
// package access level (ADR 0113) and the platform ceiling, and runs in the Koinon API, never in the
// guest.
package agentenv

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/publicsuffix"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

// Kind is the kind of one spec entry or request. One request carries one kind.
type Kind string

// Kinds (ADR 0129 decision 4).
const (
	KindNetwork   Kind = "network"
	KindRegistry  Kind = "registry"
	KindTool      Kind = "tool"
	KindEnvVar    Kind = "env_var"
	KindSetupStep Kind = "setup_step"
)

// Kinds are all kinds in a fixed order.
func Kinds() []Kind { return []Kind{KindNetwork, KindRegistry, KindTool, KindEnvVar, KindSetupStep} }

// Level is the package access level of an agent (ADR 0113 decision 4). It is the ceiling of what the
// agent may request without a human.
type Level string

// Levels.
const (
	LevelOff          Level = "off"
	LevelDefault      Level = "default"
	LevelCustom       Level = "custom"
	LevelUnrestricted Level = "unrestricted"
)

// Valid reports whether l is a known level.
func (l Level) Valid() bool {
	return slices.Contains([]Level{LevelOff, LevelDefault, LevelCustom, LevelUnrestricted}, l)
}

// Outcome is what the policy decides.
type Outcome string

// Outcomes.
const (
	Auto Outcome = "auto"
	Ask  Outcome = "ask"
	Deny Outcome = "deny"
)

// Reason is why a request was decided as it was. The set is fixed, so it is safe in a tool result and as
// a metric label (ADR 0023).
type Reason string

// Reasons.
const (
	ReasonInLevel         Reason = "in_level"
	ReasonLevelOff        Reason = "level_off"
	ReasonBadRequest      Reason = "bad_request"
	ReasonUnknownPreset   Reason = "unknown_preset"
	ReasonOutsideCeiling  Reason = "outside_ceiling"
	ReasonWriteMethod     Reason = "write_method"
	ReasonAllHosts        Reason = "all_hosts"
	ReasonNotEnabled      Reason = "unrestricted_not_enabled"
	ReasonSecretLooking   Reason = "secret_in_value"
	ReasonPrivateHost     Reason = "private_host"
	ReasonBlocked         Reason = "platform_block_list"
	ReasonReservedEnvName Reason = "reserved_env_name"
	// ReasonNoEgressListener: the install has no egress listener, so no host can be opened for the agent.
	ReasonNoEgressListener Reason = "no_egress_listener"
	// ReasonPublicSuffix: a glob over a public suffix ("*.co.uk", "*.github.io") or over a cloud domain
	// whose names belong to many owners ("*.amazonaws.com"). It reaches hosts of many owners, like "*",
	// so a human always decides.
	ReasonPublicSuffix Reason = "public_suffix"
	// ReasonCoversBlocked: a glob or "*" that is wider than an entry of the platform block list. A human
	// decides; the gateway still refuses the blocked hosts with deny routes (ADR 0129 decision 3).
	ReasonCoversBlocked Reason = "covers_blocked_host"
)

// Presets is the default list of registries, by name (ADR 0113 decision 5): language registries, OS
// mirrors and tool download sites. A preset names exact hosts and suffix globs. It is narrow on purpose,
// with no wildcard over a cloud provider's domain.
var Presets = map[string][]string{
	"pypi":   {"pypi.org", "files.pythonhosted.org"},
	"npm":    {"registry.npmjs.org"},
	"crates": {"crates.io", "static.crates.io", "index.crates.io"},
	"go":     {"proxy.golang.org", "sum.golang.org"},
	"mise":   {"mise-versions.jdx.dev", "mise.jdx.dev"},
	"github": {"github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com"},
}

// PresetNames returns the preset names, sorted.
func PresetNames() []string {
	names := make([]string, 0, len(Presets))
	for n := range Presets {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Ceiling is what the platform admin allows (ADR 0113 decision 4 and 6).
type Ceiling struct {
	// Patterns are the host patterns an agent at the custom level may have without a human. The
	// default list always counts, so an empty ceiling still allows the presets.
	Patterns []string
	// UnrestrictedEnabled says whether the platform admin enabled the unrestricted level, and with it
	// the pattern "*" at all.
	UnrestrictedEnabled bool
	// Blocked are patterns that no request may reach (the platform block list, ADR 0113 decision 9).
	Blocked []string
	// NoEgressListener says that the install runs no gateway egress listener (the chart's
	// gateway.mcp.koinon.egress.enabled is false). An agent reaches no host then, so a network or registry
	// request cannot be applied. The zero value, a listener, is the chart default.
	NoEgressListener bool
}

// Request is one request for a change of the environment.
type Request struct {
	Kind Kind
	// Patterns are the host patterns of a network request.
	Patterns []string
	// Methods are extra methods of a network request. GET and HEAD are always included.
	Methods []string
	// Preset is the preset name of a registry request.
	Preset string
	// Name and Value carry a tool (name and version) or an environment variable.
	Name, Value string
	// Command is the command of a setup step.
	Command string
	// Purpose says why the agent asks. It is shown to the human on an ask.
	Purpose string
}

// Decision is the result of [Decide].
type Decision struct {
	Outcome Outcome
	Reason  Reason
	// Detail names the offending value for a human, never for a metric label. It never holds a value
	// that looked like a secret.
	Detail string
}

// stored is the ceiling for the rows that are already stored (a spec, an operator's list): the missing
// egress listener does not turn them into errors. The rows stay and have no effect.
func (c Ceiling) stored() Ceiling {
	c.NoEgressListener = false
	return c
}

// Decide is the policy of ADR 0129 decision 5. It is a pure function: the same request, level and ceiling
// give the same decision.
func Decide(req Request, level Level, c Ceiling) Decision {
	if !level.Valid() {
		return Decision{Deny, ReasonBadRequest, "unknown level"}
	}
	switch req.Kind {
	case KindNetwork, KindRegistry:
		// The agent's hosts are served by the gateway's egress listener only. Without it "applied" would open
		// nothing, so no request of these kinds is applied or parked. The off level keeps its own reason. This
		// check runs before the validation of the request: a malformed request or a private host gets this
		// reason, not bad_request or private_host.
		if c.NoEgressListener && level != LevelOff {
			return Decision{Deny, ReasonNoEgressListener, "this install has no egress listener (gateway.mcp.koinon.egress.enabled is false), so no host can be opened for an agent"}
		}
		if req.Kind == KindRegistry {
			return decideRegistry(req, level, c)
		}
		return decideNetwork(req, level, c)
	case KindTool:
		if level == LevelOff {
			return Decision{Deny, ReasonLevelOff, ""}
		}
		if err := validTool(req.Name, req.Value); err != nil {
			return Decision{Deny, ReasonBadRequest, err.Error()}
		}
		return Decision{Auto, ReasonInLevel, ""}
	case KindEnvVar:
		if level == LevelOff {
			return Decision{Deny, ReasonLevelOff, ""}
		}
		if err := ValidEnvName(req.Name); err != nil {
			return Decision{Deny, reasonOfEnv(err), req.Name}
		}
		if LooksSecret(req.Name, req.Value) {
			return Decision{Deny, ReasonSecretLooking, req.Name}
		}
		return Decision{Auto, ReasonInLevel, ""}
	case KindSetupStep:
		if level == LevelOff {
			return Decision{Deny, ReasonLevelOff, ""}
		}
		if strings.TrimSpace(req.Command) == "" || len(req.Command) > MaxCommand || strings.ContainsRune(req.Command, 0) {
			return Decision{Deny, ReasonBadRequest, "the command is empty, too long or has a NUL"}
		}
		if LooksSecret("", req.Command) {
			return Decision{Deny, ReasonSecretLooking, ""}
		}
		return Decision{Auto, ReasonInLevel, ""}
	}
	return Decision{Deny, ReasonBadRequest, "unknown kind"}
}

func decideRegistry(req Request, level Level, c Ceiling) Decision {
	hosts, ok := Presets[req.Preset]
	switch {
	case level == LevelOff:
		return Decision{Deny, ReasonLevelOff, ""}
	case !ok:
		return Decision{Deny, ReasonUnknownPreset, req.Preset}
	}
	for _, h := range hosts {
		if blockedBy(h, c.Blocked) {
			return Decision{Deny, ReasonBlocked, h}
		}
	}
	return Decision{Auto, ReasonInLevel, ""}
}

func decideNetwork(req Request, level Level, c Ceiling) Decision {
	if len(req.Patterns) == 0 || len(req.Patterns) > MaxPatterns {
		return Decision{Deny, ReasonBadRequest, "a network request has one to " + fmt.Sprint(MaxPatterns) + " patterns"}
	}
	if level == LevelOff {
		return Decision{Deny, ReasonLevelOff, ""}
	}
	// The platform admin enables Unrestricted (ADR 0113 decision 4): an agent row that says unrestricted
	// while the ceiling does not allow it counts as custom.
	if level == LevelUnrestricted && !c.UnrestrictedEnabled {
		level = LevelCustom
	}
	// Deny wins over ask: look at every pattern for a deny first, then for an ask.
	out := Decision{Auto, ReasonInLevel, ""}
	for _, p := range req.Patterns {
		if p != "*" && isPrivateName(strings.TrimPrefix(p, "*.")) {
			return Decision{Deny, ReasonPrivateHost, p}
		}
		if p != "*" && route.ValidHostPattern(p) != nil && !validExact(p) {
			return Decision{Deny, ReasonBadRequest, p}
		}
		if blockedBy(p, c.Blocked) {
			return Decision{Deny, ReasonBlocked, p}
		}
		if p == "*" && !c.UnrestrictedEnabled {
			return Decision{Deny, ReasonNotEnabled, p}
		}
	}
	for _, m := range req.Methods {
		if m != "GET" && m != "HEAD" {
			out = Decision{Ask, ReasonWriteMethod, m}
			break
		}
	}
	// Wide patterns always go to a human, at every level that may have patterns (decision 5): "*", a glob
	// over a public suffix, and a pattern wider than a block list entry. The gateway refuses the blocked
	// hosts of an approved wide pattern with deny routes (decision 3).
	for _, p := range req.Patterns {
		switch {
		case p == "*":
			return Decision{Ask, ReasonAllHosts, p}
		case PublicSuffixGlob(p):
			return Decision{Ask, ReasonPublicSuffix, p}
		case coversBlocked(p, c.Blocked):
			return Decision{Ask, ReasonCoversBlocked, p}
		}
	}
	for _, p := range req.Patterns {
		switch {
		case level == LevelUnrestricted:
		case level == LevelDefault && !inPresets(p):
			return Decision{Ask, ReasonOutsideCeiling, p}
		case level == LevelCustom && !inPresets(p) && !covered(p, c.Patterns):
			return Decision{Ask, ReasonOutsideCeiling, p}
		}
	}
	return out
}

func inPresets(p string) bool {
	for _, hosts := range Presets {
		if slices.Contains(hosts, p) {
			return true
		}
	}
	return false
}

// covered reports whether pattern p is inside one of the allowed patterns: the same pattern, an exact
// host or a narrower glob below an allowed glob. "*" in the allowed list covers every other pattern but
// is never taken from a ceiling (the caller drops it): "*" always asks.
func covered(p string, allowed []string) bool {
	for _, a := range allowed {
		switch {
		case a == p:
			return true
		case a == "*":
			return false
		case strings.HasPrefix(a, "*."):
			if strings.HasSuffix(strings.TrimPrefix(p, "*"), a[1:]) && p != "*" {
				return true
			}
		}
	}
	return false
}

func blockedBy(p string, blocked []string) bool {
	for _, b := range blocked {
		if b == p || covered(p, []string{b}) {
			return true
		}
	}
	return false
}

// coversBlocked reports whether the pattern p reaches a host that an entry of the block list names, while
// p itself is not inside that entry (blockedBy covers that case): "*" with any block list entry, or
// "*.example.com" with "bad.example.com" or "*.bad.example.com".
func coversBlocked(p string, blocked []string) bool {
	if p == "*" {
		return len(blocked) > 0
	}
	suffix, ok := strings.CutPrefix(p, "*")
	if !ok {
		return false
	}
	for _, b := range blocked {
		if b == "*" || strings.HasSuffix(strings.TrimPrefix(b, "*"), suffix) && strings.TrimPrefix(b, "*") != suffix {
			return true
		}
	}
	return false
}

// multiTenantParents are cloud domains that are not public suffixes themselves but under which the public
// suffix list names many per-tenant suffixes (s3.amazonaws.com, *.compute.amazonaws.com, ...). A glob over
// one of them reaches the hosts of many owners, like a glob over a public suffix.
var multiTenantParents = []string{"amazonaws.com", "azure.com", "windows.net", "googleusercontent.com", "oraclecloud.com"}

// PublicSuffixGlob reports whether the glob "*.D" reaches the hosts of many owners: D is a public suffix
// of the public suffix list (ICANN or private section: "co.uk", "github.io"), the list has a wildcard rule
// at D (so every name below D is a public suffix), or D is or is under a multi-tenant cloud domain
// ("amazonaws.com"). Such a glob always asks a human, like "*" (ADR 0129 decision 5). "*" itself and an
// exact host return false.
func PublicSuffixGlob(p string) bool {
	d, ok := strings.CutPrefix(p, "*.")
	if !ok || d == "" {
		return false
	}
	if s, _ := publicsuffix.PublicSuffix(d); s == d {
		return true
	}
	probe := "koinon-probe." + d
	if s, _ := publicsuffix.PublicSuffix(probe); s == probe {
		return true
	}
	// Under a multi-tenant parent, a glob is narrow only when it is inside one tenant's suffix
	// ("*.my-bucket.s3.amazonaws.com"); "*.us-east-1.amazonaws.com" is still wide.
	_, icann := publicsuffix.PublicSuffix(d)
	for _, m := range multiTenantParents {
		if d == m || strings.HasSuffix(d, "."+m) && icann {
			return true
		}
	}
	return false
}

func validExact(p string) bool {
	return route.ValidHostPattern("*."+p) == nil && !strings.Contains(p, "*")
}

// isPrivateName reports a name that no pattern may name: an IP literal, localhost, a name under a
// private zone, or a name without a dot. The gateway's URL policy checks the resolved address again at
// the dial; this is the early, readable refusal.
func isPrivateName(h string) bool {
	h = strings.ToLower(strings.Trim(h, "[]"))
	if net.ParseIP(h) != nil || !strings.Contains(h, ".") {
		return true
	}
	for _, z := range []string{".local", ".localhost", ".internal", ".cluster.local", ".svc", ".lan", ".home.arpa"} {
		if strings.HasSuffix(h, z) {
			return true
		}
	}
	return false
}

// Limits of the spec.
const (
	MaxPatterns = 32
	MaxCommand  = 4096
	MaxValue    = 4096
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// reservedEnv are names that the platform sets or that change how the sandbox reaches the network or
// loads code. An agent may not set them through a request.
var reservedEnv = []string{
	"PATH", "HOME", "USER", "SHELL", "LD_PRELOAD", "LD_LIBRARY_PATH", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
	"ALL_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "GIT_SSL_CAINFO",
}

var errReserved = errors.New("reserved name")

// ValidEnvName checks the name of an environment variable.
func ValidEnvName(n string) error {
	up := strings.ToUpper(n)
	switch {
	case !envName.MatchString(n):
		return fmt.Errorf("environment name %q is not a valid name", n)
	case slices.Contains(reservedEnv, up) || strings.HasPrefix(up, "KOINON_") || strings.HasPrefix(up, "BASH_"):
		return errReserved
	}
	return nil
}

func reasonOfEnv(err error) Reason {
	if errors.Is(err, errReserved) {
		return ReasonReservedEnvName
	}
	return ReasonBadRequest
}

var (
	secretName  = regexp.MustCompile(`(?i)(secret|token|passw|credential|api[_-]?key|private[_-]?key|auth)`)
	secretValue = regexp.MustCompile(`(?i)(-----BEGIN [A-Z ]*PRIVATE KEY|\bgh[pousr]_[A-Za-z0-9]{20,}|\bsk-[A-Za-z0-9_-]{16,}|\bAKIA[0-9A-Z]{16}\b|\bxox[abprs]-[A-Za-z0-9-]{10,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.|://[^/\s:@]+:[^/\s@]+@)`)
)

// LooksSecret reports whether a name and value look like a credential. It is a guard for a non-secret
// field, not a scanner: the real rule is that no credential enters the sandbox (ADR 0120 section 1). A
// value for a secret-like name is refused whatever the value is, and a value with a known credential
// shape is refused whatever the name is.
func LooksSecret(name, value string) bool {
	if name != "" && secretName.MatchString(name) && value != "" {
		return true
	}
	return secretValue.MatchString(value)
}

func validTool(name, version string) error {
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9:._/@+-]{0,127}$`).MatchString(name) {
		return fmt.Errorf("tool name %q is not valid", name)
	}
	if version != "" && !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`).MatchString(version) {
		return fmt.Errorf("tool version %q is not valid", version)
	}
	return nil
}

// HostPatterns returns the host patterns of a network or registry request, expanded: a preset gives its
// hosts. It returns nil for another kind.
func (r Request) HostPatterns() []string {
	switch r.Kind {
	case KindNetwork:
		return slices.Clone(r.Patterns)
	case KindRegistry:
		return slices.Clone(Presets[r.Preset])
	}
	return nil
}

// RoutePrefix is the name prefix of the routes of one agent's spec. It never collides with the
// forge and registry routes of EgressRoutes, which use "forge-" and "registry-".
func RoutePrefix(ref gateway.AgentRef) string {
	return "org/" + ref.Org + "/agent/" + ref.Name + "/env-"
}

// Routes returns the gateway routes of the active host patterns of one agent: one registry route per
// pattern, GET and HEAD plus the extra methods, every path, no credential (ADR 0129 decisions 1 to 3).
// Every pattern is checked again here, so a row that the policy never saw cannot open a route; a bad
// pattern is an error and the caller serves the agent no pattern route at all (fail closed). Extra
// methods are upper case and need a human decision, so they are taken as given from the entry.
//
// When a pattern is a glob or "*", each entry of the platform block list becomes a block route of the agent
// (ADR 0129 decisions 3 and 5): the gateway refuses a blocked host before it consults any pattern, so an
// approved "*.example.com" or "*" never reaches "bad.example.com".
func Routes(ref gateway.AgentRef, patterns []Pattern, blocked []string) ([]route.Route, error) {
	if ref.Org == "" || ref.Name == "" {
		return nil, fmt.Errorf("agent environment routes: the agent ref %q/%q is incomplete", ref.Org, ref.Name)
	}
	var out []route.Route
	for i, p := range patterns {
		methods := []string{"GET", "HEAD"}
		for _, m := range p.Methods {
			if !slices.Contains(methods, m) {
				methods = append(methods, m)
			}
		}
		slices.Sort(methods)
		rt := route.Route{
			Name: fmt.Sprintf("%s%d", RoutePrefix(ref), i), Class: route.ClassRegistry, Org: ref.Org, Agent: ref.Name,
			Methods: methods, PathPrefixes: []string{"/"}, AnyQuery: true,
		}
		if strings.Contains(p.Host, "*") {
			rt.HostPattern = p.Host
		} else {
			rt.Host = p.Host
		}
		out = append(out, rt)
	}
	if slices.ContainsFunc(out, func(r route.Route) bool { return r.HostPattern != "" }) {
		for i, b := range blocked {
			rt := route.Route{Name: fmt.Sprintf("%sblock-%d", RoutePrefix(ref), i), Class: route.ClassRegistry, Org: ref.Org, Agent: ref.Name, Block: true}
			if strings.Contains(b, "*") {
				rt.HostPattern = b
			} else {
				rt.Host = b
			}
			out = append(out, rt)
		}
	}
	if _, err := route.Compile(out); err != nil {
		return nil, fmt.Errorf("agent environment routes: %w", err)
	}
	return out, nil
}

// Pattern is one active host pattern of the spec with its extra methods.
type Pattern struct {
	Host    string
	Methods []string
}

// ValidExactHost reports whether h is one exact host name that a route can name: no glob, no IP literal
// check (see PrivateName).
func ValidExactHost(h string) bool { return validExact(h) }

// PrivateName reports a name that no host entry may name: an IP literal, localhost, a name under a private
// zone, or a name without a dot.
func PrivateName(h string) bool { return isPrivateName(h) }

// MultiTenantName reports whether h is, or is under, a cloud domain whose names belong to many owners
// ("amazonaws.com", "windows.net"): see multiTenantParents.
func MultiTenantName(h string) bool {
	for _, m := range multiTenantParents {
		if h == m || strings.HasSuffix(h, "."+m) {
			return true
		}
	}
	return false
}
