// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
)

// counters counts what reaches the fake: each TCP connection it accepts, each TLS connection by the name in its
// ClientHello (SNI), and each request by its Host header. The proof bench of ADR 0139 (decision 14) reads them
// to show that a refused request opened no connection at the host. A request to /_fake/ is not counted, because
// the test reads the counters through it. A connection has no path, so the connections of the test's own reads
// are counted; they come through the API server's service proxy, which dials the pod address and sends no SNI,
// so they are counted under the empty name.
type counters struct {
	mu          sync.Mutex
	tcp         int
	connections map[string]int
	requests    map[string]int
}

func newCounters() *counters {
	return &counters{connections: map[string]int{}, requests: map[string]int{}}
}

// snapshot is the JSON form of GET /_fake/counts.
type snapshot struct {
	TCP         int            `json:"tcp"`
	Connections map[string]int `json:"connections"`
	Requests    map[string]int `json:"requests"`
}

func (c *counters) snapshot() snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := snapshot{TCP: c.tcp, Connections: make(map[string]int, len(c.connections)), Requests: make(map[string]int, len(c.requests))}
	for k, v := range c.connections {
		s.Connections[k] = v
	}
	for k, v := range c.requests {
		s.Requests[k] = v
	}
	return s
}

func (c *counters) serveHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(c.snapshot())
}

// hostOf is the Host header without its port, in lower case.
func hostOf(r *http.Request) string {
	h := r.Host
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(h)
}

func (c *counters) request(r *http.Request) {
	c.mu.Lock()
	c.requests[hostOf(r)]++
	c.mu.Unlock()
}

// tlsConfig counts each ClientHello by its server name. Without TLS the fake counts plain connections under the
// empty name (see listener).
func (c *counters) tlsConfig(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		// HTTP/2 as before, when the server set up TLS itself (ListenAndServeTLS).
		NextProtos: []string{"h2", "http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			c.mu.Lock()
			c.connections[strings.ToLower(hello.ServerName)]++
			c.mu.Unlock()
			return nil, nil
		},
	}
}

// listener counts each accepted TCP connection. plain is true when the fake serves no TLS: then each connection
// is also counted under the empty name, as no ClientHello names a host.
func (c *counters) listener(ln net.Listener, plain bool) net.Listener {
	return &countingListener{Listener: ln, c: c, plain: plain}
}

type countingListener struct {
	net.Listener
	c     *counters
	plain bool
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.c.mu.Lock()
	l.c.tcp++
	if l.plain {
		l.c.connections[""]++
	}
	l.c.mu.Unlock()
	return conn, nil
}
