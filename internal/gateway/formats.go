// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"fmt"
	"slices"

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
// streamed request and drops it otherwise; tools keeps the tools the agent's harness runs itself
// (Rendering.Tools); store is set to false, whatever the client sent in any casing; service_tier is
// removed in any casing, so the provider serves its default tier (ADR 0069, amendment of 2026-12-11).
type BodyField struct{ Field string }

// ToolKeep is which entries of a request's tools list the gateway keeps: the tools the agent's
// harness runs itself. Every other entry is a tool the provider runs, which reaches past the sandbox,
// and is removed. A type matches exactly, case included.
type ToolKeep struct {
	// Untyped keeps a tool without a type field.
	Untyped bool
	// Types are the tool types kept.
	Types []string
	// StrictType refuses the request (400) when a tool's type is not a string or null. Without it,
	// such a tool is dropped and the rest of the request goes on.
	StrictType bool
}

// Keeps reports whether the tool with type typ (nil: no type field) is kept.
func (k ToolKeep) Keeps(typ *string) bool {
	if typ == nil {
		return k.Untyped
	}
	return slices.Contains(k.Types, *typ)
}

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
	// remove, because a transformation would add them to every request as null. A field is present
	// with any value, null included, and in any casing of its name.
	Reject []string
	// Tools is the keep-list of the tools body field, when Body has it.
	Tools ToolKeep
	// InputItems, when set, is the keep-list of the items of the input list: a request with another
	// item is refused (403). The type key must be spelt "type", once, with a string value; Untyped
	// keeps an item without a type key only when it has a string "role" (a message). The Responses
	// API reads an item without a type and without a role as a reference to a stored item.
	InputItems *ToolKeep
	// FullReasoning refuses (403) a reasoning input item without a string encrypted_content: the
	// provider looks such an item up by its ID.
	FullReasoning bool
	// ToolChoice, when set, is the keep-list of a tool_choice object's type: a tool_choice object of
	// another type is refused (403). A string or null tool_choice ("auto", "none", "required") passes.
	ToolChoice *ToolKeep
	// OutputLimit are the body fields that carry the request's output token limit, in order: the
	// first that holds a number other than 0 is the record's MaxTokens.
	OutputLimit []string
	// Content is how the format lays out the content of its messages. The gateway accepts file and
	// image content inline only (a data: URL or base64): it refuses (403) a remote URL or a provider
	// file ID, as it refuses stored item references, and a content part of a type it does not know.
	Content ContentLayout
}

// ContentLayout names where a format keeps message content, and which content parts it has.
type ContentLayout uint8

const (
	// ContentNone checks no content.
	ContentNone ContentLayout = iota
	// ContentChat is chat completions: the content of each item of messages.
	ContentChat
	// ContentResponses is OpenAI Responses: the content of each message of input, and the output of
	// each tool call output.
	ContentResponses
	// ContentMessages is the Messages API: the content of each item of messages, and the content of a
	// tool_result block in it.
	ContentMessages
)

// renderings is the one table: a new format is one row.
var renderings = map[modelformat.Format]Rendering{
	modelformat.OpenAI: {
		Path:        "/v1/chat/completions",
		Body:        []BodyField{{Field: "stream_options"}, {Field: "service_tier"}},
		OutputLimit: []string{"max_tokens", "max_completion_tokens"},
		Content:     ContentChat,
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
		Body:        []BodyField{{Field: "tools"}},
		Reject:      []string{"mcp_servers"},
		Tools:       ToolKeep{Untyped: true, Types: []string{"custom"}},
		Content:     ContentMessages,
		OutputLimit: []string{"max_tokens", "max_completion_tokens"},
	},
	// OpenAI's Responses API, kept stateless (ADR 0069, amendment of 2026-12-10, decision 2). Its
	// usage comes on the terminal event of a stream (response.usage), so there is no stream_options.
	//
	// The API keeps state at OpenAI unless told otherwise: store defaults to true, and
	// previous_response_id, conversation and a stored prompt read that state. background runs the
	// request at OpenAI after the connection ends, without the gateway. The tools list takes tools
	// that OpenAI runs itself (mcp with a server_url, web_search, file_search, code_interpreter,
	// computer, shell, image_generation...), which reach past the sandbox as mcp_servers does on
	// Messages. The gateway sets store to false, refuses the stateful fields and keeps only the
	// function and custom tools, which the harness runs.
	//
	// A stateless request carries every input item in full: the input list keeps the items of a
	// conversation with function and custom tools (messages, the calls, their outputs and reasoning
	// with its encrypted content) and nothing else. A tool_choice may name only a tool the harness
	// runs, as the tools list keeps only those.
	modelformat.Responses: {
		Path:   "/v1/responses",
		Body:   []BodyField{{Field: "store"}, {Field: "tools"}, {Field: "service_tier"}},
		Reject: []string{"previous_response_id", "conversation", "background", "prompt"},
		Tools:  ToolKeep{Types: []string{"function", "custom"}, StrictType: true},
		InputItems: &ToolKeep{Untyped: true, Types: []string{
			"message", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "reasoning",
		}},
		FullReasoning: true,
		ToolChoice:    &ToolKeep{Types: []string{"function", "custom"}},
		OutputLimit:   []string{"max_output_tokens"},
		Content:       ContentResponses,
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

// FormatOfPath returns the format served on route path p. The table of renderings is the source, so
// a format has its route as soon as it has a rendering; the gateway still serves only the models its
// state holds, and the state holds only models of a known format (ModelState validation).
func FormatOfPath(p string) (modelformat.Format, bool) {
	for f, r := range renderings {
		if r.Path == p {
			return f, true
		}
	}
	return "", false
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
