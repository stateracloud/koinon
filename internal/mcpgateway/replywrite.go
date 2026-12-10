// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"errors"
	"log/slog"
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
//
// A streamed reply (stream, #1744) writes while its call runs, so one deadline from the first byte would cut a
// call that streams longer than the bound. It has a deadline for each write instead, plus a total bound from the
// start of the request: a stalled agent is cut one bound after its last write, and an agent that keeps reading
// is never cut before the call can end.
type replyWriter struct {
	http.ResponseWriter
	rc    *http.ResponseController
	bound time.Duration
	m     *Metrics
	log   *slog.Logger

	arm  sync.Once
	cut  sync.Once
	warn sync.Once

	streamed bool      // a deadline for each write, up to end
	end      time.Time // the total bound of a streamed reply
	onCut    func()    // ends the request of a streamed reply when the bound cut it
}

func newReplyWriter(w http.ResponseWriter, bound time.Duration, m *Metrics, log *slog.Logger) *replyWriter {
	return &replyWriter{ResponseWriter: w, rc: http.NewResponseController(w), bound: bound, m: m, log: log}
}

// stream makes the reply a streamed one: each write gets the bound, and no write ends later than total after now.
// onCut runs once when a deadline cuts a write. It must be called before the first byte of the reply.
func (w *replyWriter) stream(total time.Duration, onCut func()) {
	w.streamed, w.end, w.onCut = true, time.Now().Add(total), onCut
}

func (w *replyWriter) start() {
	if w.streamed {
		// The SDK writes one stream from one goroutine at a time (its stream lock), so the deadlines do not race.
		t := time.Now().Add(w.bound)
		if t.After(w.end) {
			t = w.end
		}
		w.deadline(t)
		return
	}
	w.arm.Do(func() { w.deadline(time.Now().Add(w.bound)) })
}

func (w *replyWriter) deadline(t time.Time) {
	if err := w.rc.SetWriteDeadline(t); err != nil {
		// The connection cannot take a deadline, so this reply has no bound. Say so once per reply.
		w.warn.Do(func() { w.log.Warn("mcp reply write bound not applied", "err", err) })
	}
}

func (w *replyWriter) ended(err error) error {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		w.cut.Do(func() {
			w.m.replyWriteCut()
			if w.onCut != nil {
				w.onCut()
			}
		})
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

// FlushError is the flush that http.ResponseController calls. A JSON reply never calls it; a streamed reply calls
// it after each event.
func (w *replyWriter) FlushError() error {
	w.start()
	return w.ended(w.rc.Flush())
}

// Unwrap lets http.ResponseController reach the connection's own writer.
func (w *replyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// replyHold keeps the slots of the call caps that one HTTP request took until the gateway has written the
// request's reply (or the write bound cut it). The SDK writes the reply after the tools/call handler
// returns, so the handler hands its release here and the request's handler runs it when it returns. A
// release handed over after that runs at once. With SDK v1.9.0 that does not happen, as session.Close waits
// for the running call; the branch guards against an SDK that returns before the call ends.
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
