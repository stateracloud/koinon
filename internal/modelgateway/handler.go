// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/internal/tracing/semconv"
	"github.com/stateracloud/koinon/pricing"
)

// maxRequestBody bounds a request body the gateway reads to rewrite it.
const maxRequestBody = 32 << 20

// generationHeader carries the provider's response ID (an OpenRouter generation ID).
const generationHeader = "X-Generation-Id"

// Handler serves agents on the route paths of every format ([gateway.RoutePaths]). An agent
// authenticates with its gateway key as a bearer token.
func (g *Gateway) Handler() http.Handler {
	return http.HandlerFunc(g.serve)
}

func (g *Gateway) refuse(w http.ResponseWriter, status int, text string) {
	g.o.Metrics.request(resRefused)
	w.Header().Set(gateway.DoNotRetryHeader, gateway.DoNotRetryValue)
	http.Error(w, text, status)
}

// refuseActor answers an actor JWT that is not accepted. A 503 (no issuer keys) is not final.
func (g *Gateway) refuseActor(w http.ResponseWriter, r *gateway.ActorRefusal) {
	if r.Final {
		g.refuse(w, r.Status, r.Text)
		return
	}
	g.o.Metrics.request(resRefused)
	w.Header().Set("Retry-After", "5")
	http.Error(w, r.Text, r.Status)
}

// refuseBudget answers a key whose spend reached its limit: 429 budget_exceeded. The provider is not
// called. A final refusal (the whole amount is spent) is marked final, and its Retry-After is the time
// until the window ends, which a consumer with a cap reads as final; a limit without a window sends
// none (only a new limit resets it). A refusal that is not final (only this copy's share is spent,
// #1778) has no marker and waits the ledger's push interval, so the caller retries after the next push.
func (g *Gateway) refuseBudget(w http.ResponseWriter, format modelformat.Format, wait time.Duration, final bool) {
	g.o.Metrics.request(resBudget)
	// The type and code are the same for both refusals; the marker and the wait tell them apart, and the
	// message says which one it is (a harness that reports no status still reads "rate limit" as a retryable
	// throttle).
	text := "the API key budget is exceeded"
	if final {
		w.Header().Set(gateway.DoNotRetryHeader, gateway.DoNotRetryValue)
	} else {
		text = "the share of the API key budget on this gateway copy is spent; a temporary rate limit until the next budget update"
	}
	writeError(w, format, http.StatusTooManyRequests, wait, "budget_exceeded", text)
}

// refuseUnavailable answers a call to a provider entry whose breaker is open: 503 provider_unavailable, with
// Retry-After the time until the breaker lets a probe through. It carries no do-not-retry marker: a retry after
// the wait is useful (ADR 0097, amendment of 2026-12-13). The provider is not called.
func (g *Gateway) refuseUnavailable(w http.ResponseWriter, format modelformat.Format, wait time.Duration) {
	g.o.Metrics.request(resUnavailable)
	writeError(w, format, http.StatusServiceUnavailable, max(wait, time.Second), gateway.ProviderUnavailableType,
		gateway.ProviderUnavailableText)
}

// writeError writes one of the gateway's own error answers with the error shape of the format, so the SDKs parse
// it. A wait above zero is sent as Retry-After, in whole seconds rounded up.
func writeError(w http.ResponseWriter, format modelformat.Format, status int, wait time.Duration, typ, text string) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	if wait > 0 {
		h.Set("Retry-After", strconv.FormatInt(int64((wait+time.Second-1)/time.Second), 10))
	}
	w.WriteHeader(status)
	msg := typ + ": " + text
	if format == modelformat.Anthropic {
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"`+typ+`","message":"`+msg+`"}}`)
		return
	}
	_, _ = io.WriteString(w, `{"error":{"type":"`+typ+`","code":"`+typ+`","message":"`+msg+`"}}`)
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

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request) {
	if g.draining() {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "draining", http.StatusServiceUnavailable)
		return
	}
	query, _ := url.QueryUnescape(r.URL.RawQuery)
	if strings.Contains(r.URL.String(), gateway.KeyPrefix) || strings.Contains(query, gateway.KeyPrefix) ||
		strings.Contains(r.URL.Path, gateway.KeyPrefix) || keyInOtherHeader(r.Header) {
		g.refuse(w, http.StatusForbidden, "refused: a gateway key belongs in the Authorization header only")
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		g.refuse(w, http.StatusUnauthorized, "refused: no gateway key")
		return
	}
	token = strings.TrimSpace(token)
	snap := g.snap.Load()
	var key gateway.Key
	if g.o.Actors != nil && !gateway.IsGatewayKey(token) {
		// A Substrate guest: atenet-egress put the actor JWT here (issue #1489). No fallback to a key. The
		// JWT never goes upstream: upstreamHeaders forwards no Authorization of the client.
		agent, run, refusal := gateway.IdentifyActorRun(g.o.Actors, token)
		if refusal != nil {
			g.o.Logger.Info("refused a model request: actor token", "reason", refusal.Reason, "status", refusal.Status)
			g.refuseActor(w, refusal)
			return
		}
		// The key, and so the run of the usage record, is fixed here: a request that is still in flight
		// when its run ends is charged to that run (ADR 0073 decision 7).
		var which string
		if key, which, ok = snap.actorKey(agent, run); !ok {
			g.refuse(w, http.StatusForbidden, "refused: the agent has no gateway key")
			return
		}
		g.o.Metrics.actorKey(which)
		if which == actorKeyMissing {
			// The degraded path of ADR 0073 decision 7: the record names no run. The metric label set is
			// fixed (ADR 0023), so this line names the agent and the run; never a key. It is written for
			// each such request: the package has no rate limit for log lines, and the case is rare (the
			// reconciler binds an actor only to a run whose key the State holds).
			g.o.Logger.Warn("served an actor request on the agent's key: the State holds no key of the actor's run",
				"agent", agent.String(), "run", run)
		}
	} else if key, ok = snap.authenticate(token); !ok {
		g.refuse(w, http.StatusUnauthorized, "refused: unknown gateway key")
		return
	}
	format, ok := gateway.FormatOfPath(r.URL.Path)
	if !ok {
		g.refuse(w, http.StatusNotFound, "refused: no such route")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		g.refuse(w, http.StatusMethodNotAllowed, "refused: POST only")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		g.refuse(w, http.StatusRequestEntityTooLarge, "refused: the request body is too large or unreadable")
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		g.refuse(w, http.StatusBadRequest, "refused: the body is not a JSON object")
		return
	}
	var model string
	_ = json.Unmarshal(fields["model"], &model)
	rt, ok := snap.resolve(key.Agent, model)
	// No translation (ADR 0069): a model is served on the route of its own format only.
	if !ok || rt.m.Format != format {
		g.refuse(w, http.StatusNotFound, "refused: model_not_found")
		return
	}
	// The budget stop. It runs after the key and the model are known, so a key that is not loaded
	// yet is an unknown key (401), never a budget refusal.
	if refused, wait, final := g.overBudget(key.Agent); refused {
		g.refuseBudget(w, format, wait, final)
		return
	}
	rendering, _ := gateway.RenderingOf(rt.m)
	// A field is refused with any value, null included, and in any casing of its name: a provider
	// that reads a name without regard to case must not find a refused field the gateway let pass.
	for k := range fields {
		for _, f := range rendering.Reject {
			if strings.EqualFold(k, f) {
				g.refuse(w, http.StatusForbidden, "refused: the field "+f+" is not allowed")
				return
			}
		}
	}
	if text := requestRuleRefusal(fields, rendering); text != "" {
		g.refuse(w, http.StatusForbidden, text)
		return
	}
	var stream bool
	_ = json.Unmarshal(fields["stream"], &stream)
	out, err := rewriteBody(fields, rendering, rt, stream)
	if err != nil {
		g.refuse(w, http.StatusBadRequest, "refused: the body cannot be rewritten")
		return
	}
	secret, err := g.providerKey(rt.p)
	if err != nil {
		// Fail closed: the request is not sent without the provider's key. A gateway fault, not a refusal.
		g.o.Logger.Error("provider key unreadable", "provider", rt.p.Name)
		g.o.Metrics.request(resUpstream)
		http.Error(w, "provider key unavailable", http.StatusBadGateway)
		return
	}
	var maxTokens int64
	for _, f := range rendering.OutputLimit {
		_ = json.Unmarshal(fields[f], &maxTokens)
		if maxTokens != 0 {
			break
		}
	}
	// The breaker of the org's provider entry is the last check: a call refused for another reason never takes
	// the half-open probe.
	tk, wait := g.brk.admit(rt.p)
	if wait > 0 {
		g.refuseUnavailable(w, format, wait)
		return
	}
	// A path that reached no outcome below (a redirect, a call the proxy never sent) counts nothing.
	defer tk.done(outcomeNone)
	c := &call{
		g: g, start: g.o.Now(), agent: key.Agent, price: rt.price, breaker: tk,
		rec: gateway.UsageRecord{
			RequestID: uuid.NewString(), KeyID: key.ID, Agent: key.Agent, Run: key.Run, Time: g.o.Now(),
			Model: rt.m.Name, Format: format, Stream: stream, UpstreamKnown: true, Upstream: true,
			MaxTokens: maxTokens, RequestBytes: int64(len(body)), ResponseBytes: -1,
		},
	}
	// The maximum stream length bounds the whole call (#1835): the upstream request ends at the bound, and the
	// answer ends with an error in the API's shape (boundedStream, transportError).
	ctx, stop := context.WithTimeoutCause(r.Context(), g.o.MaxStream, errMaxStream)
	defer stop()
	if g.o.Tracer != nil {
		// An inference span of the GenAI conventions (issue #1838). It names the agent, the run and the request
		// by their IDs, never the org slug or the provider entry's name.
		ctx, c.span = g.o.Tracer.Start(ctx, semconv.SpanName(semconv.OperationChat, rt.m.Name),
			trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(c.spanStart(rt)...))
		defer c.span.End()
	}
	base, _ := url.Parse(rt.p.BaseURL)
	target := base.JoinPath(strings.TrimPrefix(r.URL.Path, "/v1"))
	rp := &httputil.ReverseProxy{
		Transport:     g.o.HTTPClient.Transport,
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(g.o.Logger.Handler(), slog.LevelDebug),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL, pr.Out.Host = target, target.Host
			pr.Out.URL.RawQuery = ""
			pr.Out.Body, pr.Out.ContentLength = io.NopCloser(bytes.NewReader(out)), int64(len(out))
			pr.Out.Header = upstreamHeaders(r.Header, rt, rendering, secret)
		},
		ModifyResponse: func(resp *http.Response) error { return c.response(resp, rt, format, secret) },
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			c.transportError(w, req, err)
		},
	}
	rp.ServeHTTP(w, r.WithContext(ctx))
}

// upstreamHeaders builds the upstream request headers: the allowlisted client headers, the
// rendering's own, and the provider credential. Nothing else of the client's request leaves.
func upstreamHeaders(in http.Header, rt route, rendering gateway.Rendering, secret string) http.Header {
	h := http.Header{}
	for _, name := range gateway.ForwardedHeaders {
		if name == "content-length" {
			continue // the proxy sets it from the rewritten body
		}
		if v := in.Values(name); len(v) > 0 {
			name = http.CanonicalHeaderKey(name)
			h[name] = append([]string(nil), v...)
		}
	}
	for _, x := range rendering.RequestHeaders(rt.p, rt.m) {
		h.Set(x.Name, x.Value)
	}
	if secret != "" {
		h.Set("Authorization", "Bearer "+secret)
	}
	// An accept-encoding is never forwarded: the tap needs the plain bytes.
	return h
}

// rewriteBody applies the rendering's body rules (gateway.Rendering.Body).
func rewriteBody(f map[string]json.RawMessage, r gateway.Rendering, rt route, stream bool) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(f)+1)
	for k, v := range f {
		out[k] = v
	}
	for _, bf := range r.Body {
		switch bf.Field {
		case "stream_options":
			if stream {
				out[bf.Field] = json.RawMessage(`{"include_usage":true}`)
			} else {
				delete(out, bf.Field)
			}
		case "tools":
			// The filter reads the key "tools"; a key that differs only in casing goes, as for store,
			// so the upstream finds one tools list, the filtered one.
			for k := range out {
				if k != bf.Field && strings.EqualFold(k, bf.Field) {
					delete(out, k)
				}
			}
			if raw, ok := out[bf.Field]; ok {
				kept, err := keepClientTools(raw, r.Tools)
				if err != nil {
					return nil, err
				}
				out[bf.Field] = kept
			}
		case "store":
			// The API's default is true, so the field is always set. A key that differs only in
			// casing goes too: the upstream must find one store, and it is false.
			for k := range out {
				if strings.EqualFold(k, bf.Field) {
					delete(out, k)
				}
			}
			out[bf.Field] = json.RawMessage(`false`)
		case "service_tier":
			// A tier above the default costs more than the model's price. OpenAI serves a request without
			// the field at the tier its project defaults to, which can be priority, so an openai provider
			// is asked for the default tier. Another type may not accept that value; without the field it
			// serves its own default tier.
			for k := range out {
				if strings.EqualFold(k, bf.Field) {
					delete(out, k)
				}
			}
			if rt.p.Type == modelformat.ProviderOpenAI {
				out[bf.Field] = json.RawMessage(`"default"`)
			}
		}
	}
	if rt.m.Guard {
		for k, v := range gateway.GuardOverrides() {
			b, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			out[k] = b
		}
	}
	return json.Marshal(out)
}

// keepClientTools keeps the tools the agent's harness runs itself, as the format's keep-list says.
// Everything else is a tool the provider runs.
func keepClientTools(raw json.RawMessage, keep gateway.ToolKeep) (json.RawMessage, error) {
	var tools []json.RawMessage
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil, err
	}
	kept := make([]json.RawMessage, 0, len(tools))
	for _, t := range tools {
		// The keys are read exactly: Go's decoding into a struct would also take "Type" for "type",
		// which the provider does not.
		var m map[string]json.RawMessage
		if err := json.Unmarshal(t, &m); err != nil {
			return nil, err
		}
		if m == nil {
			return nil, errors.New("modelgateway: a tool is not an object")
		}
		var typ *string
		if raw, ok := m["type"]; ok {
			// A null type is no type. A type that is not a string refuses the request where the
			// keep-list says so, and drops the tool otherwise.
			if err := json.Unmarshal(raw, &typ); err != nil {
				if keep.StrictType {
					return nil, errors.New("modelgateway: a tool type is not a string")
				}
				continue
			}
		}
		if !keep.Keeps(typ) || hasCaseVariant(m, "type") {
			continue
		}
		// A tool with a key twice reads differently to parsers that keep the first value and to
		// those that keep the last, as Go does: such a tool goes upstream as the gateway read it.
		dup, err := duplicateKey(t)
		if err != nil {
			return nil, err
		}
		if dup {
			if t, err = json.Marshal(m); err != nil {
				return nil, err
			}
		}
		kept = append(kept, t)
	}
	return json.Marshal(kept)
}

// hasCaseVariant reports whether m has a key that is name in another casing.
func hasCaseVariant(m map[string]json.RawMessage, name string) bool {
	for k := range m {
		if k != name && strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// duplicateKey reports whether the JSON object raw has a key more than once at its top level.
func duplicateKey(raw json.RawMessage) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil { // the opening brace
		return false, err
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return false, err
		}
		key, _ := tok.(string)
		if seen[key] {
			return true, nil
		}
		seen[key] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return false, err
		}
	}
	return false, nil
}

// call is the state of one proxied request.
type call struct {
	g     *Gateway
	start time.Time
	span  trace.Span
	rec   gateway.UsageRecord
	once  sync.Once
	// agent and price are the agent and the model's price. The call is charged against the agent's
	// limit in force when it ends.
	agent gateway.AgentRef
	price pricing.Price
	// breaker takes the outcome of the call for the breaker of its provider entry: at the response head, or
	// when no head came. What happens after the head (a cut stream) never counts.
	breaker *ticket
}

// overBudget reports whether the agent has reached the limit in force (or this copy's share of it),
// the wait to send, and whether the refusal is final (budgets.check). The limit is read from the
// current snapshot: a request that read its snapshot before an apply must not be checked against a
// generation the apply retired. The apply publishes the new snapshot before a check can find the old
// generation retired, so one more read is enough. If an apply retires the generation again and
// again, the call is refused (fail closed) with a short wait, marked final as before #1778.
func (g *Gateway) overBudget(a gateway.AgentRef) (refused bool, wait time.Duration, final bool) {
	for range 8 {
		l, ok := g.snap.Load().state.Limits[a]
		if !ok {
			return false, 0, false
		}
		if ok, wait, final, live := g.bud.check(a, l, g.o.Now()); live {
			return !ok, wait, final
		}
	}
	return true, time.Second, true
}

// charge adds the cost of the call to the agent's counter, under the limit in force now: a call
// that started under an older generation is charged to the current one, which the ledger computed
// before it saw this call. A call that reports its whole usage is priced on it. A 2xx call whose
// usage is missing or partial (a cut or canceled stream, or a provider that sends no usage) is
// charged a bound for what is missing: the request bytes at 4 bytes a token as input, and the
// request's max_tokens as output (0 when the request sets none: a gap, see the PR). A cut stream
// is charged at least that output bound. The next generation replaces the bound with the ledger's
// own figure. A non-2xx answer is not charged here (a gap, see the PR). The cost is priced at the
// service tier the provider reported (pricing.ServiceTierCost). A price that cannot be computed stops
// the key (fail closed).
func (c *call) charge() {
	cur, ok := c.g.snap.Load().state.Limits[c.agent]
	if !ok {
		return
	}
	u := pricing.Usage{
		Input: c.rec.InputTokens, CacheRead: c.rec.CacheReadTokens, CacheWrite: c.rec.CacheWriteTokens,
		Output: c.rec.OutputTokens, Reasoning: c.rec.ReasoningTokens,
	}
	if ok2xx := c.rec.Status >= 200 && c.rec.Status < 300; ok2xx {
		if !c.rec.InputKnown {
			u.Input = max(c.rec.RequestBytes, 0) / 4
		}
		if !c.rec.OutputKnown || c.rec.Error != "" {
			u.Output = max(u.Output, c.rec.MaxTokens)
		}
	} else if !c.rec.InputKnown && !c.rec.OutputKnown {
		return // an error answer or a refusal: nothing was generated
	}
	_, cost, err := c.price.Cost(u)
	if err == nil {
		cost, err = pricing.ServiceTierCost(cost, c.rec.ServiceTier)
	}
	if err != nil {
		c.g.o.Logger.Error("model call cannot be priced", "reason", "cost")
		cost = money.USD(math.MaxInt64)
	}
	c.g.bud.charge(c.agent, cur, cost, c.g.o.Now())
}

// emit finishes the record and sends it, once.
func (c *call) emit(result string, edit func(*gateway.UsageRecord)) {
	c.once.Do(func() {
		if edit != nil {
			edit(&c.rec)
		}
		c.g.o.Metrics.request(result)
		c.charge() // before the record leaves, so the agent's next call already sees the spend
		if c.span != nil {
			c.span.SetAttributes(c.spanEnd(result)...)
			if result != resOK {
				c.span.SetStatus(codes.Error, result)
			}
		}
		if c.g.o.Sink != nil {
			c.g.o.Sink(c.rec)
		}
	})
}

// spanProvider is gen_ai.provider.name of a provider entry: its type when the conventions know it, else "other".
// The type is never the entry's name.
func spanProvider(t string) string {
	switch t {
	case modelformat.ProviderAnthropic, modelformat.ProviderOpenAI, modelformat.ProviderOpenRouter:
		return t
	}
	return "other"
}

// spanStart is the attributes of the span that are known when the call starts.
func (c *call) spanStart(rt route) []attribute.KeyValue {
	kv := []attribute.KeyValue{
		attribute.String(semconv.GenAIOperationName, semconv.OperationChat),
		attribute.String(semconv.GenAIProviderName, spanProvider(rt.p.Type)),
		attribute.String(semconv.GenAIRequestModel, rt.m.Name),
		attribute.Bool(semconv.GenAIRequestStream, c.rec.Stream),
		attribute.String(semconv.GenAIAgentID, c.rec.Agent.Name),
		attribute.String(semconv.KoinonRequest, c.rec.RequestID),
		attribute.String("koinon.format", string(c.rec.Format)),
	}
	if c.rec.MaxTokens > 0 {
		kv = append(kv, attribute.Int64(semconv.GenAIRequestMaxTokens, c.rec.MaxTokens))
	}
	if c.rec.Run != "" {
		kv = append(kv, attribute.String(semconv.KoinonRun, c.rec.Run))
	}
	return kv
}

// spanResponseIDMax is the most bytes of a response ID that a span carries.
const spanResponseIDMax = 128

// spanResponseID reports whether a response ID from the upstream may go on a span: at most spanResponseIDMax
// bytes of letters, digits and ._:- (#1838). Any other value is the upstream's text, not an ID.
func spanResponseID(id string) bool {
	if id == "" || len(id) > spanResponseIDMax {
		return false
	}
	for i := range len(id) {
		switch b := id[i]; {
		case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9', b == '.', b == '_', b == ':', b == '-':
		default:
			return false
		}
	}
	return true
}

// spanEnd is the attributes of the span that the end of the call gives: the status, the usage that the gateway
// read, and error.type, the result, on a failure.
func (c *call) spanEnd(result string) []attribute.KeyValue {
	var kv []attribute.KeyValue
	if c.rec.Status > 0 {
		kv = append(kv, attribute.Int64(semconv.HTTPResponseStatusCode, c.rec.Status))
	}
	if spanResponseID(c.rec.ResponseID) {
		kv = append(kv, attribute.String(semconv.GenAIResponseID, c.rec.ResponseID))
	}
	if c.rec.InputKnown {
		kv = append(kv, attribute.Int64(semconv.GenAIUsageInputTokens, c.rec.InputTokens),
			attribute.Int64(semconv.GenAIUsageCacheReadTokens, c.rec.CacheReadTokens),
			attribute.Int64(semconv.GenAIUsageCacheWriteTokens, c.rec.CacheWriteTokens))
	}
	if c.rec.OutputKnown {
		kv = append(kv, attribute.Int64(semconv.GenAIUsageOutputTokens, c.rec.OutputTokens))
	}
	if result != resOK {
		kv = append(kv, attribute.String(semconv.ErrorType, result))
	}
	return kv
}

// response runs on the upstream's answer, before its headers go to the client.
func (c *call) response(resp *http.Response, rt route, format modelformat.Format, secret string) error {
	switch {
	case resp.StatusCode >= 500:
		c.breaker.done(outcomeFailure)
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		c.breaker.done(outcomeSuccess)
	default:
		// A 4xx, a 429 or a redirect counts nothing. Its head still ends the head time and frees a probe's
		// place now, not after a slow body.
		c.breaker.done(outcomeNone)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// A redirect is never followed: it could lead the provider key to another host.
		_ = resp.Body.Close()
		return errRedirect
	}
	c.watchEcho(resp, rt, secret)
	c.rec.Status = int64(resp.StatusCode)
	c.rec.ResponseID = resp.Header.Get(generationHeader)
	if resp.StatusCode == http.StatusForbidden {
		resp.Header.Set(gateway.DoNotRetryHeader, gateway.DoNotRetryValue)
	}
	resp.Header.Del("Set-Cookie")
	if resp.StatusCode >= 400 || resp.StatusCode < 200 {
		// An error body carries no usage. It still passes through, and the record keeps the status.
		c.emit(resUpstream, nil)
		return nil
	}
	// The upstream's content type decides the framing of the answer, and so the shape of the error at the bound:
	// it is what the client parses, whatever the request's "stream" said (#1906).
	sse := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	c.rec.Stream = sse
	var t tap
	if sse {
		t = newSSETap(format)
	} else {
		t = newJSONTap(format)
		// A JSON answer is one document: an error cannot follow a part of it. So the gateway reads it whole before
		// it sends the head, and the bound gives a clean 504 (transportError), never a cut 200.
		if err := bufferAnswer(resp); err != nil {
			return err
		}
	}
	tb := &tapBody{rc: resp.Body, tap: t, finish: func(cn counts, complete bool, readErr error, n int64) {
		// Only an openai provider reports the tiers that pricing.ServiceTierFactor knows. Another type,
		// such as an OpenAI-compatible service, names its own tiers, which have no factor here.
		if rt.p.Type != modelformat.ProviderOpenAI {
			cn.tier = ""
		}
		c.finishBody(resp.Request.Context(), cn, complete, readErr, n)
	}}
	if sse {
		tb.bound = &sseBound{ctx: resp.Request.Context(), format: format, max: c.g.o.MaxStream}
	}
	resp.Body = tb
	return nil
}

// watchEcho counts and logs a provider key that the upstream echoes back in a response header or body (#1332,
// ADR 0097 section 15), once per response. It detects only: the bytes reach the agent unchanged (an accepted
// risk for v0.2). The body watch streams with the body and never buffers it. A 1xx answer is not wrapped: a 101
// upgrade needs its body to stay an io.ReadWriteCloser.
func (c *call) watchEcho(resp *http.Response, rt route, secret string) {
	w := newEchoWatch(secret)
	if w == nil || resp.StatusCode < 200 {
		return
	}
	answer := answerError
	if resp.StatusCode < 300 {
		answer = answerSuccess
	}
	status := resp.StatusCode
	var once sync.Once
	report := func(where string) {
		once.Do(func() {
			c.g.o.Metrics.keyEcho(answer)
			// Never the key, the body or a part of them: the provider name, the status and where only.
			c.g.o.Logger.Warn("provider key echoed in a model response", "provider", rt.p.Name, "status", status,
				"in", where)
		})
	}
	for _, vs := range resp.Header {
		if slices.ContainsFunc(vs, func(v string) bool { return strings.Contains(v, secret) }) {
			report("header")
			break
		}
	}
	resp.Body = &echoBody{ReadCloser: resp.Body, watch: w, seen: func() { report("body") }}
}

func (c *call) finishBody(ctx context.Context, cn counts, complete bool, readErr error, n int64) {
	result := resOK
	edit := func(r *gateway.UsageRecord) {
		r.ResponseBytes = n
		r.ServiceTier = cn.tier
		if cn.inKnown {
			r.InputTokens, r.InputKnown = cn.in, true
			r.CacheReadTokens, r.CacheWriteTokens = cn.cacheRead, cn.cacheWrite
		}
		if cn.outKnown {
			r.OutputTokens, r.OutputKnown = cn.out, true
			if cn.reasoningKnown {
				r.ReasoningTokens, r.ReasoningKnown = cn.reasoning, true
			}
		}
		if !complete || readErr != nil {
			if errors.Is(readErr, errMaxEvent) {
				r.Error = failMaxEvent
			} else if maxStreamEnded(ctx) {
				r.Error = failMaxStream
			} else if ctx.Err() != nil || errors.Is(readErr, errClosedEarly) || errors.Is(readErr, context.Canceled) {
				r.Error = failCanceled
			} else {
				r.Error = failUpstream
			}
		}
	}
	if !complete || readErr != nil {
		result = resFailed
		if !maxStreamEnded(ctx) && (ctx.Err() != nil || errors.Is(readErr, errClosedEarly) || errors.Is(readErr, context.Canceled)) {
			result = resCanceled
		}
	}
	c.emit(result, edit)
}

var errRedirect = errors.New("modelgateway: the upstream answered with a redirect")

// transportError answers a request the upstream never answered.
func (c *call) transportError(w http.ResponseWriter, req *http.Request, err error) {
	if maxStreamEnded(req.Context()) {
		// The gateway's own bound, not a failure of the provider: the breaker counts nothing.
		c.emit(resFailed, func(r *gateway.UsageRecord) { r.Status, r.Error = http.StatusGatewayTimeout, failMaxStream })
		if c.rec.Stream {
			// A stream call: the client reads SSE, so the error is one SSE event of the API's shape (#1906). Before
			// the head, c.rec.Stream is the request's "stream"; after a JSON head it is false.
			h := w.Header()
			h.Set("Content-Type", "text/event-stream")
			h.Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = w.Write(streamErrorEvent(c.rec.Format, MaxStreamType, maxStreamText(c.g.o.MaxStream)))
			return
		}
		writeError(w, c.rec.Format, http.StatusGatewayTimeout, 0, MaxStreamType, maxStreamText(c.g.o.MaxStream))
		return
	}
	canceled := req.Context().Err() != nil
	var op *net.OpError
	dial := errors.As(err, &op) && op.Op == "dial"
	// The proxy calls this only before it writes a response head. Without a cancel of the client or a redirect,
	// the provider gave no head: the connect, the TLS handshake or the wait for the head failed (a reset, an
	// EOF, an HTTP/2 stream reset). That is a failure of the provider for its breaker.
	if !canceled && !errors.Is(err, errRedirect) {
		c.breaker.done(outcomeFailure)
	}
	c.emit(map[bool]string{true: resCanceled, false: resUpstream}[canceled], func(r *gateway.UsageRecord) {
		r.Status = http.StatusBadGateway
		r.Upstream = !dial && !errors.Is(err, errRedirect)
		r.Error = failUpstream
		if canceled {
			r.Error, r.Status = failCanceled, 0
		}
	})
	if canceled {
		return
	}
	// A gateway failure is not a refusal: no do-not-retry marker (gateway.DoNotRetry).
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = io.WriteString(w, "upstream unavailable\n")
}

// errMaxStream is the cause of the context of a call that reached the maximum stream length.
var errMaxStream = errors.New("modelgateway: the call reached the maximum stream length")

func maxStreamEnded(ctx context.Context) bool { return errors.Is(context.Cause(ctx), errMaxStream) }

func maxStreamText(bound time.Duration) string {
	return "the model call took longer than the maximum stream length of koinon-gateway (" + bound.String() + ")"
}

// maxBufferedAnswer bounds the JSON answer that bufferAnswer holds. A larger answer passes through as it comes, and
// a bound in its body cuts the connection: the client sees an error, never a clean short 200.
const maxBufferedAnswer = 32 << 20

// bufferAnswer reads a JSON answer whole before the proxy sends its head. When the bound ends the read, it returns
// errMaxStream: the proxy closes the body and calls transportError, which answers 504. Another read error (a client
// that left, a cut upstream) stays in the body, after the bytes that came, as before.
func bufferAnswer(resp *http.Response) error {
	got, err := io.ReadAll(io.LimitReader(resp.Body, maxBufferedAnswer+1))
	if err != nil && maxStreamEnded(resp.Request.Context()) {
		return errMaxStream
	}
	rest := io.Reader(resp.Body)
	if err != nil {
		rest = failedRead{err}
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(got), rest), resp.Body}
	return nil
}

// failedRead is a body part that only returns its error.
type failedRead struct{ err error }

func (f failedRead) Read([]byte) (int, error) { return 0, f.err }

// sseBound ends a stream at the maximum stream length with one error event in the API's shape and then io.EOF, so
// the client gets a clear error and a clean end, not a cut connection. It is part of tapBody, not a reader of its
// own. It holds back the bytes after the last event boundary until their event is whole, so the error event always
// starts on a boundary, and a split event never reaches the client.
type sseBound struct {
	ctx    context.Context
	format modelformat.Format
	max    time.Duration

	held []byte // the start of an event that is not whole yet, at most MaxEventSize bytes
	out  []byte // whole events that did not fit in the caller's buffer
	end  error  // the error to return once out is sent: io.EOF, or the upstream's error
	// tooLarge is set when an open event grew past MaxEventSize and the bound ended the stream.
	tooLarge bool
}

// pending returns what is left to send. ok is false when the caller must read the upstream.
func (s *sseBound) pending(p []byte) (n int, ok bool, err error) {
	if len(s.out) > 0 {
		n = copy(p, s.out)
		s.out = s.out[n:]
		return n, true, nil
	}
	if s.end != nil {
		return 0, true, s.end
	}
	return 0, false, nil
}

// after takes the result of one upstream read into p and returns what to send from p now.
func (s *sseBound) after(p []byte, n int, err error) (int, error) {
	// The held bytes hold no boundary, so only the new bytes and the 3 before them (a boundary split across two
	// reads) are searched: a long event costs one pass, not one pass per read.
	from := max(len(s.held)-3, 0)
	data := append(s.held, p[:n]...)
	cut := 0
	if c := eventBoundary(data[from:]); c > 0 {
		cut = from + c
	}
	ready := data[:cut:cut]
	if cut > 0 {
		s.held = append([]byte(nil), data[cut:]...)
	} else {
		s.held = data
	}
	if err == nil && len(s.held) > MaxEventSize {
		// An open event is held up to MaxEventSize bytes. A longer one ends the stream as the bound does: the
		// event is dropped and the error event starts on a boundary.
		ready = append(ready, streamErrorEvent(s.format, MaxEventType, maxEventText)...)
		s.held, s.end, s.tooLarge = nil, io.EOF, true
	}
	if err != nil {
		if !errors.Is(err, io.EOF) && maxStreamEnded(s.ctx) {
			// The open event is dropped: the error event starts on a boundary.
			ready = append(ready, streamErrorEvent(s.format, MaxStreamType, maxStreamText(s.max))...)
			err = io.EOF
		} else {
			ready = append(ready, s.held...)
		}
		s.held, s.end = nil, err
	}
	k := copy(p, ready)
	s.out = append(s.out[:0], ready[k:]...)
	if len(s.out) == 0 && s.end != nil {
		return k, s.end
	}
	return k, nil
}

// maxEventText is the message of the error event at MaxEventSize.
var maxEventText = "a stream event is longer than the gateway's maximum event size of " + strconv.Itoa(MaxEventSize) + " bytes"

// eventBoundary is the end of the last blank line in data, which ends an SSE event, or 0.
func eventBoundary(data []byte) int {
	end := 0
	for _, sep := range []string{"\n\n", "\r\n\r\n", "\r\r"} {
		if i := bytes.LastIndex(data, []byte(sep)); i >= 0 {
			end = max(end, i+len(sep))
		}
	}
	return end
}

// streamErrorEvent is one SSE error event of the format, as the provider APIs send one mid-stream.
func streamErrorEvent(format modelformat.Format, typ, text string) []byte {
	msg := typ + ": " + text
	switch format {
	case modelformat.Anthropic:
		return []byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"" + typ + "\",\"message\":\"" + msg + "\"}}\n\n")
	case modelformat.Responses:
		return []byte("event: error\ndata: {\"type\":\"error\",\"code\":\"" + typ + "\",\"message\":\"" + msg + "\",\"param\":null}\n\n")
	default:
		return []byte("data: {\"error\":{\"type\":\"" + typ + "\",\"code\":\"" + typ + "\",\"message\":\"" + msg + "\"}}\n\n")
	}
}
