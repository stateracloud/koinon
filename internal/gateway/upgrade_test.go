// SPDX-License-Identifier: Apache-2.0

package gateway_test

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
)

// callMethod sends a request with method and header to h and returns the status and the body.
var callMethod func(h http.Handler, method string, header http.Header) (int, string)

var _ = Describe("RefuseUpgrades: the gateway refuses connection upgrades on every listener for actors", func() {
	// call sends a GET with header to h and returns the status and the body.
	call := func(h http.Handler, header http.Header) (int, string) {
		return callMethod(h, http.MethodGet, header)
	}
	callMethod = func(h http.Handler, method string, header http.Header) (int, string) {
		srv := httptest.NewServer(h)
		DeferCleanup(srv.Close)
		req, err := http.NewRequest(method, srv.URL+"/v1/x", nil)
		Expect(err).NotTo(HaveOccurred())
		for k, vs := range header {
			req.Header[k] = vs
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode, string(b)
	}

	DescribeTable("refuses a request that asks for an upgrade before the handler sees it",
		func(header http.Header) {
			seen := 0
			h := gateway.RefuseUpgrades(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { seen++ }))
			code, body := call(h, header)
			Expect(code).To(Equal(http.StatusBadRequest))
			Expect(body).To(ContainSubstring(gateway.UpgradeRefused))
			Expect(seen).To(BeZero(), "the request never goes upstream")
		},
		Entry("a websocket upgrade", http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}}),
		Entry("an Upgrade header alone", http.Header{"Upgrade": {"h2c"}}),
		Entry("the upgrade token in Connection alone", http.Header{"Connection": {"keep-alive, upgrade"}}),
		Entry("an empty Upgrade header", http.Header{"Upgrade": {""}}),
		Entry("the upgrade token in another case", http.Header{"Connection": {"keep-alive, UpGrAdE"}}),
		Entry("the upgrade token on a second Connection line", http.Header{"Connection": {"keep-alive", "Upgrade"}}),
	)

	It("refuses a CONNECT before the handler sees it", func() {
		seen := 0
		h := gateway.RefuseUpgrades(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { seen++ }))
		code, body := callMethod(h, http.MethodConnect, nil)
		Expect(code).To(Equal(http.StatusBadRequest))
		Expect(body).To(ContainSubstring(gateway.UpgradeRefused))
		Expect(seen).To(BeZero(), "the request never goes upstream")
	})

	// An HTTP/2 extended CONNECT (RFC 8441) reaches a handler as method CONNECT with the pseudo-header :protocol in
	// r.Header (net/http/internal/http2/server.go). The listeners for actors serve HTTP/1 only, so the request is
	// built here as the HTTP/2 server gives it.
	It("refuses an HTTP/2 extended CONNECT and a :protocol header", func() {
		for _, method := range []string{http.MethodConnect, http.MethodGet} {
			seen := 0
			h := gateway.RefuseUpgrades(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { seen++ }))
			r := httptest.NewRequest(method, "/v1/x", nil)
			r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/2.0", 2, 0
			r.Header[":protocol"] = []string{"websocket"}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			Expect(w.Code).To(Equal(http.StatusBadRequest), method)
			Expect(w.Body.String()).To(ContainSubstring(gateway.UpgradeRefused), method)
			Expect(seen).To(BeZero(), method)
		}
	})

	It("serves a request that asks for no upgrade", func() {
		h := gateway.RefuseUpgrades(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}))
		code, body := call(h, http.Header{"Connection": {"keep-alive"}})
		Expect(code).To(Equal(http.StatusOK))
		Expect(body).To(Equal("ok"))
	})

	It("keeps the flush of a streamed answer", func() {
		var flushErr error
		_, isFlusher := any(nil).(http.Flusher)
		h := gateway.RefuseUpgrades(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, isFlusher = w.(http.Flusher)
			_, _ = io.WriteString(w, "data: 1\n\n")
			flushErr = http.NewResponseController(w).Flush()
		}))
		code, body := call(h, nil)
		Expect(code).To(Equal(http.StatusOK))
		Expect(body).To(Equal("data: 1\n\n"))
		Expect(flushErr).NotTo(HaveOccurred())
		Expect(isFlusher).To(BeTrue(), "a handler that asks for http.Flusher still gets one")
	})

	// upstream answers every request with 101 and keeps the connection, as a server that switches protocols does.
	upstream := func() *url.URL {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, brw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_ = brw.Flush()
			_, _ = io.Copy(io.Discard, conn)
		}))
		DeferCleanup(srv.Close)
		u, err := url.Parse(srv.URL)
		Expect(err).NotTo(HaveOccurred())
		return u
	}

	// raw sends a plain GET to h and returns the status line the client reads.
	raw := func(h http.Handler) string {
		srv := httptest.NewServer(h)
		DeferCleanup(srv.Close)
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = conn.Close() }()
		_, err = io.WriteString(conn, "GET /v1/x HTTP/1.1\r\nHost: gw\r\n\r\n")
		Expect(err).NotTo(HaveOccurred())
		line, err := bufio.NewReader(conn).ReadString('\n')
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(line)
	}

	DescribeTable("never passes a 101 to the actor",
		func(next func() http.Handler) {
			Expect(raw(gateway.RefuseUpgrades(next()))).To(HavePrefix("HTTP/1.1 502 "))
		},
		Entry("a handler that answers 101", func() http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Connection", "Upgrade")
				w.Header().Set("Upgrade", "websocket")
				w.WriteHeader(http.StatusSwitchingProtocols)
			})
		}),
		Entry("a handler that takes over the connection to write 101", func() http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, brw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				defer func() { _ = conn.Close() }()
				_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
				_ = brw.Flush()
			})
		}),
		Entry("a reverse proxy whose upstream answers 101", func() http.Handler {
			u := upstream()
			return &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(u)
				// The handler asks upstream for the switch itself: the actor's request did not.
				pr.Out.Header.Set("Connection", "Upgrade")
				pr.Out.Header.Set("Upgrade", "websocket")
			}}
		}),
	)
})
