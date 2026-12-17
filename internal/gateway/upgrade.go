// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"net"
	"net/http"

	"golang.org/x/net/http/httpguts"
)

// UpgradeRefused is the body of the answer to a request that asks for a connection upgrade.
const UpgradeRefused = "refused: the gateway refuses connection upgrades on every listener for actors"

// switchRefused is the body of the answer that takes the place of a 101 from a handler or an upstream.
const switchRefused = "refused: the upstream switched protocols, and the gateway refuses connection upgrades on every listener for actors"

// RefuseUpgrades wraps the handler of a listener for actors: the gateway refuses connection upgrades on every
// listener for actors.
//   - A request that asks for an upgrade (an Upgrade header, the token "upgrade" in Connection, or the HTTP/2
//     pseudo-header :protocol) and a CONNECT get 400 before next sees them, so they never go upstream.
//   - next cannot answer 101: the answer becomes 502. next cannot take over the connection either, so no
//     switch of protocol that an upstream answers reaches the actor.
func RefuseUpgrades(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect || AsksUpgrade(r.Header) {
			w.Header().Set(DoNotRetryHeader, DoNotRetryValue)
			http.Error(w, UpgradeRefused, http.StatusBadRequest)
			return
		}
		next.ServeHTTP(&noSwitch{ResponseWriter: w}, r)
	})
}

// AsksUpgrade reports whether h asks for a connection upgrade: it holds an Upgrade header (also an empty one), the
// token "upgrade" in Connection (in any case, on any Connection line), or the pseudo-header :protocol of an HTTP/2
// extended CONNECT.
func AsksUpgrade(h http.Header) bool {
	if _, ok := h["Upgrade"]; ok {
		return true
	}
	if _, ok := h[":protocol"]; ok {
		return true
	}
	return httpguts.HeaderValuesContainsToken(h["Connection"], "upgrade")
}

// noSwitch is the ResponseWriter of a listener for actors. It turns a 101 into 502 and refuses to hand over the
// connection. The other methods (Write, Flush, and the deadlines through Unwrap) reach the ResponseWriter of the
// server, until a 101 was refused: from then on they reach an ended answer.
type noSwitch struct {
	http.ResponseWriter
}

func (s *noSwitch) WriteHeader(code int) {
	if code != http.StatusSwitchingProtocols {
		s.ResponseWriter.WriteHeader(code)
		return
	}
	clear(s.Header())
	s.Header().Set(DoNotRetryHeader, DoNotRetryValue)
	http.Error(s.ResponseWriter, switchRefused, http.StatusBadGateway)
	s.ResponseWriter = ended{}
}

// ended is the ResponseWriter of an answer that is complete: it takes nothing more.
type ended struct{}

func (ended) Header() http.Header       { return http.Header{} }
func (ended) WriteHeader(int)           {}
func (ended) Write([]byte) (int, error) { return 0, http.ErrNotSupported }

// Hijack refuses: the connection of an actor is never handed to a handler.
func (s *noSwitch) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
}

// Flush keeps streamed answers (server-sent events) streaming.
func (s *noSwitch) Flush() { _ = s.FlushError() }

// FlushError is the Flush of http.ResponseController, with the error of the server.
func (s *noSwitch) FlushError() error { return http.NewResponseController(s.ResponseWriter).Flush() }

// Unwrap lets http.ResponseController reach the ResponseWriter of the server.
func (s *noSwitch) Unwrap() http.ResponseWriter { return s.ResponseWriter }
