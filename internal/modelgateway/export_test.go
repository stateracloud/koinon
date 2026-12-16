// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/failkind"
	"github.com/stateracloud/koinon/internal/modelformat"
)

// LogFailure writes the failure line of a call to the provider entry "p" with the cause status and kind.
func LogFailure(g *Gateway, result string, status int, kind failkind.Kind) {
	(&call{g: g, provider: "p", ptype: "openai", status: status, kind: kind}).logFailure(result)
}

// TransportResult is the result label of a call that got no answer head, for the kind k.
var TransportResult = transportResult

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

// BoundedStream reads src as the body of a stream answer of the format, through the tap and the stream bound, and
// returns the body and a func that reports how many bytes of an open event the bound holds now. finish gets the
// read error that the tap records.
func BoundedStream(src io.Reader, format modelformat.Format, finish func(readErr error)) (io.ReadCloser, func() int) {
	b := &tapBody{rc: io.NopCloser(src), tap: newSSETap(format), finish: func(_ counts, _ bool, err error, _ int64) {
		finish(err)
	}}
	b.bound = &sseBound{ctx: context.Background(), format: format, max: MaxStream}
	return b, func() int { return len(b.bound.held) }
}

// ReadInBudget reads r as the handler reads a request body of unknown length, in a byte budget of budget bytes. It
// returns what it read and whether the budget had room for every reservation of the read.
func ReadInBudget(r io.Reader, budget int64) ([]byte, bool) {
	m := newLimiter(1, budget, nil).admit()
	defer m.close()
	b, err := readMetered(r, maxRequestBody+1, -1, m, partRequest)
	if errors.Is(err, errBudget{}) {
		return nil, false
	}
	if err != nil {
		panic(err)
	}
	return b, true
}

// HoldInBudget feeds an open stream event to a stream bound in chunks of the given size, in a byte budget of budget
// bytes, and reports whether the bound held the whole event (the budget had room for every growth of its buffer).
func HoldInBudget(event []byte, chunk int, budget int64) bool {
	m := newLimiter(1, budget, nil).admit()
	defer m.close()
	held := true
	s := &sseBound{
		ctx: context.Background(), format: modelformat.OpenAI, max: MaxStream, meter: m,
		unbuffered: func() { held = false },
	}
	p := make([]byte, chunk)
	for len(event) > 0 {
		n := copy(p, event)
		event = event[n:]
		if _, err := s.after(p, n, nil); errors.Is(err, io.EOF) {
			break // the event grew past MaxEventSize: the bound ended the stream
		} else if err != nil {
			panic(err)
		}
	}
	return held
}
