// SPDX-License-Identifier: Apache-2.0

package gatewaytest

import (
	"sync"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2" //nolint:staticcheck // the Ginkgo DSL is dot-imported, as in every spec file
)

// FakeGuard stands in for the MCP leak guard (internal/mcpguard, ADR 0091), as the gateway runs it in its
// process: it passes every call, except the tools a spec tells it to refuse or whose result it
// withholds, and records what the gateway sent it.
type FakeGuard struct {
	stopped atomic.Bool

	mu        sync.Mutex
	refuse    map[string]string // tool (as the gateway names it) -> reason, before the call
	withhold  map[string]string // tool -> reason, on the result
	requests  []GuardCall
	responses []GuardCall
}

// GuardCall is one check the gateway asked the guard for.
type GuardCall struct {
	Targets     []string
	Method      string
	Agent, Tool string
	// Body is the call's params (request) or its result (response), as JSON.
	Body string
}

// NewFakeGuard returns a guard that passes every call.
func NewFakeGuard() *FakeGuard {
	return &FakeGuard{refuse: map[string]string{}, withhold: map[string]string{}}
}

// startGuard starts a FakeGuard for the current container and stops it at its end.
func startGuard() *FakeGuard {
	GinkgoHelper()
	g := NewFakeGuard()
	DeferCleanup(g.Stop)
	return g
}

// Stop takes the guard down, as when the guard's rules are not loaded: the gateway then refuses every
// call to an org's server (Ref).
func (g *FakeGuard) Stop() { g.stopped.Store(true) }

// Refuse makes the guard refuse a call to tool before it reaches the server.
func (g *FakeGuard) Refuse(tool, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refuse[tool] = reason
}

// Withhold makes the guard withhold the result of a call to tool.
func (g *FakeGuard) Withhold(tool, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.withhold[tool] = reason
}

// Requests and Responses are the checks so far.
func (g *FakeGuard) Requests() []GuardCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]GuardCall(nil), g.requests...)
}

// Responses: see Requests.
func (g *FakeGuard) Responses() []GuardCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]GuardCall(nil), g.responses...)
}
