// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"encoding/json"
	"io"

	"github.com/stateracloud/koinon/internal/gateway"
)

// FailUpstream is the error reason that transportError writes on a request the upstream never answered.
const FailUpstream = failUpstream

// EchoSeen feeds the chunks to a new echo watch for key and reports whether it found the key.
func EchoSeen(key string, chunks ...[]byte) bool {
	w := newEchoWatch(key)
	seen := false
	for _, c := range chunks {
		seen = w.feed(c) || seen
	}
	return seen
}

// EchoPass reads rc through the echo watch for key and returns the bytes it passed and how often it reported
// the key.
func EchoPass(key string, rc io.ReadCloser) ([]byte, int, error) {
	n := 0
	b := &echoBody{ReadCloser: rc, watch: newEchoWatch(key), seen: func() { n++ }}
	out, err := io.ReadAll(b)
	return out, n, err
}

// RequestRuleRefusal checks the body against the request rules of r, as the gateway does before it
// sends a request upstream, and returns the refusal text or "".
func RequestRuleRefusal(body string, r gateway.Rendering) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		panic(err)
	}
	return requestRuleRefusal(fields, r)
}

// AdmitAndFail sends n calls to the provider entry p through the breakers of g, as the handler does, and ends
// each call it lets through as a provider failure. It returns how many calls it let through.
// It stands in for a race that HTTP reaches only rarely: a request that read a config snapshot naming an entry
// whose breaker an apply has not made (or has dropped).
func AdmitAndFail(g *Gateway, p gateway.Provider, n int) int {
	through := 0
	for range n {
		t, wait := g.brk.admit(p)
		if wait > 0 {
			continue
		}
		through++
		t.done(outcomeFailure)
	}
	return through
}
