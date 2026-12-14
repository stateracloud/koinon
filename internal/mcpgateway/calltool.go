// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/gateway"
)

// CallToolName is the name of the tool that calls a tool by its real name on a progressive surface (ADR 0132,
// amendment of 2026-12-14 for #1918, decision 4).
const CallToolName = "call_tool"

// callArgs are the arguments of call_tool: the real name of a tool (<target>_<tool>) and its arguments.
type callArgs struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// callNamedTool is the call_tool tool. It runs the chain of a direct tools/call for the tool that name names,
// with no change: the grant check, the pin recheck, the refusal of a left-out tool, the ask tier and the leak
// call check, the cap on calls in flight, the span and the audit row with the real tool name. So for one tool and
// one set of arguments, call_tool and tools/call give one result, one refusal and one audit row.
//
// Arguments that cannot be read as one object with name and arguments are a call to no tool: callTool refuses
// it and records it as tools/call records a call with no name. slot is as for callTool.
func (g *Gateway) callNamedTool(ctx context.Context, agent gateway.AgentRef, args json.RawMessage, slot *func()) *mcp.CallToolResult {
	a, ok := parseCallArgs(args)
	if !ok {
		a = callArgs{}
	}
	return g.callTool(ctx, agent, &mcp.CallToolParamsRaw{Name: a.Name, Arguments: a.Arguments}, slot)
}

// parseCallArgs reads the arguments of call_tool: one object, with no other member and nothing after it.
func parseCallArgs(raw json.RawMessage) (callArgs, bool) {
	var a callArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return callArgs{}, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return callArgs{}, false
	}
	return a, true
}
