// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import "sync"

// DefaultMaxCallsPerOrg is the most tool calls of one org that one gateway copy runs at the same time when
// Options.MaxCallsPerOrg is zero. It is a quarter of [DefaultMaxCalls], so at least four orgs at their cap
// still fit in the pod (issue 1359).
const DefaultMaxCallsPerOrg = 8

// DefaultMaxCalls is the most tool calls that one gateway copy runs at the same time, all orgs together, when
// Options.MaxCalls is zero. A call holds its slot while the gateway reads the upstream reply (at most
// [DefaultMaxResponseBytes], 4 MiB), decodes it and scrubs it. So the cap bounds the replies that are read
// and processed at the same time: 32 raw replies are at most 128 MiB, and the decoded and scrubbed copies
// add to that. It does not bound the write of the reply to the agent, which runs after the slot is free.
// Nobody measured the peak heap at this cap.
const DefaultMaxCalls = 32

// The reasons of a call over a cap. The agent gets the text, so it knows that nothing ran and that it may
// try again later. The text names no org and no number.
const (
	reasonOrgBusy = "refused: the gateway runs the most tool calls it allows at the same time for this org; " +
		"the call did not run, try again when a call of this org ends"
	reasonPodBusy = "refused: the gateway runs the most tool calls it allows at the same time; " +
		"the call did not run, try again later"
)

// The scope label values of Metrics.CallsRefusedBusy (ADR 0023: a fixed set, no org ID).
const (
	busyOrg = "org"
	busyPod = "pod"
)

// callCap bounds the tool calls in flight of one gateway copy: per org, and for all orgs together. A call
// over a cap is refused at once, before any message goes upstream, so a refused call ran nothing and a
// call never waits in a queue (issue 1359). A cap of zero or less is no bound.
type callCap struct {
	perOrg, total int

	mu    sync.Mutex
	n     int
	byOrg map[string]int // only orgs with a call in flight: the map does not grow with the orgs served
}

func newCallCap(perOrg, total int) *callCap {
	return &callCap{perOrg: perOrg, total: total, byOrg: map[string]int{}}
}

// acquire takes a slot for one call of org. It returns the release func, or the scope of the full cap
// (busyOrg or busyPod) and a nil func. The org cap is checked first: an org at its cap learns that its
// own calls are the cause.
func (c *callCap) acquire(org string) (release func(), busy string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.perOrg > 0 && c.byOrg[org] >= c.perOrg {
		return nil, busyOrg
	}
	if c.total > 0 && c.n >= c.total {
		return nil, busyPod
	}
	c.n++
	c.byOrg[org]++
	var once sync.Once
	return func() { once.Do(func() { c.release(org) }) }, ""
}

func (c *callCap) release(org string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n--
	if c.byOrg[org]--; c.byOrg[org] <= 0 {
		delete(c.byOrg, org)
	}
}
