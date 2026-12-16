// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/gateway"
)

// guardTransport wraps an upstream transport so the guard sees every raw JSON-RPC message of the
// connection (ADR 0097 decision 5). It is the pattern of the SDK's LoggingTransport, with a verdict.
type guardTransport struct {
	inner   mcp.Transport
	guard   Guard
	target  string
	org     string
	cred    string        // the credential kind, for Message.Credential
	timeout time.Duration // bounds the guard on each inbound message (Options.CallTimeout)
	log     *slog.Logger
	metrics *Metrics
	agent   gateway.AgentRef
	// progress gets the progress notifications the guard lets through (#1744). Nil drops them.
	progress *progressRoutes

	conn atomic.Pointer[guardConn] // the connection Connect made, for the liveness check
}

// dead reports that the connection is known to be lost, so a call is not sent on it.
func (t *guardTransport) dead() bool {
	c := t.conn.Load()
	return c != nil && c.lost.Load()
}

// Connect implements mcp.Transport.
func (t *guardTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	inner, err := t.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	c := &guardConn{
		inner: inner, guard: t.guard, target: t.target, org: t.org, cred: t.cred, agent: t.agent,
		timeout: t.timeout, log: t.log, metrics: t.metrics, progress: t.progress,
		in: make(chan readResult, 16), done: make(chan struct{}), pending: map[string]pendingCall{}, owed: map[string]*owedEntry{},
		notesWake: make(chan struct{}),
		workers:   make(chan struct{}, maxInboundWorkers), notes: make(chan jsonrpc.Message, maxQueuedNotes),
	}
	t.conn.Store(c)
	// The connect context may end when Connect returns; the pump lives as long as the connection.
	c.life, c.stop = context.WithCancel(context.WithoutCancel(ctx))
	go c.pump()
	go c.noteLoop()
	return c, nil
}

type readResult struct {
	msg jsonrpc.Message
	err error
}

// guardConn is the guarded connection. A goroutine reads the inner connection, so refusals can
// answer a call without a read from the inner connection.
type guardConn struct {
	inner    mcp.Connection
	guard    Guard
	target   string
	org      string
	cred     string
	timeout  time.Duration
	log      *slog.Logger
	metrics  *Metrics
	agent    gateway.AgentRef
	progress *progressRoutes

	life context.Context //nolint:containedctx // the lifetime of the connection, not of a call
	stop context.CancelFunc

	in   chan readResult
	done chan struct{}
	once sync.Once

	lost    atomic.Bool   // the read side failed or the connection closed
	workers chan struct{} // admission for the goroutines that handle responses and server requests
	notes   chan jsonrpc.Message
	wg      sync.WaitGroup // the workers in flight, so a read error never overtakes a response

	mu      sync.Mutex
	pending map[string]pendingCall // request ID -> the call the gateway sent
	owed    map[string]*owedEntry  // server requests the SDK has not yet answered

	// A response does not overtake a notification that the target sent before it: a progress notification of a
	// call must reach the SDK before the call's result (#1744). notesIn counts the notifications the pump read
	// (only the pump writes it); notesOut those the note loop is done with.
	notesIn   uint64
	nmu       sync.Mutex
	notesOut  uint64
	notesWake chan struct{} // closed and replaced at each notesOut step
}

// owedEntry is one server request the SDK has not yet answered. Its timer and its reply hold the
// pointer, so a timer of an old request cannot remove a newer entry that reuses the ID.
type owedEntry struct {
	writing bool // the reply is being written
}

// pendingCall is a call the gateway sent: its method and the context of the call, which its
// response is judged under.
type pendingCall struct {
	method string
	tool   string          // the tool of a tools/call
	ctx    context.Context //nolint:containedctx // the call's own context, kept until its response
}

const (
	maxInboundWorkers = 64
	maxQueuedNotes    = 64
	// unsolicitedTimeout bounds the guard on an inbound message when the connection has no call limit
	// (a connection built without Options.CallTimeout).
	unsolicitedTimeout = 30 * time.Second
	// lateResponseGrace is how long a response to a call that gave up is still judged.
	lateResponseGrace = 30 * time.Second
)

// limit is the time the guard has for one inbound message or one reply: the call limit of the gateway
// (Options.CallTimeout), because the guard may hold a message for a person's approval.
func (c *guardConn) limit() time.Duration {
	if c.timeout > 0 {
		return c.timeout
	}
	return unsolicitedTimeout
}

// SessionID implements mcp.Connection.
func (c *guardConn) SessionID() string { return c.inner.SessionID() }

// Read implements mcp.Connection.
func (c *guardConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	select {
	case r := <-c.in:
		return r.msg, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, errors.New("mcpgateway: upstream connection closed")
	}
}

// Close implements mcp.Connection.
func (c *guardConn) Close() error {
	c.once.Do(func() { c.lost.Store(true); close(c.done); c.stop() })
	return c.inner.Close()
}

// toolOf is the tool name of a tools/call request, and "" for any other message.
func toolOf(m *jsonrpc.Request) string {
	if m.Method != "tools/call" {
		return ""
	}
	var p struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return ""
	}
	return p.Name
}

func idKey(id jsonrpc.ID) string {
	b, _ := json.Marshal(id.Raw())
	return string(b)
}

func (c *guardConn) deliver(r readResult) {
	select {
	case c.in <- r:
	case <-c.done:
	}
}

// errorResponse is the JSON-RPC error that stands in for a refused result.
func errorResponse(id jsonrpc.ID, code int64, text string) *jsonrpc.Response {
	return &jsonrpc.Response{ID: id, Error: &jsonrpc.Error{Code: code, Message: text}}
}

// refusedCode is the JSON-RPC error code of a message the gateway refuses. It lies in the
// implementation-defined server range.
const refusedCode = -32001

// guardMark records, for one call, a refusal that the gateway's own guard made. Only a marked call is a guard
// refusal: the same code in an answer of the target, on any path, is an upstream error.
//
// unsent says that the guard refused the request itself, before it went to the target: the target did not run the
// call (#1899). A refusal of the target's answer leaves it unset.
type guardMark struct{ refused, unsent atomic.Bool }

type guardMarkKey struct{}

// withGuardMark returns ctx with a new mark, and the mark.
func withGuardMark(ctx context.Context) (context.Context, *guardMark) {
	m := &guardMark{}
	return context.WithValue(ctx, guardMarkKey{}, m), m
}

// markRefused sets the mark of the call of ctx, if it has one. unsent says that the refused request was not sent.
func markRefused(ctx context.Context, unsent bool) {
	if ctx == nil {
		return
	}
	if m, ok := ctx.Value(guardMarkKey{}).(*guardMark); ok {
		m.refused.Store(true)
		if unsent {
			m.unsent.Store(true)
		}
	}
}

// refusedResponse is the guard's own refusal of a request of method. It marks the call of ctx when the request
// is one whose refusal ends that call: its tools/call, or the initialize of the session it connects. Other
// requests can share the call's context (a probe of the SDK, a list); they do not mark it.
// unsent says that the request itself was refused, so it did not go to the target.
func refusedResponse(ctx context.Context, method string, id jsonrpc.ID, reason string, unsent bool) *jsonrpc.Response {
	if method == "tools/call" || method == "initialize" {
		markRefused(ctx, unsent)
	}
	return errorResponse(id, refusedCode, reason)
}

func (c *guardConn) message(dir Direction, kind Kind, method string, msg jsonrpc.Message) Message {
	raw, _ := jsonrpc.EncodeMessage(msg)
	return Message{Target: c.target, Org: c.org, Credential: c.cred, Agent: c.agent, Dir: dir, Kind: kind, Method: method, Raw: raw}
}

func (c *guardConn) violation(ctx context.Context, m Message, v Violation) {
	if r, ok := c.guard.(ViolationReporter); ok {
		r.Violation(ctx, m, v)
	}
}

// Write implements mcp.Connection: the gateway sends msg to the target.
func (c *guardConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	switch m := msg.(type) {
	case *jsonrpc.Request:
		kind := KindNotification
		if m.ID.IsValid() {
			kind = KindRequest
		}
		v := Verdict{}
		gm := c.message(ToUpstream, kind, m.Method, m)
		gm.Tool = toolOf(m)
		switch {
		case !slices.Contains(UpstreamRequests, m.Method):
			v = Verdict{Refuse: true, Reason: "refused: the method " + m.Method + " is not allowed"}
			// The guard still sees the message it refuses on this side.
			_ = c.guard.Inspect(ctx, gm)
		default:
			v = c.guard.Inspect(ctx, gm)
		}
		if v.Refuse {
			if kind == KindRequest {
				c.deliver(readResult{msg: refusedResponse(ctx, m.Method, m.ID, v.Reason, true)})
			}
			return nil
		}
		c.track(ctx, m, kind)
		err := c.inner.Write(ctx, msg)
		if err != nil && kind == KindRequest {
			markNotHandled(ctx, err)
		}
		return err
	case *jsonrpc.Response:
		kind := KindResult
		if m.Error != nil {
			kind = KindError
		}
		// The request keeps its place in the bound until the reply write ends. The timer cannot
		// release it while the write runs.
		ok := idKey(m.ID)
		c.mu.Lock()
		held := c.owed[ok]
		if held != nil {
			held.writing = true
		}
		c.mu.Unlock()
		if held != nil {
			// Only a request that was owed leaves the bound, and only its own entry: a late reply to a
			// request the timer already released must not remove a newer request that reuses the ID.
			defer func() {
				c.mu.Lock()
				if c.owed[ok] == held {
					delete(c.owed, ok)
				}
				c.mu.Unlock()
			}()
		}
		// The SDK writes the reply with a context that has no deadline: a target that stalls the
		// reply must not hold the connection.
		wctx, cancel := context.WithTimeout(ctx, c.limit())
		defer cancel()
		if v := c.guard.Inspect(wctx, c.message(ToUpstream, kind, "", m)); v.Refuse {
			return c.inner.Write(wctx, errorResponse(m.ID, refusedCode, v.Reason))
		}
		return c.inner.Write(wctx, msg)
	}
	return c.inner.Write(ctx, msg)
}

// track keeps the pending map right: a call adds its ID, a cancellation removes it, so a call that
// the target never answers does not stay in the map.
func (c *guardConn) track(ctx context.Context, m *jsonrpc.Request, kind Kind) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case kind == KindRequest:
		k := idKey(m.ID)
		c.pending[k] = pendingCall{method: m.Method, tool: toolOf(m), ctx: ctx}
		// The entry must not outlive a caller that gave up, whether or not a cancellation reaches
		// the target. A late response is still judged for a short grace time, then the entry goes.
		context.AfterFunc(ctx, func() {
			time.AfterFunc(lateResponseGrace, func() {
				c.mu.Lock()
				if cur, ok := c.pending[k]; ok && cur.ctx == ctx {
					delete(c.pending, k)
				}
				c.mu.Unlock()
			})
		})
	case m.Method == "notifications/cancelled":
		var p struct {
			RequestID any `json:"requestId"`
		}
		if json.Unmarshal(m.Params, &p) == nil && p.RequestID != nil {
			if id, err := jsonrpc.MakeID(p.RequestID); err == nil {
				delete(c.pending, idKey(id))
			}
		}
	}
}

// pump reads the target and applies the guard to each message before the SDK sees it.
func (c *guardConn) pump() {
	ctx := c.life
	for {
		msg, err := c.inner.Read(ctx)
		if err != nil {
			c.lost.Store(true)
			// Deliver what is in flight first: a read error must not overtake a response already read.
			go func() {
				c.wg.Wait()
				c.deliver(readResult{err: err})
			}()
			return
		}
		// The guard may block (an ask held for a person), so the reader never runs it. A notification
		// goes to one queue, which keeps its order. A response to a tools/call of the gateway always gets a
		// goroutine: there is at most one per call in flight, and the call caps bound those (#1858).
		// Any other response or a server request gets a goroutine from a bounded set; when the set is
		// full the message fails closed.
		if m, ok := msg.(*jsonrpc.Request); ok && !m.ID.IsValid() {
			c.enqueueNote(msg)
			continue
		}
		notesBefore := c.notesIn
		p := c.claim(msg)
		if p.method == "tools/call" {
			c.wg.Add(1)
			go func() {
				defer c.wg.Done()
				c.handle(msg, notesBefore, p)
			}()
			continue
		}
		select {
		case c.workers <- struct{}{}:
			c.wg.Add(1)
			go func() {
				defer func() { <-c.workers; c.wg.Done() }()
				c.handle(msg, notesBefore, p)
			}()
		default:
			if err := c.overloaded(msg); err != nil {
				// A response has no room: the connection ends. Calls in flight finish first, then
				// every later call fails at once and the pool replaces the session.
				c.lost.Store(true)
				go func() {
					c.wg.Wait()
					c.deliver(readResult{err: err})
				}()
				return
			}
		}
	}
}

// enqueueNote queues a notification for inspection. A full queue drops it: the drop is counted and
// logged with fixed fields only (ADR 0023), no method, org or agent.
func (c *guardConn) enqueueNote(msg jsonrpc.Message) {
	select {
	case c.notes <- msg:
		c.notesIn++
	default:
		c.metrics.noteDropped()
		if c.log != nil {
			c.log.Warn("mcp notification dropped", "reason", "queue_full")
		}
	}
}

// handle runs the guard on a response or a server request and passes the result on. A response first waits until
// the note loop is done with the notesBefore notifications read before it, so the guard judges the messages of a
// call in the order of the wire: a progress notification before the result that closes the call (#1744). The wait
// and the guard share the one bound of the response's context, and the wait ends when the connection does.
func (c *guardConn) handle(msg jsonrpc.Message, notesBefore uint64, p pendingCall) {
	ctx, cancel := c.contextFor(p)
	defer cancel()
	if _, isResp := msg.(*jsonrpc.Response); isResp {
		c.waitNotes(ctx, notesBefore)
	}
	if out, ok := c.inbound(ctx, msg, p); ok {
		c.deliver(readResult{msg: out})
	}
}

// waitNotes waits until the note loop is done with n notifications, or ctx ends.
func (c *guardConn) waitNotes(ctx context.Context, n uint64) {
	for {
		c.nmu.Lock()
		if c.notesOut >= n {
			c.nmu.Unlock()
			return
		}
		wake := c.notesWake
		c.nmu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return
		case <-c.done:
			return
		}
	}
}

// noteDone records that the note loop is done with one more notification.
func (c *guardConn) noteDone() {
	c.nmu.Lock()
	c.notesOut++
	close(c.notesWake)
	c.notesWake = make(chan struct{})
	c.nmu.Unlock()
}

// claim takes the pending record of a response to a request of the gateway, once: a second response
// with the same ID answers no request. It returns the zero record for any other message.
func (c *guardConn) claim(msg jsonrpc.Message) pendingCall {
	m, ok := msg.(*jsonrpc.Response)
	if !ok {
		return pendingCall{}
	}
	k := idKey(m.ID)
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.pending[k]
	delete(c.pending, k)
	return p
}

// contextFor returns the context a message is judged under: the call's own context for a response
// to a call of the gateway, a bounded one for anything that answers no call of ours.
func (c *guardConn) contextFor(p pendingCall) (context.Context, context.CancelFunc) {
	if p.ctx != nil {
		// The values of the call (trace, agent) stay; its cancellation does not, so a late
		// response is still judged and reported.
		return context.WithTimeout(context.WithoutCancel(p.ctx), c.limit())
	}
	return context.WithTimeout(c.life, c.limit())
}

// overloaded handles a message the connection has no room to inspect. A server request is dropped:
// the target times out, and a write here would let a hostile target make the gateway open one
// outbound request per message. A response cannot be dropped, because its call would wait to its
// deadline: it returns an error that ends the connection.
func (c *guardConn) overloaded(msg jsonrpc.Message) error {
	m, ok := msg.(*jsonrpc.Response)
	if !ok {
		return nil
	}
	c.mu.Lock()
	delete(c.pending, idKey(m.ID))
	c.mu.Unlock()
	return errors.New("mcpgateway: the target sent more replies than the gateway can inspect")
}

// noteLoop inspects notifications one at a time, in the order they came.
func (c *guardConn) noteLoop() {
	for {
		select {
		case msg := <-c.notes:
			ctx, cancel := context.WithTimeout(c.life, c.limit())
			if out, ok := c.inbound(ctx, msg, pendingCall{}); ok {
				c.deliver(readResult{msg: out})
			}
			cancel()
			c.noteDone()
		case <-c.done:
			return
		}
	}
}

// inbound returns the message to hand to the SDK, or false when the message stops here.
func (c *guardConn) inbound(ctx context.Context, msg jsonrpc.Message, p pendingCall) (jsonrpc.Message, bool) {
	switch m := msg.(type) {
	case *jsonrpc.Request:
		if !m.ID.IsValid() {
			if m.Method == "notifications/progress" {
				// The gateway forwards progress itself, to the agent call whose token it carries; the SDK client
				// has no use for it.
				c.progressNote(ctx, m)
				return nil, false
			}
			v := c.guard.Inspect(ctx, c.message(FromUpstream, KindNotification, m.Method, m))
			if v.Refuse || !slices.Contains(UpstreamPushes, m.Method) {
				return nil, false
			}
			return m, true
		}
		return c.serverRequest(ctx, m)
	case *jsonrpc.Response:
		method := p.method
		kind := KindResult
		if m.Error != nil {
			kind = KindError
		}
		gm := c.message(FromUpstream, kind, method, m)
		gm.Tool = p.tool
		if kind == KindResult && isInputRequired(m.Result) {
			c.violation(ctx, gm, ViolationInputRequired)
			_ = c.guard.Inspect(ctx, gm)
			return refusedResponse(p.ctx, p.method, m.ID, "refused: the server asked for input, which the gateway does not offer", false), true
		}
		if v := c.guard.Inspect(ctx, gm); v.Refuse {
			return refusedResponse(p.ctx, p.method, m.ID, v.Reason, false), true
		}
		var we *jsonrpc.Error
		if errors.As(m.Error, &we) && we.Code == refusedCode {
			// Only the gateway makes this code. A target must not forge a guard refusal.
			return errorResponse(m.ID, jsonrpc.CodeInternalError, "upstream error"), true
		}
		return m, true
	}
	return msg, true
}

// progressNote hands one progress notification to the agent call whose token it carries (#1744). The guard
// judges every one; it gets the tool of the call only for a notification that goes to the agent, so it sets
// the call's legs for those only. A notification with no call, or over its call's rate, goes nowhere; route or
// admit counted it. One that the guard refuses goes nowhere either, and is counted here.
func (c *guardConn) progressNote(ctx context.Context, m *jsonrpc.Request) {
	gm := c.message(FromUpstream, KindNotification, m.Method, m)
	var (
		r  progressRoute
		n  *mcp.ProgressNotificationParams
		ok bool
	)
	if c.progress != nil {
		r, n, ok = c.progress.route(c, m.Params, c.metrics)
	}
	if ok && r.sink.admit() {
		gm.Tool = r.tool
	}
	v := c.guard.Inspect(ctx, gm)
	if gm.Tool == "" {
		return
	}
	if v.Refuse {
		c.metrics.progressDropped(progressDropGuard)
		return
	}
	r.sink.offer(n)
}

// serverRequest handles a request the target sent. The gateway advertised no sampling and no
// elicitation, so those are refused here, with a violation for the guard (ADR 0097 decision 5).
func (c *guardConn) serverRequest(ctx context.Context, m *jsonrpc.Request) (jsonrpc.Message, bool) {
	gm := c.message(FromUpstream, KindRequest, m.Method, m)
	refuse := func(code int64, text string, viol Violation) (jsonrpc.Message, bool) {
		if viol != "" {
			c.violation(ctx, gm, viol)
		}
		_ = c.guard.Inspect(ctx, gm)
		_ = c.inner.Write(ctx, errorResponse(m.ID, code, text))
		return nil, false
	}
	switch m.Method {
	case "sampling/createMessage":
		return refuse(jsonrpc.CodeMethodNotFound, "refused: the gateway offers no sampling", ViolationSampling)
	case "elicitation/create":
		return refuse(jsonrpc.CodeMethodNotFound, "refused: the gateway offers no elicitation", ViolationElicitation)
	case "ping", "roots/list":
		if v := c.guard.Inspect(ctx, gm); v.Refuse {
			return refuse(refusedCode, v.Reason, "")
		}
		// The SDK writes the reply later. Until it does, the request counts against a bound, so a
		// target cannot pile up unanswered requests; the count drops at the reply or at a timeout.
		k := idKey(m.ID)
		c.mu.Lock()
		if len(c.owed) >= maxInboundWorkers {
			c.mu.Unlock()
			return refuse(refusedCode, "refused: too many requests wait for a reply", "")
		}
		e := &owedEntry{}
		c.owed[k] = e
		c.mu.Unlock()
		time.AfterFunc(c.limit(), func() {
			c.mu.Lock()
			// Only this request's own entry: a newer request may reuse the ID.
			if cur := c.owed[k]; cur == e && !e.writing {
				delete(c.owed, k)
			}
			c.mu.Unlock()
		})
		return m, true
	}
	return refuse(jsonrpc.CodeMethodNotFound, "refused: the method "+m.Method+" is not allowed", ViolationUnknownRequest)
}

// isInputRequired reports a result of MCP 2026-07-28 multi round-trip requests that asks the
// client for more input (resultType "input_required").
func isInputRequired(result json.RawMessage) bool {
	var r struct {
		ResultType string `json:"resultType"`
	}
	return json.Unmarshal(result, &r) == nil && r.ResultType == "input_required"
}
