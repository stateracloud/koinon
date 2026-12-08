// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"time"
)

// DefaultReplyWriteTimeout bounds the write of one reply to the agent when Options.ReplyWriteTimeout is zero.
// A reply is at most about [DefaultMaxResponseBytes] (4 MiB), so the default allows a client that reads at
// 140 KiB/s. It is also the margin of the default drain over [MinDrain], so a call that ends at the drain's
// last moment still has the bound to write its reply.
const DefaultReplyWriteTimeout = 30 * time.Second

// replyWriter puts the write of one reply under a deadline. The deadline starts with the first byte of the
// reply (its first WriteHeader, Write or Flush), so the call before it is not under the bound: the guard's
// approval wait and the upstream call have their own bound (Options.CallTimeout). With JSONResponse the SDK
// writes nothing before the result is ready. net/http removes the deadline when the request ends, so the
// next request on a kept-alive connection starts without it.
type replyWriter struct {
	http.ResponseWriter
	rc    *http.ResponseController
	bound time.Duration
	m     *Metrics

	arm sync.Once
	cut sync.Once
}

func newReplyWriter(w http.ResponseWriter, bound time.Duration, m *Metrics) *replyWriter {
	return &replyWriter{ResponseWriter: w, rc: http.NewResponseController(w), bound: bound, m: m}
}

func (w *replyWriter) start() {
	w.arm.Do(func() { _ = w.rc.SetWriteDeadline(time.Now().Add(w.bound)) })
}

func (w *replyWriter) ended(err error) error {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		w.cut.Do(w.m.replyWriteCut)
	}
	return err
}

func (w *replyWriter) WriteHeader(code int) {
	w.start()
	w.ResponseWriter.WriteHeader(code)
}

func (w *replyWriter) Write(p []byte) (int, error) {
	w.start()
	n, err := w.ResponseWriter.Write(p)
	return n, w.ended(err)
}

// FlushError is the flush that http.ResponseController calls.
func (w *replyWriter) FlushError() error {
	w.start()
	return w.ended(w.rc.Flush())
}

// Unwrap lets http.ResponseController reach the connection's own writer.
func (w *replyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// replyHold keeps the slots of the call caps that one HTTP request took until the gateway has written the
// request's reply (or the write bound cut it). The SDK writes the reply after the tools/call handler
// returns, so the handler hands its release here and the request's handler runs it when it returns. A
// release handed over after that (the client went away while its call still ran) runs at once.
type replyHold struct {
	mu       sync.Mutex
	done     bool
	releases []func()
}

type replyHoldKey struct{}

func (h *replyHold) keep(release func()) {
	h.mu.Lock()
	if !h.done {
		h.releases = append(h.releases, release)
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	release()
}

func (h *replyHold) end() {
	h.mu.Lock()
	h.done = true
	rs := h.releases
	h.releases = nil
	h.mu.Unlock()
	for _, r := range rs {
		r()
	}
}

// releaseAfterReply runs release when the reply of ctx's request is written, or at once outside a request.
func releaseAfterReply(ctx context.Context, release func()) {
	if h, ok := ctx.Value(replyHoldKey{}).(*replyHold); ok {
		h.keep(release)
		return
	}
	release()
}
