// SPDX-License-Identifier: Apache-2.0

package route

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The decision of the egress callout (ADR 0139 decisions 2 and 5, slice 1). Agent Substrate asks koinon-gateway about
// each request of an actor before it connects. In slice 1 the answer permits only a call to one of Koinon's own
// gateway listeners (the model, MCP and egress listeners that the actor egress policy names), and refuses every other
// request. A permitted call passes unchanged: the listener checks the actor JWT and its own routes itself. The
// https rule, the names of the actor policy and the route to the internet come in later slices.

// Reasons of the callout. They are fixed, so they are safe as a metric label (ADR 0023).
const (
	// ReasonListener: the request goes to a Koinon gateway listener. It passes unchanged.
	ReasonListener Reason = "gateway_listener"
	// ReasonNoActor: the request carries no actor identity that Substrate verified. The callout refuses it.
	ReasonNoActor Reason = "no_actor"
)

// CalloutReasons are all reasons of the callout, in a fixed order, for metrics that create every series at start.
func CalloutReasons() []Reason {
	return []Reason{ReasonListener, ReasonNoActor, ReasonBadRequest, ReasonNoRoute}
}

// Listener is one Koinon gateway listener that an actor calls in clear text: the host name in the actor's gateway
// URL and the port.
type Listener struct {
	Host string
	Port int
}

func (l Listener) String() string { return fmt.Sprintf("%s:%d", l.Host, l.Port) }

// CalloutRequest is what the callout decides on: the request head that Substrate sends, and the actor that
// Substrate verified. It holds no header value other than the authority.
type CalloutRequest struct {
	// Actor is the actor that Substrate verified, from the client identity of the actor (never from a header).
	// Empty means none: the request is refused.
	Actor string
	// Scheme is the scheme of the request (":scheme"). The gateway listeners take clear-text HTTP only.
	Scheme string
	// Authority is the Host of the request (":authority"): host or host:port.
	Authority string
}

// Callout decides the requests that Substrate asks about. It is safe for concurrent use; it does not change after
// NewCallout.
type Callout struct {
	listeners []Listener
}

// NewCallout returns the callout decision for the listeners. It needs at least one listener; each host is one exact
// lower-case DNS name and each port is in 1-65535.
func NewCallout(listeners []Listener) (*Callout, error) {
	if len(listeners) == 0 {
		return nil, errors.New("route: the callout needs at least one gateway listener")
	}
	out := make([]Listener, 0, len(listeners))
	for _, l := range listeners {
		if err := validHost(l.Host); err != nil {
			return nil, fmt.Errorf("route: callout listener %s: %w", l, err)
		}
		if l.Port < 1 || l.Port > 65535 {
			return nil, fmt.Errorf("route: callout listener %s: the port must be 1-65535", l)
		}
		if !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return &Callout{listeners: out}, nil
}

// Listeners returns a copy of the listeners that the callout permits.
func (c *Callout) Listeners() []Listener {
	if c == nil {
		return nil
	}
	return slices.Clone(c.listeners)
}

// Decide decides r. It never panics and never allows on an error: a nil callout refuses every request. An allowed
// decision has the reason [ReasonListener]; a refusal has one of the other [CalloutReasons].
func (c *Callout) Decide(r CalloutRequest) Decision {
	if c == nil {
		return Decision{Reason: ReasonNoRoute}
	}
	if strings.TrimSpace(r.Actor) == "" {
		return Decision{Reason: ReasonNoActor}
	}
	// The gateway listeners take clear-text HTTP. A request that Substrate decrypted (https) is for another host.
	if r.Scheme != "http" {
		return Decision{Reason: ReasonNoRoute}
	}
	authority := r.Authority
	if authority == "" {
		return Decision{Reason: ReasonBadRequest}
	}
	if !strings.Contains(authority, ":") {
		// No port in the Host of a clear-text request: the port of http.
		authority += ":80"
	}
	host, port, ok := splitAuthority(authority)
	if !ok {
		return Decision{Reason: ReasonBadRequest}
	}
	if l := (Listener{Host: host, Port: port}); slices.Contains(c.listeners, l) {
		return Decision{Allowed: true, Reason: ReasonListener, Listener: l}
	}
	return Decision{Reason: ReasonNoRoute}
}
