// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/usagewire"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// usageRecords keeps the usage records that koinon-api receives.
type usageRecords struct {
	mu   sync.Mutex
	recs []gateway.UsageRecord
}

func (u *usageRecords) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != usagewire.LogsPath || r.Header.Get("Authorization") != "Bearer "+fakeStreamToken {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		var req collogspb.ExportLogsServiceRequest
		if err := proto.Unmarshal(b, &req); err != nil {
			http.Error(w, "decode", http.StatusBadRequest)
			return
		}
		recs, _, _ := usagewire.Decode(&req)
		u.mu.Lock()
		u.recs = append(u.recs, recs...)
		u.mu.Unlock()
	})
}

func (u *usageRecords) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.recs)
}

func (u *usageRecords) byModel() map[string]gateway.UsageRecord {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := map[string]gateway.UsageRecord{}
	for _, r := range u.recs {
		out[r.Model] = r
	}
	return out
}

// #1835: the drain of the model path is at least the maximum stream length, and a call ends at the bound. So a
// rollout never cuts a model stream: a stream shorter than the bound finishes and is charged its real usage, and a
// longer one ends at the bound with a clear error, before the drain ends.
var _ = Describe("koinon-gateway, model path drain", func() {
	It("lets a stream in flight at SIGTERM finish, and ends a stream at the bound with an error event", func(ctx SpecContext) {
		const (
			bound = 3 * time.Second
			text  = "one two three four five six seven eight"
		)
		// "short" streams for about 1.5 s; "long" would stream for about 6 s, past the bound.
		up, err := fakemodel.New(
			fakemodel.Script{
				Model: "short", Faults: fakemodel.Faults{EventInterval: 150 * time.Millisecond},
				Turns: []fakemodel.Turn{{Text: text, Usage: fakemodel.Usage{InputTokens: 11, OutputTokens: 8}}},
			},
			fakemodel.Script{
				Model: "long", Faults: fakemodel.Faults{EventInterval: 600 * time.Millisecond},
				Turns: []fakemodel.Turn{{Text: text, Usage: fakemodel.Usage{InputTokens: 11, OutputTokens: 8}}},
			},
		)
		Expect(err).NotTo(HaveOccurred())
		fake := httptest.NewServer(up)
		DeferCleanup(fake.Close)

		agent := gateway.AgentRef{Org: "acme", Name: "repo-helper"}
		price := &gateway.Price{Input: "3", Output: "15"}
		st := gateway.State{
			Keys: []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
			ModelState: gateway.ModelState{Providers: []gateway.Provider{{
				Org: "acme", Name: "fake", Type: "custom", BaseURL: fake.URL + "/v1", Models: []gateway.Model{
					{Name: "short", Format: modelformat.OpenAI, Price: price},
					{Name: "long", Format: modelformat.OpenAI, Price: price},
				},
			}}},
		}
		u := staterev.Snapshot(st)
		u.Revision = 1
		usage := &usageRecords{}
		apiURL := stateAPI(&memStore{cur: u}, usage.handler()).URL

		cfg := loadConfig(apiURL, writeToken())
		cfg.modelPath, cfg.mcpPath, cfg.modelCopies = true, false, 1
		cfg.maxStream, cfg.drain, cfg.shutdownDelay = bound, bound, 200*time.Millisecond
		term, done := startReplica(cfg)

		// streamEnd is the whole body of a stream and the error that ended the read, nil when it ended cleanly.
		type streamEnd struct {
			body string
			err  error
		}
		// stream starts one stream and sends its end, once read, on the channel. The first event is read before
		// stream returns, so the call is in flight. The reader sends a cut on the channel, so the spec fails at
		// once, in its own goroutine.
		stream := func(model string) <-chan streamEnd {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+cfg.listenAddr+"/v1/chat/completions",
				strings.NewReader(`{"model":"`+model+`","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+fakeKey)
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			br := bufio.NewReader(resp.Body)
			first, err := br.ReadString('\n')
			Expect(err).NotTo(HaveOccurred())
			out := make(chan streamEnd, 1)
			go func() {
				defer func() { _ = resp.Body.Close() }()
				rest, err := io.ReadAll(br)
				out <- streamEnd{body: first + string(rest), err: err}
			}()
			return out
		}
		short, long := stream("short"), stream("long")
		term() // SIGTERM while both streams are in flight

		var end streamEnd
		Eventually(short, racescale.D(10*time.Second)).Should(Receive(&end))
		Expect(end.err).NotTo(HaveOccurred(), "short: the stream ends cleanly, not with a cut connection")
		Expect(end.body).To(ContainSubstring("eight"), "the short stream finishes")
		Expect(end.body).To(ContainSubstring("[DONE]"))
		Eventually(long, racescale.D(10*time.Second)).Should(Receive(&end))
		Expect(end.err).NotTo(HaveOccurred(), "long: the stream ends cleanly, not with a cut connection")
		Expect(end.body).NotTo(ContainSubstring("eight"))
		Expect(end.body).To(ContainSubstring(modelgateway.MaxStreamType), "the long stream ends at the bound with a clear error")

		Eventually(done, racescale.D(15*time.Second)).Should(Receive(BeNil()), "the gateway drains and stops")
		recs := usage.byModel()
		Expect(recs).To(HaveKey("short"))
		Expect(recs["short"].Error).To(BeEmpty(), "the stream that finished in the drain has no error")
		Expect(recs["short"].OutputTokens).To(Equal(int64(8)), "and is charged its real usage")
		Expect(recs).To(HaveKey("long"))
		Expect(recs["long"].Error).To(Equal("MaxStream"))
	}, SpecTimeout(time.Minute))
})

// holdWriter passes a response through and holds it after the first flush of body bytes until release is
// closed. A model stream through it is in flight, with its first event at the client, until the spec lets it end.
type holdWriter struct {
	http.ResponseWriter
	wrote   bool
	once    sync.Once
	started chan<- struct{}
	release <-chan struct{}
}

func (h *holdWriter) Write(b []byte) (int, error) {
	h.wrote = h.wrote || len(b) > 0
	return h.ResponseWriter.Write(b)
}

func (h *holdWriter) Flush() {
	_ = http.NewResponseController(h.ResponseWriter).Flush()
	if !h.wrote {
		return // the flush of the headers alone
	}
	h.once.Do(func() {
		close(h.started)
		<-h.release
	})
}

func (h *holdWriter) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// #1841, ADR 0097 decision 14: the drain covers a call in flight on both paths, and the last usage export
// reaches koinon-api before the gateway stops.
var _ = Describe("koinon-gateway, drain of calls in flight", func() {
	const text = "one two three four"
	agent := gateway.AgentRef{Org: "acme", Name: "repo-helper"}
	price := &gateway.Price{Input: "3", Output: "15"}
	modelState := func(fake *httptest.Server) gateway.ModelState {
		return gateway.ModelState{Providers: []gateway.Provider{{
			Org: "acme", Name: "fake", Type: "custom", BaseURL: fake.URL + "/v1",
			Models: []gateway.Model{{Name: "m", Format: modelformat.OpenAI, Price: price}},
		}}}
	}
	modelCall := func(ctx context.Context, addr, body string) *http.Response {
		GinkgoHelper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/v1/chat/completions", strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+fakeKey)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		return resp
	}

	It("lets a model stream and an MCP tool call in flight at SIGTERM finish", func(ctx SpecContext) {
		release := make(chan struct{})
		streamStarted, toolStarted := make(chan struct{}), make(chan struct{})

		// The model upstream holds the stream after its first event.
		fm, err := fakemodel.New(fakemodel.Script{
			Model: "m", Turns: []fakemodel.Turn{{Text: text, Usage: fakemodel.Usage{InputTokens: 5, OutputTokens: 4}}},
		})
		Expect(err).NotTo(HaveOccurred())
		fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fm.ServeHTTP(&holdWriter{ResponseWriter: w, started: streamStarted, release: release}, r)
		}))
		DeferCleanup(fake.Close)
		// The MCP upstream holds the tool call until release.
		up := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "0"}, nil)
		type none struct{}
		mcp.AddTool(up, &mcp.Tool{Name: "slow", Description: "slow"}, func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, any, error) {
			close(toolStarted)
			<-release
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "slow done"}}}, nil, nil
		})
		target := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return up }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
		DeferCleanup(target.Close)

		u := staterev.Snapshot(gateway.State{
			Keys:       []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
			ModelState: modelState(fake),
			MCPState: gateway.MCPState{
				MCP:   []gateway.MCPTarget{{Name: "tools", URL: target.URL}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "tools", Tools: []string{"slow"}}}},
			},
		})
		u.Revision = 1
		usage := &usageRecords{}
		cfg := loadConfig(stateAPI(&memStore{cur: u}, usage.handler()).URL, writeToken())
		cfg.modelPath, cfg.mcpPath, cfg.modelCopies = true, true, 1
		cfg.maxStream, cfg.drain, cfg.shutdownDelay = 10*time.Second, 10*time.Second, 200*time.Millisecond
		cfg.testMCP = runActorHook(agent)
		term, done := startReplica(cfg)
		// The upstreams end their held calls before they close, also when the spec fails.
		DeferCleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		// One model stream in flight: its first event is at the client.
		resp := modelCall(ctx, cfg.listenAddr, `{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		br := bufio.NewReader(resp.Body)
		first, err := br.ReadString('\n')
		Expect(err).NotTo(HaveOccurred())
		Eventually(streamStarted, racescale.D(5*time.Second)).Should(BeClosed())
		type callResult struct {
			body string
			err  error
		}
		streamDone := make(chan callResult, 1)
		go func() {
			defer func() { _ = resp.Body.Close() }()
			rest, err := io.ReadAll(br)
			streamDone <- callResult{first + string(rest), err}
		}()

		// One MCP tool call in flight: the upstream has it.
		client := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0"}, nil)
		sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             "http://" + cfg.listenAddr + mcpPath,
			HTTPClient:           &http.Client{Transport: bearerRT{key: fakeActorToken}},
			DisableStandaloneSSE: true, MaxRetries: -1,
		}, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = sess.Close() })
		toolDone := make(chan callResult, 1)
		go func() {
			res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "tools_slow"})
			var text string
			if err == nil && !res.IsError && len(res.Content) == 1 {
				if t, ok := res.Content[0].(*mcp.TextContent); ok {
					text = t.Text
				}
			}
			toolDone <- callResult{text, err}
		}()
		Eventually(toolStarted, racescale.D(5*time.Second)).Should(BeClosed())

		term() // SIGTERM while both calls are in flight
		// The drain closes the listener first, so a refused connection shows that the drain has started. Only
		// then do the upstreams answer: the calls finish inside the drain, not in the shutdown delay.
		Eventually(func() error {
			c, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", cfg.listenAddr)
			if err == nil {
				_ = c.Close()
			}
			return err
		}, racescale.D(10*time.Second), 10*time.Millisecond).Should(HaveOccurred(), "the drain starts")
		close(release)

		var stream, tool callResult
		Eventually(streamDone, racescale.D(10*time.Second)).Should(Receive(&stream))
		Eventually(toolDone, racescale.D(10*time.Second)).Should(Receive(&tool))
		Expect(map[string]error{"model stream": stream.err, "MCP tool call": tool.err}).To(HaveEach(BeNil()),
			"neither call is cut")
		Expect(stream.body).To(ContainSubstring("four"), "the client gets the whole model stream")
		Expect(stream.body).To(ContainSubstring("[DONE]"))
		Expect(tool.body).To(Equal("slow done"), "the client gets the whole tool result")
		Eventually(done, racescale.D(15*time.Second)).Should(Receive(BeNil()), "the gateway drains and stops")
	}, SpecTimeout(time.Minute))

	It("sends the last usage records before run returns", func(ctx SpecContext) {
		fm, err := fakemodel.New(fakemodel.Script{
			Model: "m", Turns: []fakemodel.Turn{{Text: text, Usage: fakemodel.Usage{InputTokens: 5, OutputTokens: 4}}},
		})
		Expect(err).NotTo(HaveOccurred())
		fake := httptest.NewServer(fm)
		DeferCleanup(fake.Close)
		u := staterev.Snapshot(gateway.State{
			Keys:       []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
			ModelState: modelState(fake),
		})
		u.Revision = 1
		// koinon-api is slow: it keeps a record only after a pause and answers after that. So a gateway that
		// does not wait for the last export returns before the record is kept.
		usage := &usageRecords{}
		slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(racescale.D(500 * time.Millisecond)):
			case <-r.Context().Done():
				return
			}
			usage.handler().ServeHTTP(w, r)
		})
		cfg := loadConfig(stateAPI(&memStore{cur: u}, slow).URL, writeToken())
		cfg.modelPath, cfg.mcpPath, cfg.modelCopies = true, false, 1
		cfg.maxStream, cfg.drain, cfg.shutdownDelay = 5*time.Second, 5*time.Second, 100*time.Millisecond
		// Longer than the spec: no periodic export sends the record, only the last flush at shutdown.
		cfg.usageInterval = time.Hour
		term, done := startReplica(cfg)

		resp := modelCall(ctx, cfg.listenAddr, `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(ContainSubstring("four"))
		Expect(usage.count()).To(BeZero(), "no periodic export has sent the record")

		term()
		Eventually(done, racescale.D(15*time.Second)).Should(Receive(BeNil()), "the gateway drains and stops")
		Expect(usage.count()).To(Equal(1), "koinon-api has the record when run returns")
	}, SpecTimeout(time.Minute))
})
