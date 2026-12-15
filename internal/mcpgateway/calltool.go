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

// serveCall serves one tool call of agent, as tools/call and call_tool serve it: call runs the chain and takes
// the slot of the cap on calls in flight (issue 1359), and serveCall frees that slot once the reply is written,
// writes the progress of a call with a progress token before its reply, and scrubs the result.
func (g *Gateway) serveCall(ctx context.Context, agent gateway.AgentRef, req *mcp.CallToolRequest, call func(context.Context, *func()) *mcp.CallToolResult) *mcp.CallToolResult {
	// The slot is held until the reply is written to the agent: the chain takes it after the guard's call check
	// and hands its release back, and the request's handler runs it after the SDK wrote the reply (or the write
	// bound cut it).
	var slot func()
	defer func() {
		if slot != nil {
			releaseAfterReply(ctx, slot)
		}
	}()
	// A call with a progress token has an event stream (Handler). Its progress is written before its reply: the
	// sink's queue is written when the call returns, before the SDK writes the reply.
	if pr, ok := ctx.Value(progressKey{}).(progressRequest); ok {
		if ss, ok := req.GetSession().(*mcp.ServerSession); ok && ss != nil {
			// The SDK does not end a handler when its request ends. A streamed reply that the agent left, or that
			// the write bound cut, ends the call here, and the call frees its slot.
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(pr.req, cancel)()
			sink := newProgressSink(ctx, ss, pr.token, agent.Org, g.o.Scrub, g.o.Metrics)
			defer sink.close()
			ctx = context.WithValue(ctx, progressSinkKey{}, sink)
		}
	}
	return g.o.Scrub.Result(agent.Org, call(ctx, &slot))
}

// serveCallTool serves a call of the call_tool tool: req is the tools/call request whose arguments name the
// real tool. It is the whole call: it writes no audit row of its own and takes no slot of its own, only the call
// of the named tool does.
func (g *Gateway) serveCallTool(ctx context.Context, agent gateway.AgentRef, req *mcp.CallToolRequest) *mcp.CallToolResult {
	var args json.RawMessage
	if req.Params != nil {
		args = req.Params.Arguments
	}
	return g.serveCall(ctx, agent, req, func(ctx context.Context, slot *func()) *mcp.CallToolResult {
		return g.callNamedTool(ctx, agent, args, slot)
	})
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

// parseCallArgs reads the arguments of call_tool: one object whose keys are "name" and "arguments", each at most
// once and in exactly that case, a name that is text, and nothing after the object.
func parseCallArgs(raw json.RawMessage) (callArgs, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return callArgs{}, false
	}
	var (
		a    callArgs
		seen = map[string]bool{}
	)
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return callArgs{}, false
		}
		key, _ := t.(string)
		if (key != "name" && key != "arguments") || seen[key] {
			return callArgs{}, false
		}
		seen[key] = true
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return callArgs{}, false
		}
		if key == "arguments" {
			a.Arguments = v
		} else if err := json.Unmarshal(v, &a.Name); err != nil {
			return callArgs{}, false
		}
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return callArgs{}, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return callArgs{}, false
	}
	return a, true
}
