// SPDX-License-Identifier: Apache-2.0

// Package envtools is the built-in gateway target of the agent's environment (ADR 0129 decision 4): the
// MCP tool environment_request. The gateway runs it in its own process, after the grant check and the call
// check. The tool decides nothing: it sends the request to koinon-api (package gateway/environmentroute),
// which applies the policy and parks an ask in the approval flow. The result carries fixed reason codes and
// no value of the request, so a secret that a model put in a request never comes back.
package envtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/environmentroute"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// ToolRequest is the name of the tool inside the target [gateway.EnvironmentTarget]; the agent sees it as
// "environment_request".
const ToolRequest = gateway.EnvironmentToolRequest

// Requester sends one request to koinon-api. *environmentroute.Client implements it.
type Requester interface {
	Request(ctx context.Context, org, agentID string, args []byte) ([]agentenv.Item, error)
}

// Target is the built-in target of kind [gateway.BuiltinEnvironment]. It is safe for concurrent use.
type Target struct{ r Requester }

var _ mcpgateway.Builtin = (*Target)(nil)

// New returns the target.
func New(r Requester) *Target { return &Target{r: r} }

const description = "Ask for a change of your own environment: network access, a toolchain, a variable or a setup step. " +
	"Routine requests inside your level are applied at once (a package registry preset such as pypi, npm, crates, go, " +
	"mise or github; an exact host or a *.suffix glob the platform allows; a mise tool; a non-secret variable; an " +
	"idempotent setup command). A request for \"*\", for a host outside what the platform allows, or for a write " +
	"method waits for a human, and your run pauses until a person decides. Never put a secret in a request: it is " +
	"refused, and credentials never come from a request. The answer lists one result per pattern: status applied, " +
	"pending or denied, with a fixed reason code."

// Tools implements [mcpgateway.Builtin].
func (*Target) Tools() []*mcp.Tool {
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	list := func(d string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": d}
	}
	return []*mcp.Tool{{
		Name:        ToolRequest,
		Description: description,
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"kind"},
			"properties": map[string]any{
				"kind":     map[string]any{"type": "string", "enum": []string{"network", "registry", "tool", "env_var", "setup_step"}, "description": "What you ask for."},
				"patterns": list("network: host patterns: an exact host (pypi.org), a suffix glob (*.pythonhosted.org) or *. No port, path or IP."),
				"methods":  list("network: extra HTTP methods beyond GET and HEAD. A write method needs a human."),
				"preset":   str("registry: pypi, npm, crates, go, mise or github."),
				"name":     str("tool: the mise tool name. env_var: the variable name."),
				"value":    str("tool: the version. env_var: a non-secret value."),
				"command":  str("setup_step: an idempotent command that runs on every new or restored sandbox."),
				"purpose":  str("Why you ask. A person reads it when the request needs a decision."),
			},
		},
	}}
}

type itemOut struct {
	Subject    string `json:"subject"`
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	Detail     string `json:"detail,omitempty"`
	ApprovalID string `json:"approval_id,omitempty"`
}

type reply struct {
	Results []itemOut `json:"results"`
	Note    string    `json:"note,omitempty"`
}

func fail(text string) mcpgateway.BuiltinResult {
	return mcpgateway.BuiltinResult{Result: &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}}
}

// Call implements [mcpgateway.Builtin]. It opens no credential.
func (t *Target) Call(ctx context.Context, _ mcpgateway.ScrubbedSource, _ gateway.MCPTarget, agent gateway.AgentRef, tool string, raw json.RawMessage) mcpgateway.BuiltinResult {
	if tool != ToolRequest {
		return fail("refused: unknown tool")
	}
	// The shape is checked here too, so a bad call never leaves the gateway.
	if _, err := agentenv.ParseToolArgs(raw); err != nil {
		return fail("refused: " + err.Error())
	}
	items, err := t.r.Request(ctx, agent.Org, agent.Name, raw)
	var ref *environmentroute.Refused
	switch {
	case errors.As(err, &ref):
		return fail("refused: " + ref.Message)
	case err != nil:
		return fail("the environment service did not answer; try again later")
	}
	out := reply{Results: make([]itemOut, 0, len(items))}
	pending := false
	for _, it := range items {
		x := itemOut{Subject: it.Subject, Status: string(it.Status), Reason: string(it.Reason), Detail: it.Detail}
		if it.ApprovalID.Valid {
			x.ApprovalID = it.ApprovalID.String()
		}
		pending = pending || it.Status == agentenv.StatusPending
		out.Results = append(out.Results, x)
	}
	if pending {
		out.Note = "A person decides the pending requests. Your run pauses now and resumes with the decision. Do not retry or work around them."
	}
	b, err := json.Marshal(out)
	if err != nil {
		return fail(fmt.Sprint("internal error"))
	}
	return mcpgateway.BuiltinResult{Result: &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}}
}
