// SPDX-License-Identifier: Apache-2.0

package failkind_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/gateway/failkind"
)

// closedPort is an address where nothing listens: a dial to it is refused.
func closedPort() string {
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	addr := l.Addr().String()
	Expect(l.Close()).To(Succeed())
	return addr
}

// get sends a GET with a client that has no proxy and returns the error of net/http.
func get(ctx context.Context, u string) error {
	c := &http.Client{Transport: &http.Transport{Proxy: nil}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	Expect(err).NotTo(HaveOccurred())
	resp, err := c.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

// issue #1840: each failure of an upstream exchange gets one kind from a fixed set, found by typed checks, never
// by the text of the error.
var _ = Describe("the kind of an upstream failure", func() {
	It("names a refused connection connect", func(ctx SpecContext) {
		err := get(ctx, "http://"+closedPort()+"/")
		Expect(err).To(HaveOccurred())
		Expect(failkind.Of(err)).To(Equal(failkind.Connect))
	})

	// A dial that does not end in time is connect_timeout: the gateway never reached the upstream. timeout is for an
	// exchange that did not end in time after the connection.
	It("names a dial that timed out connect_timeout, from net.Dialer and from the URL policy dialer", func(ctx SpecContext) {
		d := &net.Dialer{Timeout: time.Nanosecond}
		_, err := d.DialContext(ctx, "tcp", "192.0.2.1:80")
		Expect(err).To(HaveOccurred())
		var ne net.Error
		Expect(errors.As(err, &ne) && ne.Timeout()).To(BeTrue(), "the dial must time out: %v", err)
		Expect(failkind.Of(&url.Error{Op: "Post", URL: "http://192.0.2.1", Err: err})).To(Equal(failkind.ConnectTimeout))
		Expect(failkind.Of(&url.Error{Op: "Post", URL: "http://192.0.2.1", Err: &catalog.DialError{Failure: catalog.DialConnect, Err: err}})).
			To(Equal(failkind.ConnectTimeout))
		dctx, cancel := context.WithTimeout(ctx, time.Nanosecond)
		defer cancel()
		_, err = (&net.Dialer{}).DialContext(dctx, "tcp", "192.0.2.1:80")
		Expect(err).To(HaveOccurred())
		Expect(failkind.Of(err)).To(Equal(failkind.ConnectTimeout))
	})

	It("names a connection that the upstream closed or reset before a full answer reset", func(ctx SpecContext) {
		for name, serve := range map[string]func(net.Conn){
			"close before the head": func(c net.Conn) { _ = c.Close() },
			"short head": func(c net.Conn) {
				_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n"))
				_ = c.Close()
			},
			"reset": func(c net.Conn) {
				_ = c.(*net.TCPConn).SetLinger(0)
				_ = c.Close()
			},
		} {
			l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			go func() {
				c, err := l.Accept()
				if err != nil {
					return
				}
				buf := make([]byte, 4096)
				_, _ = c.Read(buf)
				serve(c)
			}()
			err = get(ctx, "http://"+l.Addr().String()+"/")
			_ = l.Close()
			Expect(err).To(HaveOccurred(), name)
			Expect(failkind.Of(err)).To(Equal(failkind.Reset), "%s: %v", name, err)
		}
	})

	It("names a certificate that the gateway cannot verify tls", func(ctx SpecContext) {
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		DeferCleanup(srv.Close)
		err := get(ctx, srv.URL)
		Expect(err).To(HaveOccurred())
		Expect(failkind.Of(err)).To(Equal(failkind.TLS))
	})

	It("names a lookup failure dns, from net and from the URL policy dialer", func() {
		dnsErr := &net.DNSError{Err: "no such host", Name: "x.invalid", IsNotFound: true}
		Expect(failkind.Of(&url.Error{Op: "Post", URL: "http://x.invalid", Err: &net.OpError{Op: "dial", Err: dnsErr}})).To(Equal(failkind.DNS))
		Expect(failkind.Of(&catalog.DialError{Failure: catalog.DialLookupTemporary, Err: errors.New("lookup timed out")})).To(Equal(failkind.DNS))
	})

	It("names a refusal of the URL policy policy", func() {
		err := &url.Error{Op: "Post", URL: "http://10.0.0.1", Err: &catalog.DialError{Failure: catalog.DialPolicy, Err: errors.New("refused")}}
		Expect(failkind.Of(err)).To(Equal(failkind.Policy))
	})

	It("names a deadline timeout and a cancel canceled", func() {
		Expect(failkind.Of(fmt.Errorf("call: %w", context.DeadlineExceeded))).To(Equal(failkind.Timeout))
		Expect(failkind.Of(fmt.Errorf("call: %w", context.Canceled))).To(Equal(failkind.Canceled))
	})

	It("names an HTTP answer by its status class", func() {
		Expect(failkind.Of(fmt.Errorf("POST: %w", &failkind.StatusError{Code: 401}))).To(Equal(failkind.HTTP4xx))
		Expect(failkind.Of(fmt.Errorf("POST: %w", &failkind.StatusError{Code: 429}))).To(Equal(failkind.HTTP4xx))
		Expect(failkind.Of(fmt.Errorf("POST: %w", &failkind.StatusError{Code: 503}))).To(Equal(failkind.HTTP5xx))
	})

	It("names every other error error, and its text never decides", func() {
		Expect(failkind.Of(errors.New("tls: dns timeout connection refused 503"))).To(Equal(failkind.Other))
		Expect(failkind.Of(nil)).To(Equal(failkind.Kind("")))
	})

	It("gives no secret in the text of a status error", func() {
		Expect((&failkind.StatusError{Code: 502}).Error()).To(Equal("the upstream answered with HTTP status 502"))
	})
})
