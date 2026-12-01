// SPDX-License-Identifier: Apache-2.0

package agentd

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/stateracloud/koinon/connectors"
	"github.com/stateracloud/koinon/internal/codehost"
)

// Git through the gateway's egress prefix (ADR 0097, ADR 0120 section 1, #1086 part C2).
//
// With an EgressURL, a run whose agent has a code-host connection sends git to <EgressURL>/egress/<host>/
// instead of the host. The gateway checks the actor token, matches the agent's forge routes and attaches
// the credential, so the guest holds no credential.
//
// On Agent Substrate, atenet-egress outside the guest replaces the public placeholder in the actor token
// header with the actor's own token (issue #1386, ADR 0120 amendment of 2026-11-26). koinon-agentd mints
// no token and writes no token file: the guest's git configuration sends only actortoken.Placeholder
// (codehost.EgressPlaceholderGitConfig).

// egressGit reports whether git of a run on code host h goes through the gateway.
func (r *runner) egressGit(h codeHost) bool {
	return r.p.cfg.EgressURL != "" && h.connector != ""
}

// egressGitConfig is what the guest's git configuration adds for the gateway.
func (r *runner) egressGitConfig(loc connectors.Location) []byte {
	return codehost.EgressPlaceholderGitConfig(r.p.cfg.EgressURL, loc)
}

// checkEgress checks the egress setting: the URL is a plain http base that holds nothing a guest must not
// see.
func (c *Config) checkEgress() error {
	if c.EgressURL == "" {
		return nil
	}
	if err := CheckEgressURL(c.EgressURL); err != nil {
		return err
	}
	c.EgressURL = strings.TrimRight(c.EgressURL, "/")
	return nil
}

// CheckEgressURL checks that s is a plain http or https base URL that holds nothing a guest must not
// see: it is written into the sandbox's git configuration. koinon-agentd checks its flag with it at
// start, before it reads any key. It must be http: the driver puts
// the actor JWT on one rule only, the clear-text HttpRule of the egress route, and an https URL does not
// match it (ADR 0120 amendment for #1386, item 3).
func CheckEgressURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("agentd: EgressURL must be an http or https URL, got %q", s)
	}
	if u.Scheme != "http" {
		return fmt.Errorf("agentd: EgressURL must be an http URL on Agent Substrate, got %q: the egress policy adds the actor token only on the clear-text egress rule", s)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" || u.Opaque != "" || u.ForceQuery {
		return errors.New("agentd: EgressURL must not carry user info, a path, a query or a fragment")
	}
	if strings.ContainsAny(s, "\"\\\n\r\t ") {
		return errors.New("agentd: EgressURL must not hold quotes, backslashes or white space")
	}
	return nil
}
