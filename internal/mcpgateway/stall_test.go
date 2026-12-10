// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"net"
	"net/http/httptest"
	"os"
	"sync"
	"time"
)

// stallListener wraps the listener of a front server. The server takes no write on the connection of a client
// that stall named: each Write waits until the write deadline of the connection passes, then fails with
// os.ErrDeadlineExceeded, as a write to a client that does not read fails once the socket buffers are full. So a
// spec of the write bound does not depend on the size of the kernel's socket buffers, which differs by system
// (macOS keeps them large on loopback). A connection with no deadline waits until it is closed.
type stallListener struct {
	net.Listener

	mu      sync.Mutex
	stalled map[string]bool // the local addresses of the clients that do not read
}

// listenStalling puts a stallListener in front of an unstarted server.
func listenStalling(s *httptest.Server) *stallListener {
	l := &stallListener{Listener: s.Listener, stalled: map[string]bool{}}
	s.Listener = l
	return l
}

// stall makes the server take no write on the connection of the client c. Call it before c sends a request.
func (l *stallListener) stall(c net.Conn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stalled[c.LocalAddr().String()] = true
}

func (l *stallListener) isStalled(addr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stalled[addr]
}

func (l *stallListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &stallConn{Conn: c, l: l, changed: make(chan struct{}), closed: make(chan struct{})}, nil
}

type stallConn struct {
	net.Conn
	l *stallListener

	mu       sync.Mutex
	deadline time.Time     // the write deadline
	changed  chan struct{} // closed when the write deadline changes
	once     sync.Once
	closed   chan struct{}
}

func (c *stallConn) setWriteDeadline(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = t
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *stallConn) SetWriteDeadline(t time.Time) error {
	c.setWriteDeadline(t)
	return c.Conn.SetWriteDeadline(t)
}

func (c *stallConn) SetDeadline(t time.Time) error {
	c.setWriteDeadline(t)
	return c.Conn.SetDeadline(t)
}

func (c *stallConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *stallConn) Write(p []byte) (int, error) {
	if !c.l.isStalled(c.RemoteAddr().String()) {
		return c.Conn.Write(p)
	}
	for {
		c.mu.Lock()
		d, changed := c.deadline, c.changed
		c.mu.Unlock()
		var expired <-chan time.Time
		var t *time.Timer
		if !d.IsZero() {
			t = time.NewTimer(time.Until(d))
			expired = t.C
		}
		select {
		case <-expired:
			return 0, &net.OpError{Op: "write", Net: "tcp", Source: c.LocalAddr(), Addr: c.RemoteAddr(), Err: os.ErrDeadlineExceeded}
		case <-changed:
		case <-c.closed:
			if t != nil {
				t.Stop()
			}
			return 0, net.ErrClosed
		}
		if t != nil {
			t.Stop()
		}
	}
}
