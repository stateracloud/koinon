// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/gateway"
)

// SetScrubClock sets the clock of s, for specs of Retain.
func SetScrubClock(s *CredentialScrub, now func() time.Time) { s.now = now }

// ScrubRebuilds is how often s built the matcher of all orgs.
func ScrubRebuilds(s *CredentialScrub) int64 { return s.allBuilds.Load() }

// ScrubTouch and ScrubEvict are the fast-path open and the locked removal of one value time.
func ScrubTouch(t *atomic.Int64, now int64) bool { return touch(t, now) }

func ScrubEvict(t *atomic.Int64, at int64) bool { return evict(t, at) }

// UseScrubMetrics sets the counters and the logger of s, as New does.
func UseScrubMetrics(s *CredentialScrub, m *Metrics, log *slog.Logger) { s.use(m, log) }

// AddFor records values for org by value, as an opener of a by-value kind does. Specs of the value set use it.
func (s *CredentialScrub) AddFor(org string, values ...string) { s.addFor(org, values...) }

// Add records values for no org by value.
func (s *CredentialScrub) Add(values ...string) { s.addFor("", values...) }

// LimitTransport wraps base with the bound on an upstream reply, as connect does.
func LimitTransport(base http.RoundTripper, max int64, onLimit func()) http.RoundTripper {
	return &limitTransport{base: base, max: max, onLimit: onLimit}
}

// NewReplyHold returns the keep and end of one replyHold, for specs of the release order.
func NewReplyHold() (keep func(release func()), end func()) {
	h := &replyHold{}
	return h.keep, h.end
}

// ProgressCalls is the count of upstream calls in flight that forward progress to an agent (#1744).
func ProgressCalls(g *Gateway) int { return g.progress.len() }

// NewStreamWriter wraps w with the write bound of a streamed reply: bound for each write, total for all of them.
// onCut runs when a deadline cut a write.
func NewStreamWriter(w http.ResponseWriter, bound, total time.Duration, m *Metrics, onCut func()) http.ResponseWriter {
	rw := newReplyWriter(w, bound, m, slog.New(slog.DiscardHandler))
	rw.stream(total, onCut)
	return rw
}

// CallNamedTool serves a call of the call_tool tool for agent (#1919), as a tools/call request for call_tool with
// args as its arguments.
func CallNamedTool(ctx context.Context, g *Gateway, agent gateway.AgentRef, args json.RawMessage) *mcp.CallToolResult {
	return g.serveCallTool(ctx, agent, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: CallToolName, Arguments: args}})
}

// SearchIndex builds the search index of tools and gives the names of the best matches of query, best first.
func SearchIndex(tools []*mcp.Tool, query string, limit int) []string {
	out := []string{}
	for _, t := range newToolIndex(tools).search(query, limit) {
		out = append(out, t.Name)
	}
	return out
}

// Words gives the words that the search index takes from text: lower case, plurals folded, stop words left out.
func Words(text string) []string { return words(text) }

// SearchTools runs the search_tools handler for agent, as the served tool runs it (#1918).
func SearchTools(ctx context.Context, g *Gateway, agent gateway.AgentRef, args json.RawMessage) (*mcp.CallToolResult, int) {
	return g.searchTools(ctx, agent, args)
}

// SearchLimits are the default, the least and the most matches of one search.
func SearchLimits() [3]int { return [3]int{searchLimitDefault, searchLimitMin, searchLimitMax} }

// InsufficientScope exposes the check of a 403 answer for the bearer error insufficient_scope.
func InsufficientScope(resp *http.Response) bool { return insufficientScope(resp) }

// CallKey is the hash of one call of a write record.
func CallKey(agent gateway.AgentRef, target, tool string, args json.RawMessage) (string, error) {
	return callKey(agent, target, tool, args)
}
