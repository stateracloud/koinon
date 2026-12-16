// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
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
	"github.com/stateracloud/koinon/internal/gateway/failkind"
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

// refuse answers a request that the gateway refuses itself, before a provider is chosen: it counts the reason
// and writes the rate-limited Info line with the agent ("" before the key is known).
func (g *Gateway) refuse(w http.ResponseWriter, status int, text, reason, agent string) {
	g.refused(reason, agent)
	w.Header().Set(gateway.DoNotRetryHeader, gateway.DoNotRetryValue)
	http.Error(w, text, status)
}

func (g *Gateway) refused(reason, agent string, attrs ...any) {
	g.o.Metrics.request(resRefused, ptypeNone)
	g.o.Metrics.refusal(reason)
	g.refl.write(reason, agent, attrs...)
}

// refuseActor answers an actor JWT that is not accepted. A 503 (no issuer keys) is not final. The line names the
// check that refused it (gateway.ActorRefusal.Reason, a fixed set).
func (g *Gateway) refuseActor(w http.ResponseWriter, r *gateway.ActorRefusal) {
	if r.Final {
		w.Header().Set(gateway.DoNotRetryHeader, gateway.DoNotRetryValue)
	} else {
		w.Header().Set("Retry-After", "5")
	}
	g.refused(refActorToken, "", "actor_reason", r.Reason, "status", r.Status)
	http.Error(w, r.Text, r.Status)
}

// refuseBudget answers a key whose spend reached its limit: 429 budget_exceeded. The provider is not
// called. A final refusal (the whole amount is spent) is marked final, and its Retry-After is the time
// until the window ends, which a consumer with a cap reads as final; a limit without a window sends
// none (only a new limit resets it). A refusal that is not final (only this copy's share is spent,
// #1778) has no marker and waits the ledger's push interval, so the caller retries after the next push.
func (g *Gateway) refuseBudget(w http.ResponseWriter, format modelformat.Format, ptype string, wait time.Duration, final bool) {
	g.o.Metrics.request(resBudget, ptype)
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
func (g *Gateway) refuseUnavailable(w http.ResponseWriter, format modelformat.Format, ptype string, wait time.Duration) {
	g.o.Metrics.request(resUnavailable, ptype)
	writeError(w, format, http.StatusServiceUnavailable, max(wait, time.Second), gateway.ProviderUnavailableType,
		gateway.ProviderUnavailableText)
}

// refuseBusy answers a call over a cap of the copy (#1836): 503 gateway_busy with Retry-After, in the error shape of
// the format. It carries no do-not-retry marker: a retry after the wait is useful. The provider is not called.
func (g *Gateway) refuseBusy(w http.ResponseWriter, format modelformat.Format, full string) {
	g.o.Metrics.request(resBusy, ptypeNone)
	g.o.Metrics.refusedBusy(full)
	text := busyCallsText
	if full == capBytes {
		text = busyBytesText
	}
	writeError(w, format, http.StatusServiceUnavailable, busyWait, BusyType, text)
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
	// The arrival of the call: the body read timeout and the maximum stream length count from it (#1835, #1836). Both
	// are deadlines of the connection and of the context, which read the real clock, so the arrival is read from the
	// real clock too, not from Options.Now.
	arrival := time.Now()
	arrived := g.o.Now()
	if g.draining() {
		g.refused(refDraining, "")
		w.Header().Set("Retry-After", "1")
		http.Error(w, "draining", http.StatusServiceUnavailable)
		return
	}
	query, _ := url.QueryUnescape(r.URL.RawQuery)
	if strings.Contains(r.URL.String(), gateway.KeyPrefix) || strings.Contains(query, gateway.KeyPrefix) ||
		strings.Contains(r.URL.Path, gateway.KeyPrefix) || keyInOtherHeader(r.Header) {
		g.refuse(w, http.StatusForbidden, "refused: a gateway key belongs in the Authorization header only", refKeyElsewhere, "")
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		g.refuse(w, http.StatusUnauthorized, "refused: no gateway key", refNoKey, "")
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
			g.refuseActor(w, refusal)
			return
		}
		// The key, and so the run of the usage record, is fixed here: a request that is still in flight
		// when its run ends is charged to that run (ADR 0073 decision 7).
		var which string
		if key, which, ok = snap.actorKey(agent, run); !ok {
			g.refuse(w, http.StatusForbidden, "refused: the agent has no gateway key", refNoAgentKey, agent.String())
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
		g.refuse(w, http.StatusUnauthorized, "refused: unknown gateway key", refUnknownKey, "")
		return
	}
	who := key.Agent.String()
	format, ok := gateway.FormatOfPath(r.URL.Path)
	if !ok {
		g.refuse(w, http.StatusNotFound, "refused: no such route", refNoRoute, who)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		g.refuse(w, http.StatusMethodNotAllowed, "refused: POST only", refMethod, who)
		return
	}
	// The caps of the copy (#1836): a slot for the call, then its request body in the byte budget. A call over a cap
	// is refused before the budget check and before the provider is called. The slot and the bytes stay taken until
	// the answer ends.
	m := g.lim.admit()
	if m == nil {
		g.refuseBusy(w, format, capCalls)
		return
	}
	defer m.close()
	if r.ContentLength > maxRequestBody {
		g.refuse(w, http.StatusRequestEntityTooLarge, "refused: the request body is too large or unreadable", refTooLarge, who)
		return
	}
	// The whole body read has a deadline (#1836): a body that is not read whole in time gives back its slot and its
	// bytes. A server without read deadlines (a test recorder) reads without one.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(arrival.Add(min(g.o.BodyReadTimeout, g.o.MaxStream)))
	body, err := readMetered(http.MaxBytesReader(w, r.Body, maxRequestBody), maxRequestBody+1, r.ContentLength, m, partRequest)
	_ = rc.SetReadDeadline(time.Time{})
	if errors.Is(err, errBudget{}) {
		g.refuseBusy(w, format, capBytes)
		return
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		// Not final: the same call with a body that arrives in time is served. So no do-not-retry marker.
		g.refused(refBodyTimeout, who)
		w.Header().Set("Connection", "close")
		http.Error(w, "refused: the request body was not read whole in time", http.StatusRequestTimeout)
		return
	}
	if err != nil {
		g.refuse(w, http.StatusRequestEntityTooLarge, "refused: the request body is too large or unreadable", refTooLarge, who)
		return
	}
	// The body is read once: the members below and the upstream body are parts of it, not copies (#1836).
	if !json.Valid(body) {
		g.refuse(w, http.StatusBadRequest, "refused: the body is not a JSON object", refNotJSON, who)
		return
	}
	members, ok, over := topMembers(body)
	switch over {
	case overMembers:
		g.refuse(w, http.StatusBadRequest, "refused: the body has more than "+strconv.Itoa(MaxTopMembers)+" top-level members", refTooLarge, who)
		return
	case overKeyBytes:
		g.refuse(w, http.StatusBadRequest, "refused: the body has a member key longer than "+strconv.Itoa(MaxKeyBytes)+" bytes", refTooLarge, who)
		return
	}
	if !ok {
		g.refuse(w, http.StatusBadRequest, "refused: the body is not a JSON object", refNotJSON, who)
		return
	}
	fields := make(map[string]json.RawMessage, len(members))
	for _, mb := range members {
		fields[mb.key] = mb.value
	}
	var model string
	_ = json.Unmarshal(fields["model"], &model)
	rt, ok := snap.resolve(key.Agent, model)
	// No translation (ADR 0069): a model is served on the route of its own format only.
	if !ok || rt.m.Format != format {
		g.refuse(w, http.StatusNotFound, "refused: model_not_found", refModelNotFound, who)
		return
	}
	// The budget stop. It runs after the key and the model are known, so a key that is not loaded
	// yet is an unknown key (401), never a budget refusal.
	ptype := providerType(rt.p.Type)
	if refused, wait, final := g.overBudget(key.Agent); refused {
		g.refuseBudget(w, format, ptype, wait, final)
		return
	}
	rendering, _ := gateway.RenderingOf(rt.m)
	// A field is refused with any value, null included, and in any casing of its name: a provider
	// that reads a name without regard to case must not find a refused field the gateway let pass.
	for k := range fields {
		for _, f := range rendering.Reject {
			if strings.EqualFold(k, f) {
				g.refuse(w, http.StatusForbidden, "refused: the field "+f+" is not allowed", refField, who)
				return
			}
		}
	}
	if text := requestRuleRefusal(fields, rendering); text != "" {
		g.refuse(w, http.StatusForbidden, text, refRequestRule, who)
		return
	}
	var stream bool
	_ = json.Unmarshal(fields["stream"], &stream)
	// The rewrite writes the kept tools over the tools list in place (keepClientTools): nothing reads that list after
	// it but the upstream.
	out, err := rewriteBody(members, rendering, rt, stream)
	switch {
	case errors.Is(err, errTooManyTools):
		g.refuse(w, http.StatusForbidden, refusedTooManyItems, refRequestRule, who)
		return
	case errors.Is(err, errToolTooManyMembers), errors.Is(err, errToolLongKey):
		g.refuse(w, http.StatusBadRequest, err.Error(), refField, who)
		return
	case err != nil:
		g.refuse(w, http.StatusBadRequest, "refused: the body cannot be rewritten", refRewrite, who)
		return
	}
	secret, err := g.providerKey(rt.p)
	if err != nil {
		// Fail closed: the request is not sent without the provider's key. A gateway fault, not a refusal.
		g.o.Logger.Error("provider key unreadable", "result", resGateway, "provider", rt.p.Name, "provider_type", ptype)
		g.o.Metrics.request(resGateway, ptype)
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
		g.refuseUnavailable(w, format, ptype, wait)
		return
	}
	// A path that reached no outcome below (a redirect, a call the proxy never sent) counts nothing.
	defer tk.done(outcomeNone)
	c := &call{
		g: g, arrived: arrived, sent: g.o.Now(), agent: key.Agent, price: rt.price, breaker: tk, meter: m,
		provider: rt.p.Name, ptype: ptype, attempt: attemptOf(r.Header),
		rec: gateway.UsageRecord{
			RequestID: uuid.NewString(), KeyID: key.ID, Agent: key.Agent, Run: key.Run, Time: g.o.Now(),
			Model: rt.m.Name, Format: format, Stream: stream, UpstreamKnown: true, Upstream: true,
			MaxTokens: maxTokens, RequestBytes: int64(len(body)), ResponseBytes: -1,
		},
	}
	// The maximum stream length bounds the whole call from its arrival (#1835): the upstream request ends at the bound, and the
	// answer ends with an error in the API's shape (boundedStream, transportError).
	ctx, stop := context.WithDeadlineCause(r.Context(), arrival.Add(g.o.MaxStream), errMaxStream)
	defer stop()
	if g.o.Tracer != nil {
		ctx, c.span = g.o.Tracer.Start(ctx, semconv.SpanName(semconv.OperationChat, c.rec.Model),
			trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(c.startAttributes(rt.p.Type)...))
		defer c.span.End()
	}
	base, _ := url.Parse(rt.p.BaseURL)
	target := base.JoinPath(strings.TrimPrefix(r.URL.Path, "/v1"))
	rp := &httputil.ReverseProxy{
		Transport:     g.o.HTTPClient.Transport,
		FlushInterval: -1,
		// The proxy's own lines carry the error text, which can name a host or a path: they stay at Debug.
		// transportError writes the line of the failure with its kind (issue #1840).
		ErrorLog: slog.NewLogLogger(g.o.Logger.Handler(), slog.LevelDebug),
		Rewrite: func(pr *httputil.ProxyRequest) {
			c.sent = g.o.Now()
			pr.Out.URL, pr.Out.Host = target, target.Host
			pr.Out.URL.RawQuery = ""
			parts := slices.Clone(out) // a net.Buffers read consumes its slice
			pr.Out.Body, pr.Out.ContentLength = io.NopCloser(&parts), bufsLen(out)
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

// rewriteBody applies the rendering's body rules (gateway.Rendering.Body) to the members of the request body and
// returns the upstream body in parts. It changes only the members that a rule names (#1836): every other member goes
// upstream as the client wrote it, as a part of the request body and not a copy. A member that a rule adds comes last.
// The members have one member for each key (topMembers).
func rewriteBody(ms []jsonMember, r gateway.Rendering, rt route, stream bool) (net.Buffers, error) {
	ms = slices.Clone(ms)
	for _, bf := range r.Body {
		switch bf.Field {
		case "stream_options":
			if stream {
				ms = setMember(ms, bf.Field, []byte(`{"include_usage":true}`))
			} else {
				ms = slices.DeleteFunc(ms, func(m jsonMember) bool { return m.key == bf.Field })
			}
		case "tools":
			// The filter reads the key "tools"; a key that differs only in casing goes, as for store,
			// so the upstream finds one tools list, the filtered one.
			ms = slices.DeleteFunc(ms, func(m jsonMember) bool { return m.key != bf.Field && strings.EqualFold(m.key, bf.Field) })
			if i := slices.IndexFunc(ms, func(m jsonMember) bool { return m.key == bf.Field }); i >= 0 {
				kept, err := keepClientTools(ms[i].value, r.Tools)
				if err != nil {
					return nil, err
				}
				ms[i].value = kept
			}
		case "store":
			// The API's default is true, so the field is always set. A key that differs only in
			// casing goes too: the upstream must find one store, and it is false.
			ms = slices.DeleteFunc(ms, func(m jsonMember) bool { return strings.EqualFold(m.key, bf.Field) })
			ms = setMember(ms, bf.Field, []byte(`false`))
		case "service_tier":
			// A tier above the default costs more than the model's price. OpenAI serves a request without
			// the field at the tier its project defaults to, which can be priority, so an openai provider
			// is asked for the default tier. Another type may not accept that value; without the field it
			// serves its own default tier.
			ms = slices.DeleteFunc(ms, func(m jsonMember) bool { return strings.EqualFold(m.key, bf.Field) })
			if rt.p.Type == modelformat.ProviderOpenAI {
				ms = setMember(ms, bf.Field, []byte(`"default"`))
			}
		}
	}
	if rt.m.Guard {
		over := gateway.GuardOverrides()
		for _, k := range slices.Sorted(maps.Keys(over)) {
			b, err := json.Marshal(over[k])
			if err != nil {
				return nil, err
			}
			ms = setMember(ms, k, b)
		}
	}
	return encodeMembers(ms), nil
}

// setMember sets the value of the member key, or adds the member at the end.
func setMember(ms []jsonMember, key string, value []byte) []jsonMember {
	if i := slices.IndexFunc(ms, func(m jsonMember) bool { return m.key == key }); i >= 0 {
		ms[i].value = value
		return ms
	}
	rawKey, _ := json.Marshal(key) // a string always encodes
	return append(ms, jsonMember{rawKey: rawKey, key: key, value: value})
}

var (
	jsonOpen  = []byte("{")
	jsonClose = []byte("}")
	jsonComma = []byte(",")
	jsonColon = []byte(":")
)

// encodeMembers writes the object of the members in order, as parts.
func encodeMembers(ms []jsonMember) net.Buffers {
	out := make(net.Buffers, 0, 4*len(ms)+2)
	sep := jsonOpen
	for _, m := range ms {
		out = append(out, sep, m.rawKey, jsonColon, m.value)
		sep = jsonComma
	}
	if len(ms) == 0 {
		out = append(out, jsonOpen)
	}
	return append(out, jsonClose)
}

// bufsLen is the length of the parts together.
func bufsLen(b net.Buffers) int64 {
	var n int64
	for _, p := range b {
		n += int64(len(p))
	}
	return n
}

// The refusals of the tools filter that differ from "the body cannot be rewritten" (400).
var (
	// errTooManyTools is a tools list with more than MaxListItems tools. It is refused as the request rules refuse
	// such a list: 403 with refusedTooManyItems.
	errTooManyTools = errors.New(refusedTooManyItems)
	// errToolTooManyMembers is a tool with more than MaxTopMembers members (400).
	errToolTooManyMembers = errors.New("refused: a tool has more than " + strconv.Itoa(MaxTopMembers) + " members")
	// errToolLongKey is a tool with a member key longer than MaxKeyBytes as written (400).
	errToolLongKey = errors.New("refused: a tool has a member key longer than " + strconv.Itoa(MaxKeyBytes) + " bytes")
)

// keepClientTools keeps the tools the agent's harness runs itself, as the format's keep-list says.
// Everything else is a tool the provider runs. A null list is an empty list: the result is [].
//
// The filter holds one tool at a time (#1836). It walks the list as the request rules walk a list
// (walkItems, at most MaxListItems tools), and reads a tool as the handler reads the body (objectMembers,
// at most MaxTopMembers members and keys of at most MaxKeyBytes). It writes the kept tools over the list, in
// place, and returns the part of raw that holds them: raw is a part of the request body, and nothing is copied
// out of it. The bytes of raw past the result are not the client's after the call.
func keepClientTools(raw json.RawMessage, keep gateway.ToolKeep) (json.RawMessage, error) {
	if string(raw) == "null" {
		return json.RawMessage(`[]`), nil
	}
	if len(raw) == 0 || raw[0] != '[' {
		return nil, errors.New("modelgateway: the tools value is not a list")
	}
	// w is where the next kept byte goes. A tool is written at or before its own place, so the walk never reads a
	// byte that a write changed.
	w := 1
	var err error
	_, tooMany := walkItems(raw, func(t json.RawMessage) bool {
		// The keys are read exactly: Go's decoding into a struct would also take "Type" for "type", which the
		// provider does not. A key that is there twice has the last value, as json.Unmarshal gives it.
		ms, dup, ok, over := objectMembers(t)
		switch {
		case over == overMembers:
			err = errToolTooManyMembers
			return false
		case over == overKeyBytes:
			err = errToolLongKey
			return false
		case !ok:
			err = errors.New("modelgateway: a tool is not an object")
			return false
		}
		var typ *string
		cased := false // a type key in another casing
		for _, m := range ms {
			switch {
			case m.key == "type":
				// A null type is no type. A type that is not a string refuses the request where the keep-list
				// says so, and drops the tool otherwise.
				if json.Unmarshal(m.value, &typ) != nil {
					if keep.StrictType {
						err = errors.New("modelgateway: a tool type is not a string")
						return false
					}
					return true
				}
			case strings.EqualFold(m.key, "type"):
				cased = true
			}
		}
		if !keep.Keeps(typ) || cased {
			return true
		}
		if w > 1 {
			raw[w] = ','
			w++
		}
		if !dup {
			w += copy(raw[w:], t)
			return true
		}
		// A tool with a key twice reads differently to parsers that keep the first value and to those that keep the
		// last, as Go does: such a tool goes upstream as the gateway read it, one member for each key.
		if w, ok = writeMembers(raw, w, ms); !ok {
			err = errors.New("modelgateway: a tool with a key twice does not fit in its place")
			return false
		}
		return true
	})
	switch {
	case err != nil:
		return nil, err
	case tooMany:
		return nil, errTooManyTools
	}
	raw[w] = ']'
	return raw[:w+1], nil
}

// writeMembers writes the JSON object of the members ms over raw, from w on, and returns the end of what it wrote. The
// values of ms are parts of raw at or after w, in order, and a key is a part of raw before its value or a new slice.
// Each value moves to its own place or before it, so no part is written over before it is read. ok is false, and the
// write stops, when a member does not fit before the place of its value: a key written again can be longer than the
// key as it was written.
func writeMembers(raw []byte, w int, ms []jsonMember) (end int, ok bool) {
	// at is the place in raw of a part of it.
	at := func(p []byte) int { return cap(raw) - cap(p) }
	raw[w] = '{'
	w++
	for i, m := range ms {
		sep := 0
		if i > 0 {
			sep = 1
		}
		if w+sep+len(m.rawKey)+1 > at(m.value) {
			return w, false
		}
		if sep == 1 {
			raw[w] = ','
			w++
		}
		w += copy(raw[w:], m.rawKey)
		raw[w] = ':'
		w++
		w += copy(raw[w:], m.value)
	}
	raw[w] = '}'
	return w + 1, true
}

// call is the state of one proxied request.
type call struct {
	g *Gateway
	// arrived is when the request reached the gateway, sent when the gateway sent it to the provider, and
	// firstByte when the first bytes of a streamed answer's body came (zero before, and for an answer that is
	// not a stream). They give the times of the call (#1839).
	arrived, sent, firstByte time.Time
	span                     trace.Span
	rec                      gateway.UsageRecord
	once                     sync.Once
	// agent and price are the agent and the model's price. The call is charged against the agent's
	// limit in force when it ends.
	agent gateway.AgentRef
	price pricing.Price
	// breaker takes the outcome of the call for the breaker of its provider entry: at the response head, or
	// when no head came. What happens after the head (a cut stream) never counts.
	breaker *ticket
	// meter holds the call's slot and its bytes in the caps of the copy (#1836). The answer reserves its buffer here.
	meter *meter
	// provider, ptype and attempt name the call in the line of a failure: the provider entry, its type label
	// and the client's try (attemptOf; 0 when the client did not say).
	provider string
	ptype    string
	attempt  int
	// status and kind are the cause of a failure for its line: the provider's status, or the kind of the
	// transport error.
	status int
	kind   failkind.Kind
}

// retryCountHeader is the retry count that the OpenAI and Anthropic SDKs send: 0 on the first try.
const retryCountHeader = "X-Stainless-Retry-Count"

// attemptOf is the client's try of this request, from 1, or 0 when the client did not send a count. The header
// is only read here: it is not on the forward list.
func attemptOf(h http.Header) int {
	n, err := strconv.Atoi(h.Get(retryCountHeader))
	if err != nil || n < 0 || n > 1000 {
		return 0
	}
	return n + 1
}

// failed reports whether a result is a failure of the provider or of the connection to it.
func failed(result string) bool {
	switch result {
	case resProvider429, resProvider4xx, resProvider5xx, resRedirect, resConnect, resUpstream:
		return true
	}
	return false
}

// statusResult is the result of an answer with an error status.
func statusResult(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return resProvider429
	case status >= 400 && status < 500:
		return resProvider4xx
	case status >= 300 && status < 400:
		return resRedirect
	}
	return resProvider5xx // 5xx, and a status below 200 that a provider should never send
}

// transportResult is the result of a call that got no answer head: connect_error when the gateway could not
// reach the provider, else upstream_error.
func transportResult(k failkind.Kind) string {
	switch k {
	case failkind.Connect, failkind.ConnectTimeout, failkind.DNS, failkind.TLS, failkind.Policy:
		return resConnect
	}
	return resUpstream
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
		c.g.o.Metrics.request(result, c.ptype)
		if failed(result) {
			c.logFailure(result)
		}
		end := c.g.o.Now()
		c.rec.Duration = end.Sub(c.arrived)
		if !c.firstByte.IsZero() {
			c.rec.TTFT = c.firstByte.Sub(c.arrived)
		}
		c.g.o.Metrics.latency(result, c.ptype, c.rec.Format, c.rec.Duration, end.Sub(c.sent), c.rec.TTFT)
		c.charge() // before the record leaves, so the agent's next call already sees the spend
		if c.span != nil {
			c.span.SetAttributes(c.endAttributes(result)...)
			if result != resOK {
				c.span.SetStatus(codes.Error, result)
			}
		}
		if c.g.o.Sink != nil {
			c.g.o.Sink(c.rec)
		}
	})
}

// startAttributes are the attributes of the call's span that are known when it starts. The span is the
// gen_ai.client.inference span of the conventions (semconv.Commit). It names the agent, the run and the request
// by ID only: never the org slug and never the name of the org's provider entry. The provider is its type.
func (c *call) startAttributes(providerType string) []attribute.KeyValue {
	if providerType == "" {
		providerType = semconv.ProviderOther
	}
	a := []attribute.KeyValue{
		attribute.String(semconv.GenAIOperationName, semconv.OperationChat),
		attribute.String(semconv.GenAIProviderName, providerType),
		attribute.String(semconv.GenAIRequestModel, c.rec.Model),
		attribute.Bool(semconv.GenAIRequestStream, c.rec.Stream),
		attribute.String(semconv.GenAIAgentID, c.rec.Agent.Name),
		attribute.String(semconv.KoinonRequest, c.rec.RequestID),
	}
	if c.rec.Run != "" {
		a = append(a, attribute.String(semconv.KoinonRun, c.rec.Run))
	}
	if c.rec.MaxTokens > 0 {
		a = append(a, attribute.Int64(semconv.GenAIRequestMaxTokens, c.rec.MaxTokens))
	}
	return a
}

// endAttributes are the attributes of the call's span from its finished record: the usage the provider reported,
// the status and, on an error, its class.
func (c *call) endAttributes(result string) []attribute.KeyValue {
	r := c.rec
	var a []attribute.KeyValue
	if r.Status != 0 {
		a = append(a, attribute.Int64(semconv.HTTPResponseStatusCode, r.Status))
	}
	if r.ResponseID != "" {
		a = append(a, attribute.String(semconv.GenAIResponseID, r.ResponseID))
	}
	if r.InputKnown {
		a = append(a, attribute.Int64(semconv.GenAIUsageInputTokens, r.InputTokens))
	}
	if r.OutputKnown {
		a = append(a, attribute.Int64(semconv.GenAIUsageOutputTokens, r.OutputTokens))
	}
	if r.CacheReadTokens > 0 {
		a = append(a, attribute.Int64(semconv.GenAIUsageCacheReadTokens, r.CacheReadTokens))
	}
	if r.CacheWriteTokens > 0 {
		a = append(a, attribute.Int64(semconv.GenAIUsageCacheWriteTokens, r.CacheWriteTokens))
	}
	if r.ReasoningKnown {
		a = append(a, attribute.Int64(semconv.GenAIUsageReasoningTokens, r.ReasoningTokens))
	}
	if result != resOK {
		// The provider's HTTP status when it sent an error, else the gateway's own class of the failure.
		errType := result
		if r.Status >= 400 {
			errType = strconv.FormatInt(r.Status, 10)
		}
		a = append(a, attribute.String(semconv.ErrorType, errType))
	}
	return a
}

// logFailure writes the one line of a failed call: the result, the provider entry and its type, the cause (the
// status or the kind of the transport error, when the call has one) and the client's try. Never the error text, a
// header or a key, and never a key with an empty value.
func (c *call) logFailure(result string) {
	args := []any{"result", result, "provider", c.provider, "provider_type", c.ptype}
	switch {
	case c.status != 0:
		args = append(args, "status", c.status)
	case c.kind != "":
		args = append(args, "error_kind", string(c.kind))
	}
	if c.attempt > 0 {
		args = append(args, "attempt", c.attempt)
	}
	c.g.o.Logger.Warn("model request failed", args...)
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
		c.status = resp.StatusCode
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
		c.status = resp.StatusCode
		c.emit(statusResult(resp.StatusCode), nil)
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
		if err := c.bufferAnswer(resp); err != nil {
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
		tb.first = func() { c.firstByte = c.g.o.Now() }
		tb.bound = &sseBound{
			ctx: resp.Request.Context(), format: format, max: c.g.o.MaxStream, meter: c.meter,
			unbuffered: func() { c.g.o.Metrics.answerUnbuffered(unbufferedEvent) },
		}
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
	result := resCanceled
	switch {
	case errors.Is(err, errRedirect):
		result = resRedirect // c.status holds the redirect's status
	case !canceled:
		c.kind = failkind.Of(err)
		result = transportResult(c.kind)
	}
	// The proxy calls this only before it writes a response head. Without a cancel of the client or a redirect,
	// the provider gave no head: the connect, the TLS handshake or the wait for the head failed (a reset, an
	// EOF, an HTTP/2 stream reset). That is a failure of the provider for its breaker.
	if !canceled && !errors.Is(err, errRedirect) {
		c.breaker.done(outcomeFailure)
	}
	c.emit(result, func(r *gateway.UsageRecord) {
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
//
// The buffer is in the byte budget of the copy (#1836): it reserves each growth before it makes it. When the budget
// has no room, the read stops there, and the rest of the answer passes through as it comes, as an answer longer than
// maxBufferedAnswer does. The call does not fail; only the clean 504 at the bound is lost for that answer.
func (c *call) bufferAnswer(resp *http.Response) error {
	got, err := readMetered(resp.Body, maxBufferedAnswer+1, resp.ContentLength, c.meter, partAnswer)
	if errors.Is(err, errBudget{}) {
		c.g.o.Metrics.answerUnbuffered(unbufferedJSON)
		err = nil
	}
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
//
// The held event is in the byte budget of the copy (#1836): the buffer reserves each growth before it makes it. When
// the budget has no room, the event passes through as it comes, until an event ends. If the bound ends the stream
// while a part of an event is sent, no error event can start on a boundary: the read error stays, and the proxy cuts
// the connection, so the client sees an error, never a clean short end.
type sseBound struct {
	ctx    context.Context
	format modelformat.Format
	max    time.Duration
	// meter reserves the bytes that the bound holds (nil: no budget). unbuffered, when set, is called for each event
	// that the budget had no room to hold.
	meter      *meter
	unbuffered func()

	held []byte   // the start of an event that is not whole yet, at most MaxEventSize bytes
	out  [][]byte // the bytes to send, in order, that did not fit in the caller's buffer
	// outMem is the size of the buffers that out keeps: a part of out can be a whole old held buffer.
	outMem int
	end    error // the error to return once out is sent: io.EOF, or the upstream's error
	// passing is set while a part of an open event is sent: the bytes sent end inside an event.
	passing bool
	// tooLarge is set when an open event grew past MaxEventSize and the bound ended the stream.
	tooLarge bool
}

// pending returns what is left to send. ok is false when the caller must read the upstream.
func (s *sseBound) pending(p []byte) (n int, ok bool, err error) {
	if len(s.out) > 0 {
		n = s.send(p)
		s.reserve()
		return n, true, nil
	}
	if s.end != nil {
		return 0, true, s.end
	}
	return 0, false, nil
}

// send copies the start of out into p.
func (s *sseBound) send(p []byte) int {
	n := 0
	for len(s.out) > 0 && n < len(p) {
		c := copy(p[n:], s.out[0])
		n += c
		if s.out[0] = s.out[0][c:]; len(s.out[0]) == 0 {
			s.out = s.out[1:]
		}
	}
	if len(s.out) == 0 {
		s.out, s.outMem = nil, 0
	}
	return n
}

// reserve makes the reservation of the bound the bytes that it keeps now. It is a shrink, or a growth of at most one
// read, which stays outside the budget when the budget has no room (the call cap bounds it: MaxCallFixedBytes).
func (s *sseBound) reserve() {
	s.meter.set(partAnswer, int64(cap(s.held)+s.outMem))
}

// room makes the held buffer large enough for n more bytes. It reserves the old and the new buffer first, as both are
// live while the bytes are copied, and then gives back the old one. It reports false when the budget has no room.
func (s *sseBound) room(n int) bool {
	need := len(s.held) + n
	if need <= cap(s.held) {
		return true
	}
	size := max(need, min(2*cap(s.held), MaxEventSize+n), 4<<10)
	if size > MaxEventSize/2 {
		// The last growth: from at most half of MaxEventSize to MaxEventSize and this read. An event thus never holds
		// more than 1.5 × MaxEventSize and two reads while it copies (ADR 0097, amendment of 2026-12-14).
		size = max(need, MaxEventSize+n)
	}
	if !s.meter.set(partAnswer, int64(cap(s.held)+size+s.outMem)) {
		return false
	}
	grown := make([]byte, len(s.held), size)
	copy(grown, s.held)
	s.held = grown
	s.meter.set(partAnswer, int64(size+s.outMem))
	return true
}

// after takes the result of one upstream read into p and returns what to send from p now.
func (s *sseBound) after(p []byte, n int, err error) (int, error) {
	hold := !s.passing && s.room(n)
	if !hold && !s.passing && s.unbuffered != nil {
		s.unbuffered()
	}
	if hold {
		// The held bytes hold no boundary, so only the new bytes and the 3 before them (a boundary split across two
		// reads) are searched: a long event costs one pass, not one pass per read.
		from := max(len(s.held)-3, 0)
		data := append(s.held, p[:n]...) // room made the space: no new buffer
		cut := 0
		if c := eventBoundary(data[from:]); c > 0 {
			cut = from + c
		}
		if cut > 0 {
			s.out = append(s.out, data[:cut]) // the whole events, not a copy of them
			s.outMem += cap(data)
			s.held = append([]byte(nil), data[cut:]...)
		} else {
			s.held = data
		}
		if err == nil && len(s.held) > MaxEventSize {
			// An open event is held up to MaxEventSize bytes. A longer one ends the stream as the bound does: the
			// event is dropped and the error event starts on a boundary.
			s.out = append(s.out, streamErrorEvent(s.format, MaxEventType, maxEventText))
			s.held, s.end, s.tooLarge = nil, io.EOF, true
		}
	} else {
		// The held bytes and the new ones go out as they are. The few bytes before the new ones find a boundary split
		// across two reads.
		edge := s.held[max(len(s.held)-3, 0):]
		probe := append(append(make([]byte, 0, len(edge)+n), edge...), p[:n]...) // p is the caller's buffer
		if len(probe) > 0 {
			s.passing = eventBoundary(probe) != len(probe)
		}
		if len(s.held) > 0 {
			s.out = append(s.out, s.held)
			s.outMem += cap(s.held)
		}
		if n > 0 {
			s.out = append(s.out, probe[len(edge):])
			s.outMem += cap(probe)
		}
		s.held = nil
	}
	if err != nil {
		switch {
		case errors.Is(err, io.EOF) || !maxStreamEnded(s.ctx):
			if len(s.held) > 0 {
				s.out = append(s.out, s.held)
				s.outMem += cap(s.held)
			}
		case !s.passing:
			// The open event is dropped: the error event starts on a boundary.
			s.out = append(s.out, streamErrorEvent(s.format, MaxStreamType, maxStreamText(s.max)))
			err = io.EOF
		}
		s.held, s.end = nil, err
	}
	k := s.send(p)
	s.reserve()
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
