// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credkind"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// progressArgs are the arguments of the tools of progressUpstream.
type progressArgs struct {
	Steps      int    `json:"steps,omitempty"`
	IntervalMS int    `json:"interval_ms,omitempty"`
	Text       string `json:"text,omitempty"`
	Token      string `json:"token,omitempty"`
}

// progressUpstream is an MCP server with tools that send progress notifications with the token of their call:
//   - progress sends steps notifications "<text> <i>", interval_ms apart, then answers "done <text>";
//   - flood sends a notification of 2 KiB every 20 ms until the spec ends;
//   - gate sends one notification and answers when the spec closes open;
//   - burst sends steps notifications "<text> <i>" at once, then answers "done <text>" at once;
//   - send sends one notification "<text>" with the token given in its arguments, then answers "sent".
type progressUpstream struct {
	srv  *httptest.Server
	open chan struct{}
	stop chan struct{} // ends every call at the end of the spec, so the server can close

	mu     sync.Mutex
	tokens []any // the progress token of each call, as the server got it
}

func (u *progressUpstream) seenTokens() []any {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]any(nil), u.tokens...)
}

func newProgressUpstream() *progressUpstream {
	u := &progressUpstream{open: make(chan struct{}), stop: make(chan struct{})}
	note := func(ctx context.Context, r *mcp.CallToolRequest, i int, msg string) {
		_ = r.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
			ProgressToken: r.Params.GetProgressToken(), Progress: float64(i), Message: msg,
		})
	}
	record := func(r *mcp.CallToolRequest) {
		u.mu.Lock()
		u.tokens = append(u.tokens, r.Params.GetProgressToken())
		u.mu.Unlock()
	}
	u.srv = httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: "progress", Version: "0"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "progress"}, func(ctx context.Context, r *mcp.CallToolRequest, a progressArgs) (*mcp.CallToolResult, any, error) {
			record(r)
			for i := 1; i <= a.Steps; i++ {
				select {
				case <-time.After(time.Duration(a.IntervalMS) * time.Millisecond):
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				case <-u.stop:
					return nil, nil, context.Canceled
				}
				note(ctx, r, i, fmt.Sprintf("%s %d", a.Text, i))
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done " + a.Text}}}, nil, nil
		})
		mcp.AddTool(s, &mcp.Tool{Name: "flood"}, func(ctx context.Context, r *mcp.CallToolRequest, _ progressArgs) (*mcp.CallToolResult, any, error) {
			record(r)
			big := strings.Repeat("f", 2<<10)
			for i := 1; ; i++ {
				select {
				case <-time.After(20 * time.Millisecond):
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				case <-u.stop:
					return nil, nil, context.Canceled
				}
				note(ctx, r, i, big)
			}
		})
		mcp.AddTool(s, &mcp.Tool{Name: "burst"}, func(ctx context.Context, r *mcp.CallToolRequest, a progressArgs) (*mcp.CallToolResult, any, error) {
			record(r)
			for i := 1; i <= a.Steps; i++ {
				note(ctx, r, i, fmt.Sprintf("%s %d", a.Text, i))
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done " + a.Text}}}, nil, nil
		})
		mcp.AddTool(s, &mcp.Tool{Name: "send"}, func(ctx context.Context, r *mcp.CallToolRequest, a progressArgs) (*mcp.CallToolResult, any, error) {
			record(r)
			_ = r.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: a.Token, Progress: 1, Message: a.Text})
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "sent"}}}, nil, nil
		})
		mcp.AddTool(s, &mcp.Tool{Name: "gate"}, func(ctx context.Context, r *mcp.CallToolRequest, a progressArgs) (*mcp.CallToolResult, any, error) {
			record(r)
			note(ctx, r, 1, a.Text)
			select {
			case <-u.open:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-u.stop:
				return nil, nil, context.Canceled
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done " + a.Text}}}, nil, nil
		})
		return s
	}, &mcp.StreamableHTTPOptions{Stateless: true}))
	DeferCleanup(func() { u.srv.CloseClientConnections(); u.srv.Close() })
	DeferCleanup(func() { close(u.stop) }) // runs first
	return u
}

// progressLog keeps the progress notifications one agent session got.
type progressLog struct {
	mu    sync.Mutex
	notes []*mcp.ProgressNotificationParams
}

func (l *progressLog) add(_ context.Context, r *mcp.ProgressNotificationClientRequest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.notes = append(l.notes, r.Params)
}

func (l *progressLog) messages() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []string{}
	for _, n := range l.notes {
		out = append(out, n.Message)
	}
	return out
}

func (l *progressLog) tokens() []any {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []any{}
	for _, n := range l.notes {
		out = append(out, n.ProgressToken)
	}
	return out
}

func (l *progressLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.notes)
}

// connectProgress opens an agent session that keeps the progress notifications it gets in l.
func connectProgress(ctx context.Context, url, key string, l *progressLog) *mcp.ClientSession {
	GinkgoHelper()
	c := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0"}, &mcp.ClientOptions{ProgressNotificationHandler: l.add})
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: bearer{key: key}}, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = s.Close() })
	return s
}

// counter is the value of the counter name with the given label values in reg, 0 when it has no such series.
func counter(reg *prometheus.Registry, name string, labels map[string]string) float64 {
	GinkgoHelper()
	mfs, err := reg.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	metrics:
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if labels[lp.GetName()] != lp.GetValue() {
					continue metrics
				}
			}
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

// rawCall posts one tools/call to the gateway and returns the response's Content-Type and body. meta is the JSON
// of the request's _meta, or "" for none.
func rawCall(ctx context.Context, url, key, tool, meta string) (string, string) {
	GinkgoHelper()
	return rawCallArgs(ctx, url, key, tool, `{"steps":1,"text":"raw"}`, meta)
}

// rawCallArgs is rawCall with the JSON of the call's arguments.
func rawCallArgs(ctx context.Context, url, key, tool, args, meta string) (string, string) {
	GinkgoHelper()
	params := `"name":"` + tool + `","arguments":` + args
	if meta != "" {
		params += `,"_meta":` + meta
	}
	body := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{` + params + `}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/mcp", strings.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.StatusCode).To(Equal(http.StatusOK))
	return resp.Header.Get("Content-Type"), string(got)
}

// progressTool is the Tool of the progress notification whose message is text, as the guard saw it, or "(unseen)".
func (g *recordingGuard) progressTool(text string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, m := range g.seen {
		if m.Method == "notifications/progress" && strings.Contains(string(m.Raw), `"message":"`+text+`"`) {
			return m.Tool
		}
	}
	return "(unseen)"
}

// Progress notifications of a tool call (#1744): a tools/call with a progress token gets an event stream with the
// progress of its upstream call; every other request gets the JSON reply. The seam is a real gateway behind a real
// HTTP listener, a real upstream MCP server and real MCP clients.
var _ = Describe("progress notifications of a tool call", func() {
	acme := gateway.AgentRef{Org: "acme", Name: "reader"}

	type env struct {
		front *httptest.Server
		key   gateway.IssuedKey
		up    *progressUpstream
		reg   *prometheus.Registry
		scrub *mcpgateway.CredentialScrub
		guard *recordingGuard
		gw    *mcpgateway.Gateway
		stall *stallListener
	}

	// setup serves targets "t" and "u" (the tools of progressUpstream, on two upstream connections) to acme. o sets the bounds of the gateway. The front
	// listener takes no write for a client that e.stall names, so a spec has an agent that stops reading.
	setup := func(ctx context.Context, o mcpgateway.Options) env {
		GinkgoHelper()
		e := env{key: mustKey(acme), up: newProgressUpstream(), reg: prometheus.NewRegistry(), scrub: mcpgateway.NewCredentialScrub()}
		e.guard = &recordingGuard{refuse: map[string]string{}}
		o.Metrics, o.Scrub, o.Guard = mcpgateway.NewMetrics(e.reg), e.scrub, e.guard
		if o.MaxCalls == 0 {
			o.MaxCalls = -1
		}
		if o.MaxCallsPerOrg == 0 {
			o.MaxCallsPerOrg = -1
		}
		gw := mcpgateway.New(o)
		e.gw = gw
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		e.front = httptest.NewUnstartedServer(mux)
		e.stall = listenStalling(e.front)
		e.front.Start()
		DeferCleanup(func() { e.front.CloseClientConnections(); e.front.Close() })
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{Keys: []gateway.Key{e.key.Key}, MCPState: gateway.MCPState{
			MCP:   []gateway.MCPTarget{{Name: "t", Org: "acme", URL: e.up.srv.URL}, {Name: "u", Org: "acme", URL: e.up.srv.URL}},
			Tools: map[gateway.AgentRef][]gateway.ToolGrant{acme: {{Target: "t", All: true}, {Target: "u", All: true}}},
		}})
		Expect(err).NotTo(HaveOccurred())
		return e
	}

	call := func(ctx context.Context, s *mcp.ClientSession, tool string, token any, a progressArgs) *mcp.CallToolResult {
		GinkgoHelper()
		p := &mcp.CallToolParams{Name: "t_" + tool, Arguments: a}
		if token != nil {
			p.SetProgressToken(token)
		}
		res, err := s.CallTool(ctx, p)
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	It("forwards the upstream progress to the agent with the agent's own token, and sends its own token upstream", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		res := call(ctx, s, "progress", "agent-token-1", progressArgs{Steps: 3, IntervalMS: 10, Text: "step"})
		Expect(text(res)).To(Equal("done step"))
		Eventually(got.messages, racescale.D(5*time.Second)).Should(Equal([]string{"step 1", "step 2", "step 3"}))
		Expect(got.tokens()).To(HaveEach("agent-token-1"))
		// Upstream sessions are shared, so the agent's token does not go upstream: the gateway sends its own.
		Expect(e.up.seenTokens()).To(HaveLen(1))
		Expect(e.up.seenTokens()[0]).To(And(BeAssignableToTypeOf(""), Not(Equal("agent-token-1"))))
	}, SpecTimeout(20*time.Second))

	It("gives an integer token back as an integer", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		call(ctx, s, "progress", 42, progressArgs{Steps: 1, Text: "n"})
		Eventually(got.count, racescale.D(5*time.Second)).Should(Equal(1))
		// The client decodes a JSON number as float64; a string "42" would not match.
		Expect(got.tokens()).To(Equal([]any{float64(42)}))
	}, SpecTimeout(20*time.Second))

	It("gives two calls on one shared upstream session only their own progress, also with the same token", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		var gotA, gotB progressLog
		a := connectProgress(ctx, e.front.URL, e.key.Material, &gotA)
		b := connectProgress(ctx, e.front.URL, e.key.Material, &gotB)
		var wg sync.WaitGroup
		for _, c := range []struct {
			s    *mcp.ClientSession
			text string
		}{{a, "a"}, {b, "b"}} {
			wg.Go(func() {
				defer GinkgoRecover()
				// Both agents number their tokens from 1, as most clients do.
				Expect(text(call(ctx, c.s, "progress", 1, progressArgs{Steps: 5, IntervalMS: 20, Text: c.text}))).To(Equal("done " + c.text))
			})
		}
		wg.Wait()
		Eventually(gotA.messages, racescale.D(5*time.Second)).Should(Equal([]string{"a 1", "a 2", "a 3", "a 4", "a 5"}))
		Eventually(gotB.messages, racescale.D(5*time.Second)).Should(Equal([]string{"b 1", "b 2", "b 3", "b 4", "b 5"}))
		Expect(e.up.seenTokens()).To(HaveLen(2))
		Expect(e.up.seenTokens()[0]).NotTo(Equal(e.up.seenTokens()[1]), "each upstream call has its own token")
	}, SpecTimeout(20*time.Second))

	It("answers a call without a token with one JSON reply, as before, and sends no token upstream", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		typ, body := rawCall(ctx, e.front.URL, e.key.Material, "t_progress", "")
		Expect(typ).To(Equal("application/json"))
		Expect(body).To(HavePrefix(`{"jsonrpc":"2.0","id":7,"result":`))
		Expect(body).To(ContainSubstring(`"text":"done raw"`))
		Expect(e.up.seenTokens()).To(Equal([]any{nil}))
		// A _meta with no token, or with a token that is neither a string nor an integer, is no request for
		// progress either.
		typ, _ = rawCall(ctx, e.front.URL, e.key.Material, "t_progress", `{"other":"x"}`)
		Expect(typ).To(Equal("application/json"))
		typ, _ = rawCall(ctx, e.front.URL, e.key.Material, "t_progress", `{"progressToken":{"a":1}}`)
		Expect(typ).To(Equal("application/json"))
	}, SpecTimeout(20*time.Second))

	It("answers a call with a token with an event stream", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		typ, body := rawCall(ctx, e.front.URL, e.key.Material, "t_progress", `{"progressToken":"raw-1"}`)
		Expect(typ).To(Equal("text/event-stream"))
		Expect(body).To(ContainSubstring(`"method":"notifications/progress"`))
		Expect(body).To(ContainSubstring(`"progressToken":"raw-1"`))
		Expect(body).To(ContainSubstring(`"message":"raw 1"`))
		Expect(strings.Index(body, `"raw 1"`)).To(BeNumerically("<", strings.Index(body, `"done raw"`)), "the progress comes before the reply")
		Expect(body).To(ContainSubstring(`"text":"done raw"`))
	}, SpecTimeout(20*time.Second))

	It("puts each progress message through the leak guard: a refused one is withheld and counted, a credential and a credential shape are masked", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		e.guard.refuse["withhold-me"] = "refused: the progress leaks"
		// A passport (ADR 0073) is scrubbed by its shape: another passport than the one recorded is masked too.
		e.scrub.Record(credkind.Passport, "acme", fakePassport(1))
		e.scrub.AddFor("acme", fakeToken)
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		call(ctx, s, "progress", "p", progressArgs{Steps: 1, Text: "withhold-me"})
		call(ctx, s, "progress", "p", progressArgs{Steps: 1, Text: "jwt " + fakePassport(2) + " key " + fakeToken})
		Eventually(got.messages, racescale.D(5*time.Second)).Should(Equal([]string{"jwt [redacted:secret] key [redacted:secret] 1"}))
		Expect(e.guard.sawText("withhold-me 1")).To(BeTrue(), "the guard judged the withheld message")
		// The result of a call waits for the notifications before it, so the drop is counted when the call returns.
		Expect(counter(e.reg, "koinon_gateway_mcp_progress_dropped_total", map[string]string{"reason": "guard"})).To(Equal(1.0))
		// The guard gets the tool of the call, so it sets the legs a result of that tool sets.
		Expect(e.guard.progressTool("withhold-me 1")).To(Equal("progress"))
	}, SpecTimeout(20*time.Second))

	// ADR 0091, amendment 2026-12-13: the agent gets neither the result nor the progress of a call with a vendor
	// credential shape in it, with no value recorded.
	It("masks a vendor credential shape in the result and the progress of a call", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		res := call(ctx, s, "progress", "p", progressArgs{Steps: 1, Text: "key " + fakeVendorKey})
		Expect(text(res)).To(Equal("done key [redacted:api-key]"))
		Eventually(got.messages, racescale.D(5*time.Second)).Should(Equal([]string{"key [redacted:api-key] 1"}))
	}, SpecTimeout(20*time.Second))

	It("leaves no part of a vendor credential shape that the cut before the scrub split", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		// Each message puts the key across the cut at 1 KiB, at its start, middle and end.
		starts := []int{1<<10 - 4, 1<<10 - 20, 1<<10 - len(fakeVendorKey) + 2}
		for _, at := range starts {
			call(ctx, s, "progress", "p", progressArgs{Steps: 1, Text: strings.Repeat("y", at-1) + " " + fakeVendorKey + " " + strings.Repeat("z", 500)})
		}
		Eventually(got.count, racescale.D(5*time.Second)).Should(Equal(len(starts)))
		for i, m := range got.messages() {
			Expect(m).NotTo(ContainSubstring("ghp_"), "message %d", i)
			Expect(m).NotTo(ContainSubstring("abab"), "message %d", i)
			Expect(len(m)).To(BeNumerically("<=", 1<<10), "message %d", i)
		}
	}, SpecTimeout(racescale.D(20*time.Second)))

	It("limits the progress of one call to a burst of 10, then 10 a second, and counts what it drops", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		start := time.Now()
		call(ctx, s, "progress", "p", progressArgs{Steps: 200, Text: "fast"})
		took := time.Since(start)
		// The burst always passes: the first 10 arrive in order.
		Eventually(got.count, racescale.D(5*time.Second)).Should(BeNumerically(">=", 10))
		Expect(got.messages()[:10]).To(Equal([]string{"fast 1", "fast 2", "fast 3", "fast 4", "fast 5", "fast 6", "fast 7", "fast 8", "fast 9", "fast 10"}))
		Expect(got.count()).To(BeNumerically("<=", 10+int(10*took.Seconds())+1), "the call took %s", took)
		Expect(counter(e.reg, "koinon_gateway_mcp_progress_dropped_total", map[string]string{"reason": "rate"})).To(BeNumerically(">", 0))
	}, SpecTimeout(20*time.Second))

	It("does not cut a streamed call that runs longer than the reply write bound while it still writes", func(ctx SpecContext) {
		// The bound stands for the 30 s default: the call runs for three bounds and writes every 200 ms.
		e := setup(ctx, mcpgateway.Options{ReplyWriteTimeout: time.Second})
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		res := call(ctx, s, "progress", "p", progressArgs{Steps: 15, IntervalMS: 200, Text: "long"})
		Expect(text(res)).To(Equal("done long"))
		Eventually(got.count, racescale.D(5*time.Second)).Should(Equal(15))
		Expect(counter(e.reg, "koinon_gateway_mcp_reply_writes_cut_total", nil)).To(BeZero())
	}, SpecTimeout(30*time.Second))

	It("cuts a streamed reply that the agent stops reading while the call still runs, and frees the call's slot", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{ReplyWriteTimeout: time.Second, MaxCallsPerOrg: 1})
		tc, err := net.Dial("tcp", e.front.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = tc.Close() })
		e.stall.stall(tc) // the agent reads nothing of the stream
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t_flood","arguments":{},"_meta":{"progressToken":"stall"}}}`
		_, err = fmt.Fprintf(tc, "POST /mcp HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n"+
			"Content-Type: application/json\r\nAccept: application/json, text/event-stream\r\n"+
			"Mcp-Protocol-Version: 2025-06-18\r\nContent-Length: %d\r\n\r\n%s", tc.RemoteAddr(), e.key.Material, len(body), body)
		Expect(err).NotTo(HaveOccurred())
		// The gateway takes acme's one slot before it calls the upstream. So when the upstream has the stalled call,
		// that call holds the slot, and the next call cannot take it first.
		Eventually(e.up.seenTokens, racescale.D(5*time.Second)).Should(HaveLen(1), "the stalled call reached the upstream")
		// The flood runs until the end of the spec, so only the cut can end the call and free acme's one slot.
		s := connect(ctx, e.front.URL, e.key.Material)
		Eventually(func() string {
			return text(call(ctx, s, "progress", nil, progressArgs{Text: "next"}))
		}, racescale.D(15*time.Second), 250*time.Millisecond).Should(Equal("done next"), "the cut freed acme's one slot")
		Expect(counter(e.reg, "koinon_gateway_mcp_reply_writes_cut_total", nil)).To(Equal(1.0))
	}, SpecTimeout(40*time.Second))

	It("keeps the call caps for a streamed reply: the slot is held until the stream ends", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{MaxCallsPerOrg: 1})
		var got progressLog
		first := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		done := make(chan string, 1)
		go func() {
			defer GinkgoRecover()
			done <- text(call(ctx, first, "gate", "g", progressArgs{Text: "held"}))
		}()
		// The stream is open: its first progress arrived.
		Eventually(got.messages, racescale.D(5*time.Second)).Should(Equal([]string{"held"}))
		second := connect(ctx, e.front.URL, e.key.Material)
		Expect(text(call(ctx, second, "gate", "g2", progressArgs{Text: "second"}))).
			To(ContainSubstring("refused: the gateway runs the most tool calls it allows at the same time for this org"))
		close(e.up.open)
		Eventually(done, racescale.D(5*time.Second)).Should(Receive(Equal("done held")))
		Eventually(func() string {
			return text(call(ctx, second, "gate", "g3", progressArgs{Text: "third"}))
		}, racescale.D(5*time.Second), 100*time.Millisecond).Should(Equal("done third"))
	}, SpecTimeout(20*time.Second))

	callOn := func(ctx context.Context, s *mcp.ClientSession, name string, a progressArgs) string {
		GinkgoHelper()
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: a})
		Expect(err).NotTo(HaveOccurred())
		return text(res)
	}

	It("drops a notification whose token names a call on another upstream connection, or no call, and counts it", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		done := make(chan string, 1)
		go func() {
			defer GinkgoRecover()
			done <- text(call(ctx, s, "gate", "mine", progressArgs{Text: "held"}))
		}()
		Eventually(got.messages, racescale.D(5*time.Second)).Should(Equal([]string{"held"}))
		Expect(e.up.seenTokens()).To(HaveLen(1))
		own, ok := e.up.seenTokens()[0].(string)
		Expect(ok).To(BeTrue())
		// Target u is another upstream connection. It learned the token of the call on t, and tries it.
		other := connect(ctx, e.front.URL, e.key.Material)
		Expect(callOn(ctx, other, "u_send", progressArgs{Token: own, Text: "stolen"})).To(Equal("sent"))
		Expect(callOn(ctx, other, "u_send", progressArgs{Token: "koinon-unknown", Text: "lost"})).To(Equal("sent"))
		Eventually(func() float64 {
			return counter(e.reg, "koinon_gateway_mcp_progress_dropped_total", map[string]string{"reason": "no_call"})
		}, racescale.D(5*time.Second)).Should(Equal(2.0))
		close(e.up.open)
		Eventually(done, racescale.D(5*time.Second)).Should(Receive(Equal("done held")))
		Consistently(got.messages, 200*time.Millisecond).Should(Equal([]string{"held"}))
		// The guard judged both, without a tool: they go to no call, so they set no leg.
		Expect(e.guard.progressTool("stolen")).To(BeEmpty())
		Expect(e.guard.progressTool("lost")).To(BeEmpty())
	}, SpecTimeout(racescale.D(20*time.Second)))

	It("removes the route of a call that the agent cancels", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			p := &mcp.CallToolParams{Name: "t_gate", Arguments: progressArgs{Text: "cancel-me"}}
			p.SetProgressToken("c")
			_, _ = s.CallTool(cctx, p)
		}()
		Eventually(got.messages, racescale.D(5*time.Second)).Should(Equal([]string{"cancel-me"}))
		Expect(mcpgateway.ProgressCalls(e.gw)).To(Equal(1))
		cancel()
		Eventually(ended, racescale.D(5*time.Second)).Should(BeClosed())
		Eventually(func() int { return mcpgateway.ProgressCalls(e.gw) }, racescale.D(5*time.Second)).Should(BeZero())
	}, SpecTimeout(racescale.D(20*time.Second)))

	It("removes the route of a call that times out", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{CallTimeout: racescale.D(2 * time.Second)})
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			p := &mcp.CallToolParams{Name: "t_gate", Arguments: progressArgs{Text: "late"}}
			p.SetProgressToken("l")
			_, _ = s.CallTool(ctx, p)
		}()
		Eventually(got.messages, racescale.D(5*time.Second)).Should(Equal([]string{"late"}))
		Expect(mcpgateway.ProgressCalls(e.gw)).To(Equal(1))
		Eventually(ended, racescale.D(10*time.Second)).Should(BeClosed())
		Eventually(func() int { return mcpgateway.ProgressCalls(e.gw) }, racescale.D(5*time.Second)).Should(BeZero())
	}, SpecTimeout(racescale.D(30*time.Second)))

	It("writes every notification of a call before its reply, also when the result follows them at once", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		for run := range 20 {
			typ, body := rawCallArgs(ctx, e.front.URL, e.key.Material, "t_burst", `{"steps":5,"text":"b"}`, fmt.Sprintf(`{"progressToken":"b-%d"}`, run))
			Expect(typ).To(Equal("text/event-stream"))
			last := -1
			for i := 1; i <= 5; i++ {
				at := strings.Index(body, fmt.Sprintf(`"message":"b %d"`, i))
				Expect(at).To(BeNumerically(">", last), "run %d: notification %d", run, i)
				last = at
			}
			Expect(strings.Index(body, `"done b"`)).To(BeNumerically(">", last), "run %d: the reply comes last", run)
		}
	}, SpecTimeout(60*time.Second))

	It("cuts a long message to 1 KiB on a rune boundary, with and without recorded values", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		long := strings.Repeat("ab€", 400) // 2000 bytes
		call(ctx, s, "progress", "p", progressArgs{Steps: 1, Text: long})
		// A message a little over 1 KiB that the scrub makes no shorter: only the last cut keeps it to 1 KiB.
		e.scrub.AddFor("acme", fakeToken)
		short := strings.Repeat("ab€", 205)
		call(ctx, s, "progress", "p", progressArgs{Steps: 1, Text: fakeToken + " " + short})
		Eventually(got.count, racescale.D(5*time.Second)).Should(Equal(2))
		for i, want := range []string{long + " 1", "[redacted:secret] " + short + " 1"} {
			m := got.messages()[i]
			Expect(len(m)).To(And(BeNumerically("<=", 1<<10), BeNumerically(">", 1<<10-4)), "message %d", i)
			Expect(utf8.ValidString(m)).To(BeTrue(), "message %d", i)
			Expect(strings.HasPrefix(want, m)).To(BeTrue(), "message %d", i)
		}
	}, SpecTimeout(racescale.D(20*time.Second)))

	It("leaves no part of a recorded value that the cut before the scrub split", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		secret := "koinon_test_not-a-real-token-long-" + strings.Repeat("v", 270)
		e.scrub.AddFor("acme", secret)
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		// The scrub reads 1 KiB plus the longest value form, so it cuts the second value. The first one shrinks to
		// the mask and pulls the cut part of the second into the first KiB.
		msg := secret + strings.Repeat("y", 1200-len(secret)) + secret + strings.Repeat("z", 1500)
		call(ctx, s, "progress", "p", progressArgs{Steps: 1, Text: msg})
		Eventually(got.count, racescale.D(5*time.Second)).Should(Equal(1))
		m := got.messages()[0]
		Expect(m).To(HavePrefix("[redacted:secret]yyy"))
		Expect(m).NotTo(ContainSubstring("koinon_test"))
		Expect(len(m)).To(BeNumerically("<=", 1<<10))
	}, SpecTimeout(racescale.D(20*time.Second)))

	It("leaves no part of a passport that the cut before the scrub split, wherever the cut falls", func(ctx SpecContext) {
		e := setup(ctx, mcpgateway.Options{})
		// A passport is scrubbed by its shape, so no recorded value lengthens what the scrub reads past 1 KiB.
		e.scrub.Record(credkind.Passport, "acme", fakePassport(1))
		var got progressLog
		s := connectProgress(ctx, e.front.URL, e.key.Material, &got)
		p := fakePassport(2)
		dot1 := strings.IndexByte(p, '.')
		dot2 := dot1 + 1 + strings.IndexByte(p[dot1+1:], '.')
		// The start of the passport in each message, so the cut at 1 KiB falls in its header, its payload or its
		// signature.
		starts := []int{1<<10 - 6, 1<<10 - dot1 - 6, 1<<10 - dot2 - 6}
		for _, at := range starts {
			call(ctx, s, "progress", "p", progressArgs{Steps: 1, Text: strings.Repeat("y", at-1) + " " + p + " " + strings.Repeat("z", 500)})
		}
		Eventually(got.count, racescale.D(5*time.Second)).Should(Equal(len(starts)))
		// The scrub reads 1 KiB plus the longest vendor key (ADR 0091, amendment 2026-12-13), so it sees the whole
		// passport in each message and masks it; the cut at 1 KiB then falls after it, in the mask or the text
		// that followed.
		want := make([]string, len(starts))
		for i, at := range starts {
			want[i] = (strings.Repeat("y", at-1) + " [redacted:secret] " + strings.Repeat("z", 500))[:1<<10]
		}
		Expect(got.messages()).To(Equal(want))
	}, SpecTimeout(racescale.D(20*time.Second)))
})
