// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/gateway/credkind"
	"github.com/stateracloud/koinon/internal/tracing/scrub"
)

// Progress notifications of a tool call (#1744, ADR 0097 amendment 2026-12-10). A tools/call whose _meta carries a
// progressToken gets a text/event-stream reply; every other request gets the one JSON reply of before. The gateway
// sends its own token upstream, because an upstream session is shared by the calls of one agent on one target, and
// it gives each progress notification of the call back to the agent with the agent's token.
const (
	// progressBurst and progressRate bound the progress notifications of one call: a burst of progressBurst,
	// then progressRate a second. The rest is dropped and counted. A progress bar needs no more.
	progressBurst = 10
	progressRate  = 10
	// maxProgressMessage bounds the message of one progress notification to the agent, in bytes, after the scrub.
	// A longer message is cut on a UTF-8 boundary. With progressBurst it bounds the memory of the queue of a call.
	maxProgressMessage = 1 << 10
	// maxProgressToken bounds the agent's token, as JSON. A longer token is no request for progress.
	maxProgressToken = 256
)

// The reason label values of Metrics.ProgressDropped (ADR 0023: a fixed set).
const (
	progressDropRate   = "rate"    // over the rate limit of its call
	progressDropQueue  = "queue"   // the agent did not take the earlier notifications of its call in time
	progressDropNoCall = "no_call" // no call in flight on the session has the notification's token
	progressDropGuard  = "guard"   // the guard refused the notification
)

// progressKey carries the progressRequest of a streamed request.
type progressKey struct{}

// progressRequest is a tools/call that asked for progress: the agent's token, as raw JSON, and the context of the
// HTTP request, which ends when the agent leaves or the write bound cuts the reply.
type progressRequest struct {
	token json.RawMessage
	req   context.Context //nolint:containedctx // read through the SDK, which keeps values but not cancellation
}

// peekProgress reads the body of a JSON POST and reports the progress token of a single tools/call request, as raw
// JSON. It puts the body back, so the SDK reads it whole. Any other request, a body over the SDK's limit, a batch,
// any other method, and a token that is not a string or an integer are no request for progress: they get the JSON
// reply. A body that does not hold the word progressToken is not decoded.
func peekProgress(r *http.Request) (json.RawMessage, bool) {
	if r.Method != http.MethodPost || r.Body == nil {
		return nil, false
	}
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		return nil, false
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, mcp.DefaultMaxRequestBodyBytes+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(buf), r.Body), r.Body}
	if err != nil || len(buf) > mcp.DefaultMaxRequestBodyBytes || !bytes.Contains(buf, []byte("progressToken")) {
		return nil, false
	}
	var m struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
		Params struct {
			Meta struct {
				ProgressToken json.RawMessage `json:"progressToken"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if json.Unmarshal(buf, &m) != nil || m.Method != "tools/call" || len(m.ID) == 0 || string(m.ID) == "null" {
		return nil, false
	}
	tok := m.Params.Meta.ProgressToken
	if len(tok) == 0 || len(tok) > maxProgressToken || !validProgressToken(tok) {
		return nil, false
	}
	return tok, true
}

// validProgressToken reports a JSON string or a JSON integer, the two forms MCP allows for a progress token.
func validProgressToken(tok json.RawMessage) bool {
	if tok[0] == '"' {
		var s string
		return json.Unmarshal(tok, &s) == nil
	}
	var n json.Number
	if json.Unmarshal(tok, &n) != nil {
		return false
	}
	_, err := n.Int64()
	return err == nil
}

// progressRoutes maps the gateway's own token of each upstream call that asked for progress to the sink of the
// agent's call. A notification counts only on the upstream connection that its call uses, so a target cannot
// reach the call of another session, even with a token it learned.
type progressRoutes struct {
	mu sync.Mutex
	m  map[string]progressRoute
}

type progressRoute struct {
	conn *guardConn
	sink *progressSink
	tool string // the tool of the call, for the guard
}

// add routes the progress of one upstream call of tool on conn to sink. It returns the token to send upstream
// and the func that removes the route when the call ends.
func (p *progressRoutes) add(conn *guardConn, sink *progressSink, tool string) (string, func()) {
	tok := "koinon-" + rand.Text()
	p.mu.Lock()
	if p.m == nil {
		p.m = map[string]progressRoute{}
	}
	p.m[tok] = progressRoute{conn: conn, sink: sink, tool: tool}
	p.mu.Unlock()
	return tok, func() {
		p.mu.Lock()
		delete(p.m, tok)
		p.mu.Unlock()
	}
}

// route finds the call of one progress notification that came on conn. A notification that does not decode, or
// whose token names no call in flight on conn, is counted and goes nowhere. The guard connection, not the SDK
// client, delivers progress, so the notification is queued before the response of its call reaches the SDK
// (waitNotes).
func (p *progressRoutes) route(conn *guardConn, params json.RawMessage, m *Metrics) (progressRoute, *mcp.ProgressNotificationParams, bool) {
	var n mcp.ProgressNotificationParams
	if json.Unmarshal(params, &n) != nil {
		m.progressDropped(progressDropNoCall)
		return progressRoute{}, nil, false
	}
	tok, _ := n.ProgressToken.(string)
	p.mu.Lock()
	r, ok := p.m[tok]
	p.mu.Unlock()
	if !ok || r.conn != conn {
		m.progressDropped(progressDropNoCall)
		return progressRoute{}, nil, false
	}
	return r, &n, true
}

// len is the count of upstream calls in flight that forward progress.
func (p *progressRoutes) len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.m)
}

type progressSinkKey struct{}

func progressSinkOf(ctx context.Context) *progressSink {
	s, _ := ctx.Value(progressSinkKey{}).(*progressSink)
	return s
}

// progressSink sends the progress of one agent call to the agent's event stream. offer limits the rate, scrubs the
// message and queues it; a goroutine of the sink writes the queue, so a slow agent never holds the upstream session.
type progressSink struct {
	ctx   context.Context //nolint:containedctx // the agent request's handler context: it names the stream that gets the notes
	ss    *mcp.ServerSession
	token json.RawMessage
	org   string
	scrub *CredentialScrub
	m     *Metrics

	mu     sync.Mutex
	tokens float64   // of the rate limit
	last   time.Time // the last refill of tokens
	closed bool
	ch     chan *mcp.ProgressNotificationParams
	done   chan struct{}
}

func newProgressSink(ctx context.Context, ss *mcp.ServerSession, token json.RawMessage, org string, scrub *CredentialScrub, m *Metrics) *progressSink {
	s := &progressSink{
		ctx: ctx, ss: ss, token: token, org: org, scrub: scrub, m: m,
		tokens: progressBurst, last: time.Now(),
		ch: make(chan *mcp.ProgressNotificationParams, progressBurst), done: make(chan struct{}),
	}
	go s.run()
	return s
}

func (s *progressSink) run() {
	defer close(s.done)
	for n := range s.ch {
		// A failed write cuts the reply (the reply write bound); the call ends then, and so does this queue.
		_ = s.ss.NotifyProgress(s.ctx, n)
	}
}

// allow takes one token of the rate limit.
func (s *progressSink) allow(now time.Time) bool {
	s.tokens = min(progressBurst, s.tokens+now.Sub(s.last).Seconds()*progressRate)
	s.last = now
	if s.tokens < 1 {
		return false
	}
	s.tokens--
	return true
}

// admit takes one notification of the call into the rate limit. It is false, and counted, for a call that ended
// or one over its rate. It runs before the guard, so a target that floods a call costs the guard no more than the
// rate.
func (s *progressSink) admit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		s.m.progressDropped(progressDropNoCall)
		return false
	}
	if !s.allow(time.Now()) {
		s.m.progressDropped(progressDropRate)
		return false
	}
	return true
}

// offer queues one upstream progress notification for the agent, after admit and the guard (guardConn). The
// agent gets the progress, the total and the scrubbed message, with its own token; the upstream _meta stays out.
func (s *progressSink) offer(n *mcp.ProgressNotificationParams) {
	out := &mcp.ProgressNotificationParams{
		ProgressToken: s.token, Progress: n.Progress, Total: n.Total,
		Message: s.scrub.progressText(s.org, n.Message),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		s.m.progressDropped(progressDropNoCall)
		return
	}
	select {
	case s.ch <- out:
	default:
		s.m.progressDropped(progressDropQueue)
	}
}

// close stops the sink and waits until the queue is written, so every queued notification goes before the reply.
func (s *progressSink) close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
	s.mu.Unlock()
	<-s.done
}

// clipUTF8 cuts s to at most n bytes, on a rune boundary.
func clipUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// progressText is the message of a progress notification that an agent of org gets: scrubbed with the values
// recorded for org and the vendor credential shapes, as Result scrubs a tool result, and cut to maxProgressMessage
// bytes. Only the start of a long message is scrubbed: maxProgressMessage bytes plus the longest value or vendor
// key, so every value or key that begins in the kept part is matched whole. A message the vendor shape mask
// cannot finish (its work budget) becomes empty.
func (s *CredentialScrub) progressText(org, in string) string {
	set := s.sets.Load().orgRedactor(org).forAgent()
	if in == "" {
		return in
	}
	longest := scrub.VendorShapeMaxLen()
	for _, v := range set.sets {
		longest = max(longest, v.MaxLen())
	}
	cut := len(in) > maxProgressMessage+longest
	if cut {
		in = clipUTF8(in, maxProgressMessage+longest)
	}
	out, ok := set.redact(in)
	if !ok {
		// The vendor shape mask could not finish: the agent gets no message rather than one that may hold a key.
		s.metrics.Load().redacted(redactAgent)
		return ""
	}
	if out != in {
		s.metrics.Load().redacted(redactAgent)
	}
	if cut {
		out = dropSplitTail(out, longest, set.shapes)
	}
	return clipUTF8(out, maxProgressMessage)
}

// dropSplitTail removes the end of a scrubbed text that was cut before the scrub, where a part of a credential that
// the cut split can remain:
//   - a recorded value: the last longest bytes. A value replaced before the split one shortens the text and can
//     pull its part into the kept bytes; a text that nothing shortened still holds the kept bytes whole.
//   - a passport, when shapes is set: the shape scrub matches a passport whose signature the cut split, but not one
//     cut before the dot after its payload, so its header and a part of its payload remain. They end the text, so
//     the text is cut where such a passport may begin ([credkind.CutPassportStart]).
func dropSplitTail(s string, longest int, shapes bool) string {
	end := max(0, len(s)-longest)
	if shapes {
		end = min(end, credkind.CutPassportStart(s))
	}
	return clipUTF8(s, end)
}
