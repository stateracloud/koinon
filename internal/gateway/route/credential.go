// SPDX-License-Identifier: Apache-2.0

package route

import (
	"errors"
	"fmt"
	"strings"
)

// Credential schemes: how the gateway sends the value in the Authorization header.
const (
	// SchemeBasic sends "Basic " and the base64 of User ":" value. Git over HTTPS and the forge APIs
	// take a token this way (GitHub with the user "x-access-token", Gitea with any user).
	SchemeBasic = "basic"
	// SchemeBearer sends "Bearer " and the value.
	SchemeBearer = "bearer"
)

// Credential kinds: what a credential is, and so how the gateway opens it. A credential of one kind never serves
// as another: the opener of each kind refuses every other kind.
const (
	// KindForge is the code-host token of an agent (#1086 part C). It is also the kind of a credential that names
	// none (a State revision from before the field).
	KindForge = "forge"
	// KindRegistry is the login of a registry connection (ADR 0139 decision 9). No route uses one yet: slice 5 of
	// #1998 adds it to requests, so CheckCredentials refuses a route that names one.
	KindRegistry = "registry"
)

// Credential says which sealed envelope holds one credential that routes name, and how the gateway sends it
// (#1086 part C, slice 1d of #1610). It holds no value: the envelope (v2, ADR 0097 decision 12) is ciphertext
// that only the gateway key opens, and the gateway fetches it from koinon-api by OrgID, ID and Hash.
type Credential struct {
	// Name is the name that routes give in Route.Credential.
	Name string
	// Kind is KindForge (also when empty) or KindRegistry.
	Kind string
	// Org and Agent are the scope of the credential. A route that names it must have the same org and
	// the same agent, so one agent's credential never serves another agent's route.
	Org   string
	Agent string
	// Scheme is SchemeBasic or SchemeBearer. User is the user name of SchemeBasic.
	Scheme string
	User   string
	// OrgID is the org's UUID, ID the credential ID and Hash "sha256:<hex>" of the envelope bytes: the name of
	// the envelope (gateway.SealedRef), and the name of a fault in the acknowledgement (#1610 slice 1c).
	OrgID string
	ID    string
	Hash  string
}

// Ref is the name of the credential's sealed envelope.
func (c Credential) Ref() SealedRef {
	return SealedRef{OrgID: c.OrgID, ID: c.ID, Hash: c.Hash}
}

// SealedRef names one sealed envelope that the State refers to (ADR 0132 decision 6, slice 1d of #1610):
// the org's UUID, the credential ID and "sha256:<hex>" of the envelope bytes. A new seal of the same
// credential has a new Hash.
type SealedRef struct {
	OrgID string
	ID    string
	Hash  string
}

// IsKind says whether c is of kind k. A credential that names no kind is a forge credential.
func (c Credential) IsKind(k string) bool {
	return c.Kind == k || (c.Kind == "" && k == KindForge)
}

// Validate checks one credential on its own.
func (c Credential) Validate() error {
	switch {
	case c.Kind != "" && c.Kind != KindForge && c.Kind != KindRegistry:
		return fmt.Errorf("credential %q: unknown kind %q", c.Name, c.Kind)
	case c.Name == "":
		return errors.New("a credential needs a name")
	case c.Org == "" || c.Agent == "":
		return fmt.Errorf("credential %q: a credential belongs to one org and one agent", c.Name)
	case c.OrgID == "" || c.ID == "" || c.Hash == "":
		return fmt.Errorf("credential %q: no sealed envelope is named (org ID, ID and hash)", c.Name)
	}
	switch c.Scheme {
	case SchemeBasic:
		if c.User == "" || strings.ContainsAny(c.User, ":\r\n") {
			return fmt.Errorf("credential %q: the basic scheme needs a user without ':' or a line break", c.Name)
		}
	case SchemeBearer:
		if c.User != "" {
			return fmt.Errorf("credential %q: the bearer scheme has no user", c.Name)
		}
	default:
		return fmt.Errorf("credential %q: unknown scheme %q", c.Name, c.Scheme)
	}
	return nil
}

// CheckCredentials checks a set of credentials against the routes that name them: each credential is
// valid and named once, and each route that names one of them has its org and agent. A route that
// names a credential which is not in the set is not an error: the gateway refuses it
// (credential_unavailable), as it does while a new credential file is still reaching the gateway.
func CheckCredentials(routes []Route, creds []Credential) (map[string]Credential, error) {
	out := make(map[string]Credential, len(creds))
	for _, c := range creds {
		if err := c.Validate(); err != nil {
			return nil, err
		}
		if _, dup := out[c.Name]; dup {
			return nil, fmt.Errorf("credential %q is named twice", c.Name)
		}
		out[c.Name] = c
	}
	for _, r := range routes {
		if r.Credential == "" {
			continue
		}
		c, ok := out[r.Credential]
		if !ok {
			continue
		}
		if !c.IsKind(KindForge) {
			return nil, fmt.Errorf("route %q names credential %q of kind %q: only a forge credential goes on a route", r.Name, c.Name, c.Kind)
		}
		if r.Org != c.Org || r.Agent != c.Agent {
			return nil, fmt.Errorf("route %q (org %q, agent %q) names credential %q of org %q, agent %q: a credential serves its own agent only",
				r.Name, r.Org, r.Agent, c.Name, c.Org, c.Agent)
		}
	}
	return out, nil
}
