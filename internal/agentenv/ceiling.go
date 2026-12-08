// SPDX-License-Identifier: Apache-2.0

package agentenv

import (
	"fmt"
	"slices"
	"strings"
)

// CeilingFromConfig builds the platform ceiling from the install config of the chart (ADR 0129 decision 5;
// the values agentEnvironment.allowedHosts, agentEnvironment.blockedHosts and
// agentEnvironment.unrestrictedEnabled; noEgressListener is true when gateway.mcp.koinon.egress.enabled is false). An empty list is a valid ceiling: the default list of presets still
// counts and nothing else is allowed without a human. A bad pattern is an error, so a typo in the chart stops
// the process at the start and does not widen or narrow the ceiling in silence.
func CeilingFromConfig(allowed, blocked []string, unrestricted, noEgressListener bool) (Ceiling, error) {
	clean := func(name string, in []string) ([]string, error) {
		var out []string
		for _, p := range in {
			p = strings.ToLower(strings.TrimSpace(p))
			if p == "" {
				continue
			}
			if p == "*" {
				if name == "allowedHosts" {
					return nil, fmt.Errorf("agentEnvironment.allowedHosts: %q is not a ceiling pattern: \"*\" is set with unrestrictedEnabled", p)
				}
				out = append(out, p)
				continue
			}
			if !validExact(p) && !validGlob(p) {
				return nil, fmt.Errorf("agentEnvironment.%s: %q is not an exact host or a *.suffix glob", name, p)
			}
			if name == "allowedHosts" && PublicSuffixGlob(p) {
				return nil, fmt.Errorf("agentEnvironment.allowedHosts: %q is a glob over a public suffix: it reaches hosts of many owners, like \"*\", so a human decides each request", p)
			}
			out = append(out, p)
		}
		slices.Sort(out)
		return slices.Compact(out), nil
	}
	a, err := clean("allowedHosts", allowed)
	if err != nil {
		return Ceiling{}, err
	}
	b, err := clean("blockedHosts", blocked)
	if err != nil {
		return Ceiling{}, err
	}
	return Ceiling{Patterns: a, Blocked: b, UnrestrictedEnabled: unrestricted, NoEgressListener: noEgressListener}, nil
}

func validGlob(p string) bool {
	rest, ok := strings.CutPrefix(p, "*.")
	return ok && validExact(rest)
}
