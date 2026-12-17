// SPDX-License-Identifier: Apache-2.0

// Package actortoken holds the actor identity of the gateway: who a sandbox actor is, and the check of
// the Agent Substrate actor JWT (ADR 0120 section 1, ADR 0119 D1, ADR 0097 decision 11).
//
// Substrate's egress layer mints the actor JWT outside the guest (issue #1386). Its audience names one
// koinon-gateway listener, and the gateway checks it on every listener (substrate.go) before any
// credential is attached. The token names no org and no agent: Koinon's record of the actor does.
package actortoken

import (
	"errors"
	"time"
)

// The audiences of the Substrate actor JWT, one for each koinon-gateway listener (issue #1489, ADR 0120
// amendment of 2026-11-27). atenet-egress mints the token of each gateway rule with the audience of that
// listener, and each listener accepts only its own: a token copied from one listener's request is
// refused on another.
const (
	AudienceModel  = "koinon-gateway-model"
	AudienceMCP    = "koinon-gateway-mcp"
	AudienceEgress = "koinon-gateway-egress"
)

// listenerAudiences are the Substrate listener audiences.
var listenerAudiences = [...]string{AudienceModel, AudienceMCP, AudienceEgress}

// Lifetimes (ADR 0120 section 1.2).
const (
	MinTTL = 300 * time.Second
	MaxTTL = 3600 * time.Second
	// DefaultTTL is the lifetime of the actor JWT that Substrate mints.
	DefaultTTL = 900 * time.Second
	// DefaultLeeway is the clock skew a verifier accepts.
	DefaultLeeway = 5 * time.Second
)

// Errors. A verifier names the class of the failure, never the token.
var (
	// ErrInvalid means the token is malformed, signed by an unknown key, expired, not yet valid, for
	// another audience or issuer, or has a lifetime outside MinTTL to MaxTTL. Callers do not say which.
	ErrInvalid = errors.New("actortoken: invalid actor token")
)

// Actor is who a token speaks for.
type Actor struct {
	Org string
	// OrgID is the UUID of the org that Org names, empty when Koinon's record does not give it.
	OrgID string
	Agent string
	// Run is the run the sandbox belongs to. It may be empty for an actor outside a run.
	Run string
}

// Validate reports whether the actor names an org and an agent.
func (a Actor) Validate() error {
	if a.Org == "" || a.Agent == "" {
		return errors.New("actortoken: an actor needs an org and an agent")
	}
	return nil
}
