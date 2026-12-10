// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The bound on the write of a reply to the agent: a tools/call keeps its slot of the call caps until its
// reply is written, and the write of one reply ends after Options.ReplyWriteTimeout. The seam is a real
// gateway behind a real HTTP/1.1 listener, a real upstream, and an agent that is either an MCP client or a
// raw TCP connection that sends one request and does not read.
var _ = Describe("the bound on the write of a reply", func() {
	acme := gateway.AgentRef{Org: "acme", Name: "reader"}

	// bigSize is the length of the text of tool big: under the 4 MiB reply bound, and far more than the
	// socket buffers of the listener and of the raw client hold.
	const bigSize = 3 << 20

	type env struct {
		front *httptest.Server
		key   gateway.IssuedKey
		bigs  *atomic.Int32 // calls of tool big that the upstream answered
		m     *mcpgateway.Metrics
	}

	// setup serves target "t" (tools big, slow and quick) to acme with a cap of one call for the org and the
	// given write bound. A small send buffer (sndbuf, 0 for the system's) lets a reply that the client does
	// not read fill it at once; it also makes a reply slow to send to a client that reads.
	setup := func(ctx context.Context, bound time.Duration, sndbuf int) env {
		GinkgoHelper()
		e := env{bigs: &atomic.Int32{}, key: mustKey(acme), m: mcpgateway.NewMetrics(nil)}
		big := strings.Repeat("x", bigSize)
		srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			s := mcp.NewServer(&mcp.Implementation{Name: "big", Version: "0"}, nil)
			mcp.AddTool(s, &mcp.Tool{Name: "big"}, func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
				defer e.bigs.Add(1)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: big}}}, nil, nil
			})
			// slow answers after twice the bound: the call takes longer than the bound of its write.
			mcp.AddTool(s, &mcp.Tool{Name: "slow"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ echoArgs) (*mcp.CallToolResult, any, error) {
				select {
				case <-time.After(2 * bound):
				case <-ctx.Done():
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: big}}}, nil, nil
			})
			mcp.AddTool(s, &mcp.Tool{Name: "quick"}, func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "quick"}}}, nil, nil
			})
			return s
		}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
		DeferCleanup(srv.Close)

		gw := mcpgateway.New(mcpgateway.Options{Metrics: e.m, MaxCallsPerOrg: 1, MaxCalls: -1, ReplyWriteTimeout: bound})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		e.front = httptest.NewUnstartedServer(mux)
		e.front.Config.ConnState = func(c net.Conn, s http.ConnState) {
			if s == http.StateNew {
				if tc, ok := c.(*net.TCPConn); ok && sndbuf > 0 {
					_ = tc.SetWriteBuffer(sndbuf) // the listener's goroutine: no Expect here
				}
			}
		}
		e.front.Start()
		DeferCleanup(func() { e.front.CloseClientConnections(); e.front.Close() })
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{Keys: []gateway.Key{e.key.Key}, MCPState: gateway.MCPState{
			MCP:   []gateway.MCPTarget{{Name: "t", URL: srv.URL}},
			Tools: map[gateway.AgentRef][]gateway.ToolGrant{acme: {{Target: "t", All: true}}},
		}})
		Expect(err).NotTo(HaveOccurred())
		return e
	}

	// stall sends one tools/call of t_big on a raw connection with a small receive buffer and reads
	// nothing until the spec reads the returned connection.
	stall := func(e env) *net.TCPConn {
		GinkgoHelper()
		c, err := net.Dial("tcp", e.front.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		tc := c.(*net.TCPConn)
		DeferCleanup(func() { _ = tc.Close() })
		Expect(tc.SetReadBuffer(4 << 10)).To(Succeed())
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t_big","arguments":{}}}`
		_, err = fmt.Fprintf(tc, "POST /mcp HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n"+
			"Content-Type: application/json\r\nAccept: application/json, text/event-stream\r\n"+
			"Mcp-Protocol-Version: 2025-06-18\r\nContent-Length: %d\r\n\r\n%s", tc.RemoteAddr(), e.key.Material, len(body), body)
		Expect(err).NotTo(HaveOccurred())
		// The upstream answered: the gateway now reads, scrubs and writes the reply.
		Eventually(e.bigs.Load, racescale.D(5*time.Second)).Should(BeEquivalentTo(1))
		return tc
	}

	// quick makes one call of acme on its own connection; it returns the text the agent gets.
	quick := func(ctx context.Context, e env) string {
		GinkgoHelper()
		s := connect(ctx, e.front.URL, e.key.Material)
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		res, err := s.CallTool(cctx, &mcp.CallToolParams{Name: "t_quick"})
		Expect(err).NotTo(HaveOccurred())
		return text(res)
	}

	It("keeps the call's slot while it writes the reply", func(ctx SpecContext) {
		e := setup(ctx, 5*time.Second, 8<<10)
		stall(e)
		// The reply of the stalled call is not written, so acme's one slot is still taken.
		Consistently(func() string { return quick(ctx, e) }, time.Second, 250*time.Millisecond).
			Should(ContainSubstring("refused: the gateway runs the most tool calls"))
	}, SpecTimeout(20*time.Second))

	It("cuts a reply that the client does not read after the bound, and frees the call's slot", func(ctx SpecContext) {
		e := setup(ctx, time.Second, 8<<10)
		tc := stall(e)
		// The bound ends the write, and with it the call's hold on acme's slot.
		Eventually(func() string { return quick(ctx, e) }, racescale.D(5*time.Second), 250*time.Millisecond).Should(Equal("quick"))
		// The client reads only now, with a large buffer: the connection was cut, so it ends before the
		// whole reply.
		Expect(tc.SetReadBuffer(4 << 20)).To(Succeed())
		Expect(tc.SetReadDeadline(time.Now().Add(10 * time.Second))).To(Succeed())
		got, err := io.Copy(io.Discard, tc)
		var ne net.Error
		Expect(errors.As(err, &ne) && ne.Timeout()).To(BeFalse(), "the gateway must end the connection, not the read deadline: %v", err)
		Expect(got).To(BeNumerically("<", bigSize), "the connection must end before the whole reply")
		Expect(testutil.ToFloat64(e.m.ReplyWritesCut)).To(Equal(1.0))
	}, SpecTimeout(20*time.Second))

	It("starts the bound at the reply, not at the call: a call longer than the bound gets its whole reply", func(ctx SpecContext) {
		e := setup(ctx, time.Second, 0)
		s := connect(ctx, e.front.URL, e.key.Material)
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "t_slow"})
		Expect(err).NotTo(HaveOccurred())
		Expect(text(res)).To(HaveLen(bigSize))
	}, SpecTimeout(20*time.Second))
})

var _ = Describe("the hold of the slots of a reply", func() {
	It("runs a release handed over after the reply at once", func() {
		keep, end := mcpgateway.NewReplyHold()
		var ran atomic.Int32
		keep(func() { ran.Add(1) })
		Expect(ran.Load()).To(BeZero(), "a release waits for the end of the reply")
		end()
		Expect(ran.Load()).To(BeEquivalentTo(1))
		keep(func() { ran.Add(1) })
		Expect(ran.Load()).To(BeEquivalentTo(2), "a release after the end frees its slot at once")
	})
})

// The total bound of a streamed reply (#1744): a deadline for each write does not end a stream that the agent keeps
// reading, so the total bound does. The seam is the writer behind a real HTTP/1.1 listener and a client that reads.
var _ = Describe("the total bound of a streamed reply", func() {
	It("cuts a stream that the agent keeps reading once the total bound passes", func(ctx SpecContext) {
		m := mcpgateway.NewMetrics(nil)
		cut := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Each write is far inside the bound of one write; only the total bound can cut the stream.
			sw := mcpgateway.NewStreamWriter(w, 10*time.Second, 300*time.Millisecond, m, func() { close(cut) })
			rc := http.NewResponseController(sw)
			for {
				if _, err := io.WriteString(sw, "data: x\n\n"); err != nil {
					return
				}
				if rc.Flush() != nil {
					return
				}
				select {
				case <-time.After(20 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}
		}))
		DeferCleanup(srv.Close)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		Expect(err).NotTo(HaveOccurred())
		resp, err := srv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = resp.Body.Close() })
		go func() { _, _ = io.Copy(io.Discard, resp.Body) }() // the agent reads all the time
		Eventually(cut, racescale.D(5*time.Second)).Should(BeClosed())
		Expect(testutil.ToFloat64(m.ReplyWritesCut)).To(Equal(1.0))
	}, SpecTimeout(racescale.D(20*time.Second)))
})
