// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"encoding/json"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/gateway"
)

// fixedTools is the tools/list of a progressive agent: search_tools and call_tool, in the order of their names
// (ADR 0132, amendment of 2026-12-14 for #1918, decision 2). A new slice each time: the SDK may change it.
func fixedTools() []*mcp.Tool {
	return []*mcp.Tool{
		{
			Name: CallToolName,
			Description: "Call a tool by its real name, as search_tools gives it. The checks and the result are " +
				"those of a direct call of the tool.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` +
				`"name":{"type":"string","description":"The real name of the tool, as search_tools gives it."},` +
				`"arguments":{"type":"object","description":"The arguments of the tool, as its input schema says."}},` +
				`"required":["name"],"additionalProperties":false}`),
		},
		{
			Name: SearchToolsName,
			Description: "Find the tools that you may call. Give words that say what the tool does. The result has " +
				"the best matches, best first, each with its real name, its description and its input schema.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` +
				`"query":{"type":"string","maxLength":500,"description":"Words that say what the tool does."},` +
				`"limit":{"type":"integer","minimum":1,"maximum":20,"default":5,"description":"The most matches to give."}},` +
				`"required":["query"],"additionalProperties":false}`),
		},
	}
}

// serveSearch serves a call of search_tools and writes its one audit row: no target, the tool search_tools and
// the number of matches (ADR 0132, amendment of 2026-12-14 for #1918, decision 3). The row never holds the
// query. A search takes no slot of the cap on calls in flight: it calls no tool, as tools/list calls none.
func (g *Gateway) serveSearch(ctx context.Context, agent gateway.AgentRef, args json.RawMessage) *mcp.CallToolResult {
	start := time.Now()
	res, n := g.searchTools(ctx, agent, args)
	row := AuditRow{Agent: agent, Tool: SearchToolsName, Outcome: OutcomeOK, CredKind: CredentialNone.String(), Matches: &n}
	if res.IsError {
		row.Outcome = OutcomeToolError
	}
	row.Duration = time.Since(start)
	// A search is a tool call of the agent: it counts with the outcome of its audit row, as tools/call does.
	g.o.Metrics.called(row.Outcome, row.Duration)
	if g.o.Audit != nil {
		if err := g.o.Audit.Record(scrubCtx(ctx, agent), row); err != nil {
			g.o.Logger.ErrorContext(scrubCtx(ctx, agent), "audit row not written", "error", errKind(err))
		}
	}
	return res
}
