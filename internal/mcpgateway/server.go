// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/failkind"
	"github.com/stateracloud/koinon/internal/tracing/semconv"
)

var (
	errDraining      = errors.New("mcpgateway: draining")
	errConfigChanged = errors.New("mcpgateway: the target config changed")
)

type agentKey struct{}

// reqKey carries the snapshot that authenticated a request, so the grants of one request come from
// the same configuration as its key.
type reqKey struct{}

// runKey carries the run ID of a request's key or actor, "" for none. The span of a tool call and the record of a
// write read it (#1899).
type runKey struct{}

// runOf is the run ID of the request in ctx, "" for none.
func runOf(ctx context.Context) string {
	run, _ := ctx.Value(runKey{}).(string)
	return run
}

// attemptKey carries the attempt mark of a request: the run's epoch that koinon-agentd put in the MCP URL of the
// harness (#1899).
type attemptKey struct{}

// attemptOf is the attempt mark of the request in ctx; ok is false when the URL has no valid mark.
func attemptOf(ctx context.Context) (int64, bool) {
	a, ok := ctx.Value(attemptKey{}).(int64)
	return a, ok
}

// parseAttempt reads the attempt mark of a request: one decimal value of gateway.MCPAttemptParam, 0 or more.
func parseAttempt(r *http.Request) (int64, bool) {
	vals := r.URL.Query()[gateway.MCPAttemptParam]
	if len(vals) != 1 {
		return 0, false
	}
	a, err := strconv.ParseInt(vals[0], 10, 64)
	if err != nil || a < 0 {
		return 0, false
	}
	return a, true
}

func (g *Gateway) snapOf(ctx context.Context) *snapshot {
	if s, ok := ctx.Value(reqKey{}).(*snapshot); ok && s != nil {
		return s
	}
	return g.snap.Load()
}

// Handler serves agents: the MCP endpoint, Streamable HTTP in the SDK's stateless mode. An agent
// authenticates with its gateway key as a bearer token. Mount it at /mcp.
//
// A tools/call whose _meta carries a progressToken gets a text/event-stream reply with the progress of its
// upstream call (#1744); every other request gets one JSON reply. The SDK sets the reply type per handler, not
// per request, so the gateway has one handler of each type and peeks at the body to choose.
//
// The write of each reply is bounded by Options.ReplyWriteTimeout: a JSON reply from its first byte to its last,
// a streamed reply for each write, and in total by both stages of the call and one write bound. A tools/call
// keeps its slot of the call caps until its reply is written or that bound cuts the connection.
//
// The SDK's DNS rebinding check is off (DisableLocalhostProtection). That check refuses a request
// that arrives on a loopback address with a Host header that names another host. It protects a
// local server that has no authentication. This handler refuses every request without a gateway
// key or an actor token before the SDK sees it, and a web page in a browser has neither. The check would
// refuse only real agents that reach the gateway through a forwarder that connects on loopback:
// Docker Desktop's host.docker.internal (the harness suite on macOS, #1720), or a proxy in the pod if
// an operator adds one.
func (g *Gateway) Handler() http.Handler {
	server := func(r *http.Request) *mcp.Server {
		agent, _ := r.Context().Value(agentKey{}).(gateway.AgentRef)
		return g.serverFor(agent)
	}
	opts := mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: true}
	jsonHandler := mcp.NewStreamableHTTPHandler(server, &opts)
	streamOpts := opts
	streamOpts.JSONResponse = false
	streamHandler := mcp.NewStreamableHTTPHandler(server, &streamOpts)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rw *replyWriter
		if g.o.ReplyWriteTimeout > 0 {
			rw = newReplyWriter(w, g.o.ReplyWriteTimeout, g.o.Metrics, g.o.Logger)
			w = rw
		}
		g.mu.Lock()
		draining := g.drain
		g.mu.Unlock()
		if draining {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		// A key is a header credential: a URL or another header that carries one is refused.
		if strings.Contains(r.URL.String(), gateway.KeyPrefix) || keyInOtherHeader(r.Header) {
			refuse(w, http.StatusForbidden, "refused: a gateway key belongs in the Authorization header only")
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			refuse(w, http.StatusUnauthorized, "refused: no gateway key")
			return
		}
		token = strings.TrimSpace(token)
		snap := g.snap.Load()
		var caller gateway.Caller
		if g.o.Actors != nil && !gateway.IsGatewayKey(token) {
			// A Substrate guest: atenet-egress put the actor JWT here (issue #1489). No fallback to a key.
			c, refusal := gateway.IdentifyCaller(g.o.Actors, token)
			if refusal != nil {
				g.o.Logger.Info("refused an MCP request: actor token", "reason", refusal.Reason, "status", refusal.Status)
				refuseActor(w, refusal)
				return
			}
			caller = c
		} else {
			key, ok := snap.authenticate(token)
			if !ok {
				refuse(w, http.StatusUnauthorized, "refused: unknown gateway key")
				return
			}
			caller = gateway.KeyCaller(key)
		}
		agent := caller.Agent
		// The agent's request headers stop here: the upstream requests are built by the SDK client, so the
		// actor JWT never goes upstream. The run ID names the span of each tool call and keys the record of a write.
		rctx := context.WithValue(context.WithValue(r.Context(), agentKey{}, agent), reqKey{}, snap)
		if caller.Run != "" {
			rctx = context.WithValue(rctx, runKey{}, caller.Run)
			// The attempt mark matters only for the writes of a run (records.go).
			if a, ok := parseAttempt(r); ok {
				rctx = context.WithValue(rctx, attemptKey{}, a)
			}
		}
		rctx = context.WithValue(rctx, callerKey{}, caller)
		// The logs, spans and audit rows of the request belong to the agent's org: they are scrubbed with the
		// credential values of that org only (#1174).
		rctx = WithScrubOrg(rctx, agent.Org)
		// The SDK returns from ServeHTTP once it has written the reply, or given up on it.
		hold := &replyHold{}
		defer hold.end()
		rctx = context.WithValue(rctx, replyHoldKey{}, hold)
		mcpHandler := jsonHandler
		if token, ok := peekProgress(r); ok {
			mcpHandler = streamHandler
			var cancel context.CancelFunc
			rctx, cancel = context.WithCancel(rctx)
			defer cancel()
			rctx = context.WithValue(rctx, progressKey{}, progressRequest{token: token, req: rctx})
			if rw != nil {
				// A cut ends the request, so the SDK stops waiting for the call and ends it.
				rw.stream(2*g.o.CallTimeout+g.o.ReplyWriteTimeout, cancel)
			}
		}
		mcpHandler.ServeHTTP(w, r.WithContext(rctx))
	})
}

func keyInOtherHeader(h http.Header) bool {
	for name, vals := range h {
		if strings.EqualFold(name, "Authorization") {
			continue
		}
		for _, v := range vals {
			if strings.Contains(v, gateway.KeyPrefix) {
				return true
			}
		}
	}
	return false
}

// refuse answers with a final refusal: the do-not-retry marker (gateway.DoNotRetry) tells a client
// not to try again.
func refuse(w http.ResponseWriter, status int, text string) {
	w.Header().Set(gateway.DoNotRetryHeader, gateway.DoNotRetryValue)
	http.Error(w, text, status)
}

// refuseActor answers an actor JWT that is not accepted. A 503 (no issuer keys) is not final.
func refuseActor(w http.ResponseWriter, r *gateway.ActorRefusal) {
	if r.Final {
		refuse(w, r.Status, r.Text)
		return
	}
	w.Header().Set("Retry-After", "5")
	http.Error(w, r.Text, r.Status)
}

// serverFor builds the server of one request. It registers no tool and no prompt: its middleware
// answers tools/list and tools/call from the agent's view of the targets, and prompts/list and
// prompts/get with the readiness prompt only (prompts.go).
func (g *Gateway) serverFor(agent gateway.AgentRef) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "koinon-gateway", Version: "0"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}, Prompts: &mcp.PromptCapabilities{}},
		Logger:       g.o.Logger,
	})
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if !slices.Contains(AgentMethods, method) {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "refused: the method " + method + " is not allowed"}
			}
			switch method {
			case "tools/list":
				if g.snapOf(ctx).progressive[agent] {
					return &mcp.ListToolsResult{Tools: fixedTools()}, nil
				}
				return g.o.Scrub.ToolList(agent.Org, g.listTools(ctx, agent)), nil
			case "tools/call":
				r, ok := req.(*mcp.CallToolRequest)
				if !ok {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "bad tools/call"}
				}
				// On a progressive surface the two fixed names win over a real tool of that name (ADR 0132,
				// amendment of 2026-12-14 for #1918, decision 6). call_tool is the whole call: it writes no row
				// and takes no slot of its own, only the call of the tool it names does.
				if r.Params != nil && g.snapOf(ctx).progressive[agent] {
					switch r.Params.Name {
					case SearchToolsName:
						return g.serveSearch(ctx, agent, r.Params.Arguments), nil
					case CallToolName:
						return g.serveCallTool(ctx, agent, r), nil
					}
				}
				// The executor's call learns a passport refusal as a JSON-RPC error (refusePassport).
				hold := &rpcErrHold{}
				res := g.serveCall(context.WithValue(ctx, rpcErrKey{}, hold), agent, r, func(ctx context.Context, slot *func()) *mcp.CallToolResult {
					return g.callTool(ctx, agent, r.Params, slot)
				})
				if hold.err != nil {
					return nil, hold.err
				}
				return res, nil
			case "prompts/list":
				return g.listPrompts(ctx, agent), nil
			case "prompts/get":
				r, ok := req.(*mcp.GetPromptRequest)
				if !ok {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "bad prompts/get"}
				}
				return g.getPrompt(ctx, agent, r.Params)
			}
			return next(ctx, method, req)
		}
	})
	return srv
}

// listTools fans out to every target the agent may use and merges the granted tools. A target that
// fails is left out: one dead server must not hide the others.
func (g *Gateway) listTools(ctx context.Context, agent gateway.AgentRef) *mcp.ListToolsResult {
	s := g.snapOf(ctx)
	out := &mcp.ListToolsResult{Tools: []*mcp.Tool{}}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for name, t := range s.targets {
		tools, all, ok := s.allowedTools(agent, name)
		if !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			lctx, cancel := context.WithTimeout(ctx, g.o.ListTimeout)
			defer cancel()
			got, err := g.targetTools(lctx, t, agent)
			if err != nil {
				g.o.Logger.WarnContext(scrubCtx(ctx, agent), "tools/list: target skipped", "target", name, "error_kind", errKind(err),
					"reason", passportReasonOf(err))
				return
			}
			// The text of each tool is the approved text, or it is left out (#1132).
			got, _, ok := g.vetted(lctx, t, agent, got)
			if !ok {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, tool := range got {
				if !all && !tools[tool.Name] {
					continue
				}
				c := *tool
				c.Name = toolName(name, tool.Name)
				out.Tools = append(out.Tools, &c)
			}
		}()
	}
	wg.Wait()
	slices.SortFunc(out.Tools, func(a, b *mcp.Tool) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (g *Gateway) targetTools(ctx context.Context, t gateway.MCPTarget, agent gateway.AgentRef) ([]*mcp.Tool, error) {
	if t.Builtin != "" {
		if b := g.o.Builtins[t.Builtin]; b != nil {
			return b.Tools(), nil
		}
		return nil, errors.New("mcpgateway: no code for the built-in target")
	}
	pass, reason := g.passport(ctx, t, PassportScopeList, "", "", "")
	if reason != "" {
		return nil, &PassportError{Reason: reason}
	}
	var lastErr error
	for range 2 {
		u, err := g.session(ctx, t, agent)
		if err != nil {
			return nil, err
		}
		var tools []*mcp.Tool
		for tool, err := range u.session.Tools(withPassport(scrubCtx(ctx, agent), pass), nil) {
			if err != nil {
				lastErr = err
				break
			}
			tools = append(tools, tool)
			lastErr = nil
		}
		if lastErr == nil {
			u.release()
			// A target can quote the credential it was sent in a tool's text. The list is scrubbed with the
			// values of the org as it enters, so the tool-list check, the pin hash, the prober and the agent
			// see one text (#1174). The guard's message inspection on the wire still sees the raw list: it must,
			// to judge it.
			return g.o.Scrub.Tools(agent.Org, tools), nil
		}
		u.release()
		if signInErrorOf(lastErr) != nil {
			// The sign-in cannot be used: a second session would send the same requests again (ADR 0096,
			// amendment of 2026-12-14, item 7). The session itself is not lost.
			return nil, lastErr
		}
		if ctx.Err() == nil {
			g.evict(u)
		}
	}
	return nil, lastErr
}

// scrubCtx marks ctx with the org of agent, unless it is marked already: its logs and spans are scrubbed with
// the values of that org.
func scrubCtx(ctx context.Context, agent gateway.AgentRef) context.Context {
	if _, ok := scrubOrgOf(ctx); ok {
		return ctx
	}
	return WithScrubOrg(ctx, agent.Org)
}

// errKind is the loggable form of an upstream error: a kind from a fixed set (issue #1840), never its text,
// which can hold a URL with a token. A reply over the size limit and a JSON-RPC error of the target are kinds of
// the MCP path; package failkind gives the others. The kinds of the transport come first: the Go SDK wraps a
// transport failure together with its own JSON-RPC error "rejected by transport", which is not the target's.
func errKind(err error) failkind.Kind {
	if k := failkind.Of(err); k != failkind.Other {
		return k
	}
	if errors.Is(err, ErrResponseTooLarge) {
		return failkind.TooLarge
	}
	if targetRPCError(err) {
		return failkind.JSONRPC
	}
	return failkind.Other
}

// sdkRejected is the code of the Go SDK's own error for a message that its transport did not deliver
// (jsonrpc2.ErrRejected, an internal package of the SDK).
const sdkRejected = -32005

// targetRPCError reports whether the chain of err holds a JSON-RPC error that is not the SDK's own rejection. It
// walks the whole tree itself: errors.As stops at the first *jsonrpc.Error, which can be the rejection.
func targetRPCError(err error) bool {
	if je, ok := err.(*jsonrpc.Error); ok && je.Code != sdkRejected { //nolint:errorlint // the walk below unwraps
		return true
	}
	switch u := err.(type) { //nolint:errorlint // a walk of the tree, one link at a time
	case interface{ Unwrap() error }:
		if next := u.Unwrap(); next != nil {
			return targetRPCError(next)
		}
	case interface{ Unwrap() []error }:
		for _, next := range u.Unwrap() {
			if targetRPCError(next) {
				return true
			}
		}
	}
	return false
}

// signInRefused is the clean error of a call whose sign-in cannot be used (ADR 0096 check 3). The text starts with
// [ReasonAuthorizationRequired]; it names no token. The outcome is upstream_error, with the reason as the verdict.
func (g *Gateway) signInRefused(se *SignInError, row *AuditRow, finish func(Outcome)) *mcp.CallToolResult {
	row.Verdict = ReasonAuthorizationRequired
	finish(OutcomeUpstreamError)
	return refusedResult(se.Error() + ". An org admin must sign in to this MCP server again.")
}

// signInErrorOf finds a [*SignInError] in err. The SDK can wrap a transport error in its own text, so the text is
// read too: the fixed reason and a fixed detail, never a token.
func signInErrorOf(err error) *SignInError {
	if err == nil {
		return nil
	}
	var se *SignInError
	if errors.As(err, &se) {
		return se
	}
	// An answer of the server is never taken for the gateway's own error: only a transport error is read.
	var je *jsonrpc.Error
	if errors.As(err, &je) {
		return nil
	}
	msg := err.Error()
	if i := strings.Index(msg, ReasonAuthorizationRequired+": "); i >= 0 {
		for _, d := range signInDetails {
			if strings.HasPrefix(msg[i+len(ReasonAuthorizationRequired)+2:], d) {
				return &SignInError{Detail: d}
			}
		}
	}
	return nil
}

func refusedResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// callTool sends one tools/call to the target that owns the tool. Grants and org visibility are
// checked first, so the target is not even contacted for a call the agent may not make. It writes one
// span and one audit row. When the call takes a slot of the cap on calls in flight, callTool sets *slot to
// its release, and the caller runs it once the reply is written to the agent; slot must not be nil.
func (g *Gateway) callTool(ctx context.Context, agent gateway.AgentRef, p *mcp.CallToolParamsRaw, slot *func()) *mcp.CallToolResult {
	start := time.Now()
	row := AuditRow{Agent: agent}
	ctx = scrubCtx(ctx, agent)
	// The span is the MCP server span of the conventions (semconv.Commit): "tools/call {gen_ai.tool.name}", of
	// kind SERVER. It names the agent and the run by ID only: never the org slug and never the target's name.
	var span trace.Span
	if g.o.Tracer != nil {
		attrs := []attribute.KeyValue{
			attribute.String(semconv.MCPMethodName, semconv.MethodToolsCall),
			attribute.String(semconv.GenAIOperationName, semconv.OperationExecuteTool),
			attribute.String(semconv.GenAIAgentID, agent.Name),
		}
		if run := runOf(ctx); run != "" {
			attrs = append(attrs, attribute.String(semconv.KoinonRun, run))
		}
		ctx, span = g.o.Tracer.Start(ctx, semconv.MethodToolsCall, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
		defer span.End()
	}
	// spanTool is the tool's name for the span, set only once the gateway knows the tool: a named grant's tool
	// after the tool-list checks, an "all" grant's tool when it is in the target's fresh vetted tool list. Until
	// then the span is the plain "tools/call": an agent's text never names a span (no caller text, bounded
	// cardinality).
	spanTool := ""
	finish := func(o Outcome) {
		row.Outcome, row.Duration = o, time.Since(start)
		if o == OutcomeUpstreamError && row.ErrorKind == "" {
			row.ErrorKind = failkind.Other // every upstream failure has a kind
		}
		g.o.Metrics.called(o, row.Duration)
		// A guard reason may quote the text it refused, and the tool name of an "all" grant is the
		// agent's text. The audit row, its log line and the span never carry an opened credential. They
		// belong to the agent's org, so only that org's values are removed: another org cannot change
		// them (#1174).
		row.Target = g.o.Scrub.TextFor(agent.Org, row.Target)
		row.Tool = g.o.Scrub.TextFor(agent.Org, row.Tool)
		row.Verdict = g.o.Scrub.TextFor(agent.Org, row.Verdict)
		if span != nil {
			if spanTool != "" {
				spanTool = g.o.Scrub.TextFor(agent.Org, spanTool)
				span.SetName(semconv.SpanName(semconv.MethodToolsCall, spanTool))
				span.SetAttributes(attribute.String(semconv.GenAIToolName, spanTool))
			}
			span.SetAttributes(attribute.String(semconv.KoinonOutcome, string(o)), attribute.String(semconv.KoinonMCPCredential, row.CredKind))
			if o != OutcomeOK {
				// A tool result marked isError is _OTHER in the conventions; a gateway refusal or fault is its outcome.
				errType := string(o)
				if o == OutcomeToolError {
					errType = semconv.ErrorTypeOther
				}
				span.SetAttributes(attribute.String(semconv.ErrorType, errType))
				span.SetStatus(codes.Error, string(o))
			}
		}
		if g.o.Audit != nil {
			if err := g.o.Audit.Record(ctx, row); err != nil {
				g.o.Logger.ErrorContext(ctx, "audit row not written", "error_kind", errKind(err))
			}
		}
	}

	s := g.snapOf(ctx)
	// The row and the span carry names only after the grant check: a caller's text is never recorded.
	row.Target, row.Tool, row.CredKind = "unknown", "unknown", CredentialNone.String()
	target, tool, ok := splitToolName(p.Name)
	if !ok {
		finish(OutcomeRefusedGrant)
		return refusedResult("refused: no such tool")
	}
	tools, all, allowed := s.allowedTools(agent, target)
	if s.needsGuard(agent, target, tool) {
		// Granted, but the target serves nothing without a guard: say so, not "not granted".
		row.Target, row.Tool = target, tool
		row.Verdict = gateway.GuardUnconfiguredReason
		finish(OutcomeRefusedGuard)
		return refusedResult(gateway.GuardUnconfiguredReason)
	}
	if !allowed || (!all && !tools[tool]) {
		finish(OutcomeRefusedGrant)
		return refusedResult("refused: the tool is not granted to this agent")
	}
	row.Target, row.Tool = target, tool
	t := s.targets[target]
	// The passport comes before any other check that can wait or go upstream: a call that gets none is refused
	// with its own reason, and a person is never asked to approve a call that cannot run.
	approval, argsHash := approvalOf(agent, p.Meta, p.Arguments)
	pass, reason := g.passport(ctx, t, PassportScopeCall, tool, approval, argsHash)
	if reason != "" {
		return g.refusePassport(ctx, agent, target, reason, &row, finish)
	}
	// A replica that has not checked this target's list lately checks it now: the list may have been
	// served by another replica, and a changed tool must not pass because this one never saw it.
	// An approved executor call re-checks it too; for a target that wants a passport, it lists with the discovery
	// passport (ADR 0073 amendment 2026-12-15, D5.2).
	if key := (poolKey{target: target, agent: agent}); g.g.checksToolLists() && !g.left.fresh(key, toolPinTTL) {
		ok, err := g.recheck(ctx, t, agent)
		switch {
		case passportReasonOf(err) != "":
			// The list got no discovery passport: nothing went upstream, and the call gets its passport refusal.
			return g.refusePassport(ctx, agent, target, passportReasonOf(err), &row, finish)
		case err != nil && t.Builtin != "":
			// A built-in target has no upstream: its list fails only when this process has no code for its
			// kind. The built-in call below fails closed for that, with its own answer.
		case err != nil:
			// The target did not answer the list: an upstream failure, not a refusal of the guard. The call
			// still fails closed.
			return g.upstreamFailed(ctx, &row, finish, err)
		case !ok:
			row.Verdict = reasonToolListUnreadable
			finish(OutcomeRefusedGuard)
			return refusedResult(reasonToolListUnreadable)
		}
	}
	// A tool that a list left out (it changed since an admin approved it, or no admin reviewed it yet):
	// no call reaches the target.
	if reason, left := g.left.refusal(poolKey{target: target, agent: agent}, tool); left {
		row.Verdict = reason
		finish(OutcomeRefusedGuard)
		return refusedResult(reason)
	}
	if !all || g.left.serves(poolKey{target: target, agent: agent}, tool, toolPinTTL) {
		// The grant names the tool, and the tool-list checks passed; or the tool is in the target's list that the
		// gateway vetted for this agent within toolPinTTL. The target's own answer to the call never names a span:
		// a lenient target, or a proxy, accepts any name.
		spanTool = tool
	}
	if c, err := g.creds.Credential(ctx, t, agent); err == nil {
		row.CredKind, row.RecipientKeyID = c.Kind.String(), c.RecipientKeyID
	} else {
		row.CredKind = CredentialError.String()
		var oe *OpenError
		if errors.As(err, &oe) {
			row.RecipientKeyID = oe.KeyID
		}
		// A sign-in that cannot be used: a clean error, and nothing goes upstream (ADR 0096 check 3).
		var se *SignInError
		if errors.As(err, &se) {
			row.CredKind = CredentialSignIn.String()
			return g.signInRefused(se, &row, finish)
		}
	}

	// The call check is the ask tier and the request-side checks (ADR 0097 decision 5). It runs after
	// the grants and before any upstream message, and it may wait for a person; CallTimeout bounds it.
	kctx, kcancel := context.WithTimeout(ctx, g.o.CallTimeout)
	v := g.g.checkCall(kctx, Call{
		Agent: agent, Target: target, Org: t.Org, Tool: tool, Credential: row.CredKind, Arguments: p.Arguments,
	})
	kcancel()
	if v.Refuse {
		row.Verdict = v.Reason
		finish(OutcomeRefusedGuard)
		return refusedResult(v.Reason)
	}
	// The cap on calls in flight (issue 1359) is taken after the call check: a call that waits for a
	// person holds no slot, so approval waits cannot fill the cap. Over the cap, the call is refused at
	// once and nothing goes upstream. The slot is the caller's org: that org's calls use the memory. The
	// caller releases it once the reply is written to the agent (replyHold).
	release, busy := g.calls.acquire(agent.Org)
	if release == nil {
		reason := reasonOrgBusy
		if busy == busyPod {
			reason = reasonPodBusy
		}
		g.o.Metrics.refusedBusy(busy)
		// Debug: under the overload the cap is for, a line per call would flood the log. The counter and the
		// audit row record each refusal.
		g.o.Logger.DebugContext(ctx, "mcp tool call refused: too many calls in flight", "target", target, "scope", busy)
		row.Verdict = reason
		finish(OutcomeRefusedBusy)
		return refusedResult(reason)
	}
	g.o.Metrics.callStarted()
	*slot = func() { g.o.Metrics.callEnded(); release() }
	// The passport again, after the call check and before any step that keeps a record of the call or goes
	// upstream: the call check may have waited for a person past the passport's lifetime. A call refused here sent
	// nothing. The cache gives the same passport while it is fresh. An approved executor call keeps its one approval
	// passport: the token service mints one for each call.
	if approval == "" {
		if pass, reason = g.passport(ctx, t, PassportScopeCall, tool, approval, argsHash); reason != "" {
			return g.refusePassport(ctx, agent, target, reason, &row, finish)
		}
	}
	if t.Builtin != "" {
		return g.callBuiltin(ctx, agent, t, tool, p.Arguments, &row, finish)
	}
	// A write of a run goes to its target once (ADR 0029, issue #1899): a repeat gets the recorded result.
	rkey, recorded, repeat, ro, rverdict := g.recordWrite(ctx, agent, target, tool, p.Arguments)
	if repeat != nil {
		row.Verdict = rverdict
		finish(ro)
		return repeat
	}
	// sent is whether the call may have reached the target; end is the outcome and the result the agent gets.
	sent := false
	end := func(o Outcome, res *mcp.CallToolResult) *mcp.CallToolResult {
		if recorded {
			g.endWrite(ctx, rkey, sent, o)
		}
		finish(o)
		return res
	}
	// The upstream call has its own full limit: a long wait for a person must not shorten it.
	cctx, cancel := context.WithTimeout(ctx, g.o.CallTimeout)
	defer cancel()
	cctx, guarded := withGuardMark(cctx)
	res, sent, err := g.callUpstream(ctx, cctx, t, agent, tool, p.Arguments, pass)
	// The sign-in could not be used on the way (a 401 after a refresh, or a refresh that failed): the clean error of
	// check 3, not "the MCP server did not answer". The target did not run the call, so it leaves no record.
	if se := signInErrorOf(err); se != nil {
		sent = false
		return g.signInRefused(se, &row, func(o Outcome) { end(o, nil) })
	}
	switch {
	case err == nil && res.IsError:
		return end(OutcomeToolError, res)
	case err == nil:
		return end(OutcomeOK, res)
	}
	var je *jsonrpc.Error
	if errors.As(err, &je) && je.Code == refusedCode && guarded.refused.Load() {
		if guarded.unsent.Load() {
			// The guard refused the request itself: the target did not run it, so it leaves no record.
			sent = false
		}
		row.Verdict = je.Message
		return end(OutcomeRefusedGuard, refusedResult(je.Message))
	}
	return g.upstreamFailed(ctx, &row, func(o Outcome) { end(o, nil) }, err)
}

// reasonNoAnswer is the answer to a call whose target did not answer with a result.
const reasonNoAnswer = "the MCP server did not answer"

// upstreamFailed ends a call that failed upstream with the kind of err: in the audit row and in one log line
// (issue #1840). Neither carries the error's text.
func (g *Gateway) upstreamFailed(ctx context.Context, row *AuditRow, finish func(Outcome), err error) *mcp.CallToolResult {
	row.ErrorKind = errKind(err)
	g.o.Logger.WarnContext(ctx, "mcp tool call failed", "target", g.o.Scrub.TextFor(row.Agent.Org, row.Target),
		"error_kind", string(row.ErrorKind))
	finish(OutcomeUpstreamError)
	return refusedResult(reasonNoAnswer)
}

// callUpstream sends one tools/call to t on the pooled session of (t, agent). ctx is the agent's
// request; cctx bounds the upstream call.
//
// A failed session is evicted, and the next call connects again. The call is sent once more, on a
// new session, only when the target refused this request because it does not know the session (an
// HTTP 404 for the session ID; MCP Streamable HTTP, "Session Management": the client must start a
// new session). That answer says the target did not handle the request, so a write cannot run
// twice. It happens when the Service sends the request to another replica of a stateful target
// (#1951). Every other failure is final: a lost connection can end every call on a shared session,
// and it does not prove that this call ran nothing.
//
// sent reports whether the call may have reached the target: a call on a session, except the one that the target
// did not handle. A call with no session sent nothing (#1899).
func (g *Gateway) callUpstream(ctx, cctx context.Context, t gateway.MCPTarget, agent gateway.AgentRef, tool string, args json.RawMessage, pass Passport) (*mcp.CallToolResult, bool, error) {
	for attempt := 0; ; attempt++ {
		// The size mark is for one try: a reply over the limit on a try that is sent again does not name the
		// failure of the next try.
		tctx, over := withOverMark(cctx)
		sized := func(err error) error {
			if over.over.Load() {
				return fmt.Errorf("%w: %w", ErrResponseTooLarge, err)
			}
			return err
		}
		u, err := g.session(tctx, t, agent)
		if err != nil {
			// No session: this request was not sent. A request before it on another session was not handled
			// (the target did not know that session), or there was none.
			return nil, false, sized(err)
		}
		// The agent's _meta does not go upstream: it is not checked by the guard, and it can carry Koinon's own
		// IDs. A call that asked for progress sends the gateway's own token, mapped back to the agent's (#1744).
		params := &mcp.CallToolParams{Name: tool, Arguments: args}
		remove := func() {}
		if sink := progressSinkOf(ctx); sink != nil {
			var token string
			token, remove = g.progress.add(u.gt.conn.Load(), sink, tool)
			params.SetProgressToken(token)
		}
		actx, notHandled := withNotHandled(tctx)
		// The passport rides on this tools/call only (D4.2).
		res, err := u.session.CallTool(withPassport(actx, pass), params)
		u.release()
		remove()
		if err == nil {
			// The result is scrubbed with the values of the org as it enters (#1174).
			return g.o.Scrub.Result(agent.Org, res), true, nil
		}
		// Only a JSON-RPC error of the target proves that the session still works. The SDK's own rejection of a
		// message (a status error, a lost session) is no such proof (#1840).
		var se *SignInError
		if targetRPCError(err) || errors.As(err, &se) || cctx.Err() != nil {
			return nil, true, sized(err)
		}
		g.evict(u) // a lost connection: the next call connects again
		if attempt > 0 || !notHandled.Load() {
			return nil, true, sized(err)
		}
		g.o.Logger.InfoContext(ctx, "an upstream MCP server did not know the session; the call is sent once more on a new session",
			"target", t.Name)
	}
}

// refusePassport ends a call that got no passport: nothing went upstream. The executor's call (D3.5) gets a JSON-RPC
// error that koinon-api reads: gateway.CodeNotSent when koinon-api or the signer did not answer, so it tries the call
// again, and Invalid Request for a refusal with a fixed reason, which is final.
func (g *Gateway) refusePassport(ctx context.Context, agent gateway.AgentRef, target, reason string, row *AuditRow, finish func(Outcome)) *mcp.CallToolResult {
	g.o.Logger.InfoContext(scrubCtx(ctx, agent), "mcp tool call refused: no agent passport", "target", target, "reason", reason)
	row.Verdict = reason
	finish(OutcomeUpstreamError)
	if hold, ok := ctx.Value(rpcErrKey{}).(*rpcErrHold); ok && agent.Name == gateway.MCPExecAgentName {
		code := int64(jsonrpc.CodeInvalidRequest)
		if passportTransient(reason) {
			code = gateway.CodeNotSent
		}
		hold.err = &jsonrpc.Error{Code: code, Message: "refused: " + reason}
	}
	return refusedResult("refused: " + reason)
}

// passportTransient says whether a refusal on the passport step can pass on a later try: koinon-api did not answer,
// or the signer has no key that may sign now.
func passportTransient(reason string) bool {
	switch reason {
	case ReasonPassportUnavailable, "passport_no_signing_key", "passport_key_expiring":
		return true
	}
	return false
}

// rpcErrKey holds the *rpcErrHold of a tools/call: an error that the call answers as a JSON-RPC error.
type rpcErrKey struct{}

type rpcErrHold struct{ err *jsonrpc.Error }
