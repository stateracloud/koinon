// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"fmt"
	"slices"
	"strings"

	"github.com/stateracloud/koinon/internal/modelformat"
)

// BetaHeader is the Messages API's feature-flag header. The client never chooses it: the gateway
// sets the value the model's catalog capability needs (thinking.Capability.Betas) and drops the
// client's otherwise.
const BetaHeader = "anthropic-beta"

// Header is one request header the gateway sets on the way to a model's upstream. The value is a
// literal, replacing whatever the client sent.
type Header struct{ Name, Value string }

// BodyField is one request body field the gateway sets, replacing the client's value. The model gateway
// rewrites it natively (modelgateway rewriteBody): stream_options asks the upstream for usage on a
// streamed request and drops it otherwise; tools keeps the tools the agent's harness runs itself.
type BodyField struct{ Field string }

// AnthropicVersion is the Messages API version the gateway pins on every anthropic-format request,
// the version OpenCode itself sends (ADR 0069 decision 3). The gateway sets it itself and
// drops the client's value.
const AnthropicVersion = "2023-06-01"

// Rendering is how the model gateway renders a model of one format (ADR 0069 decision 3). Every model is a
// `custom` provider whatever its format; the format only picks what is in this row.
type Rendering struct {
	// Path is the route the format is served on. The sandbox profile allows POST on exactly the
	// paths of the table.
	Path string
	// Headers are the request headers set on the model's upstream request. p is the model's provider.
	Headers func(p Provider, m Model) []Header
	// Remove are the client-supplied request headers dropped before the request leaves the gateway.
	// A header that Headers sets for m needs no entry: setting replaces the client's value.
	Remove func(p Provider, m Model) []string
	// Body are the request body fields the gateway sets.
	Body []BodyField
	// Reject are body fields whose presence refuses the request (403): fields the gateway cannot
	// remove, because a transformation would add them to every request as null.
	Reject []string
}

// renderings is the one table: a new format is one row.
var renderings = map[modelformat.Format]Rendering{
	modelformat.OpenAI: {
		Path: "/v1/chat/completions",
		Body: []BodyField{{Field: "stream_options"}},
	},
	// Messages streams carry usage in message_start and message_delta, so there is no stream_options.
	//
	// An agent is untrusted, and the Messages API lets a request reach beyond the gateway and the org:
	// anthropic-workspace-id picks the workspace an unscoped key acts in (possibly another tenant's),
	// anthropic-beta enables the MCP connector (Anthropic itself calls the URL, which bypasses the
	// sandbox's egress rules), code execution, web fetch and long context, and mcp_servers and the
	// server tools use those features. The gateway sets the version and the provider's workspace,
	// sets the beta header to what the model's catalog capability needs (thinking, below) and drops
	// the client's otherwise, drops the workspace header of a provider without one, and removes the
	// body fields.
	//
	// The beta is pinned per model, not per request: a thinking-capable model always gets the betas
	// of its mode, whether or not the agent has thinking on, because a beta no field uses changes
	// nothing. Whether the body uses it is the harness's call, made from Koinon's choice
	// (internal/thinking), and the strict Messages mode of the fake model server refuses a body
	// field without its beta.
	modelformat.Anthropic: {
		Path: "/v1/messages",
		Headers: func(p Provider, m Model) []Header {
			h := []Header{{Name: "anthropic-version", Value: AnthropicVersion}}
			if p.AnthropicWorkspaceID != "" {
				h = append(h, Header{Name: "anthropic-workspace-id", Value: p.AnthropicWorkspaceID})
			}
			if beta := m.Thinking.AnthropicBeta(); beta != "" {
				h = append(h, Header{Name: BetaHeader, Value: beta})
			}
			return h
		},
		Remove: func(p Provider, m Model) []string {
			var r []string
			if m.Thinking.AnthropicBeta() == "" {
				r = append(r, BetaHeader)
			}
			if p.AnthropicWorkspaceID == "" {
				r = append(r, "anthropic-workspace-id")
			}
			return r
		},
		Body:   []BodyField{{Field: "tools"}},
		Reject: []string{"mcp_servers"},
	},
}

// RoutePaths returns the path of every format's route, sorted: the paths a sandbox may POST to.
func RoutePaths() []string {
	var out []string
	for _, r := range renderings {
		out = append(out, r.Path)
	}
	slices.Sort(out)
	return out
}

// RenderingOf returns the rendering of m's format; an unset or unknown format is an error.
func RenderingOf(m Model) (Rendering, error) {
	r, ok := renderings[m.Format]
	if !ok {
		return Rendering{}, fmt.Errorf("gateway: no rendering for model format %q", m.Format)
	}
	return r, nil
}

// RemoveHeaders returns the client headers to drop on the upstream request of model m of p.
func (r Rendering) RemoveHeaders(p Provider, m Model) []string {
	if r.Remove == nil {
		return nil
	}
	return r.Remove(p, m)
}

// RequestHeaders returns the headers to set on the upstream request of model m of p.
func (r Rendering) RequestHeaders(p Provider, m Model) []Header {
	if r.Headers == nil {
		return nil
	}
	return r.Headers(p, m)
}

// RejectExpr is the CEL condition under which a request is admitted as far as body fields go: none of
// the fields any format rejects is present. "" when no format rejects a field.
func RejectExpr() string {
	var parts []string
	for _, f := range modelformat.All() {
		for _, field := range renderings[f].Reject {
			parts = append(parts, "!has(llmRequest."+field+")")
		}
	}
	return strings.Join(parts, " && ")
}
