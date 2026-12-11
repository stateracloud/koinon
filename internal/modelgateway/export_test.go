// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"context"
	"encoding/json"
	"io"

	"github.com/stateracloud/koinon/internal/gateway"
)

// ApplyModelUnchecked serves c without the config check of ApplyModel. Until #1826 the responses
// format is not known (ADR 0069, amendment of 2026-12-10, decision 5), so the check refuses a model in
// it; the specs of its rendering apply such a model with this. Remove it when #1826 makes the format
// known, and use ApplyModel.
func (g *Gateway) ApplyModelUnchecked(ctx context.Context, c gateway.ModelConfig) (gateway.Revision, error) {
	return g.apply(ctx, c)
}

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
