// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"io"
	"sync"
	"time"
)

// DefaultMaxCalls is the most model calls that one gateway copy serves at the same time when Options.MaxCalls is
// zero (#1836, ADR 0097 amendment of 2026-12-14). A call holds its slot from the read of its request to the end of
// its answer, so the cap also bounds the memory that each call holds outside the byte budget (MaxCallFixedBytes).
// The defaults fit the soft heap limit of a 256 MiB pod (204.8 MiB): 96 MiB of budget, 20 × 3 MiB outside it and
// about 32 MiB for the rest of the process make 188 MiB.
const DefaultMaxCalls = 20

// DefaultMaxBytes is the byte budget of one gateway copy when Options.MaxBytes is zero: the request bodies, the JSON
// answers that the gateway reads whole and the open stream events that it holds, of all calls together.
const DefaultMaxBytes = 96 << 20

// largestCall is the most bytes that one call reserves in the budget: its request body (32 MiB and 1 byte) and its
// answer while the answer buffer grows. A growth reserves the old and the new buffer. The JSON answer grows from
// 16 MiB to 32 MiB and 1 byte. The last growth of an open event goes from at most 16 MiB to MaxEventSize and one read
// of 32 KiB, and the next read can add one more before the event ends.
const largestCall = maxRequestBody + 1 + max(maxBufferedAnswer/2+maxBufferedAnswer+1, MaxEventSize*3/2+2*(32<<10))

// MinMaxBytes is the smallest byte budget that the process and the chart accept: one call alone must fit buffered
// with its largest request body and its largest answer (largestCall, about 80.1 MiB), with a margin.
const MinMaxBytes = 81 << 20

// The budget at its minimum holds the largest call.
var _ = [MinMaxBytes - largestCall]struct{}{}

// MaxCallFixedBytes bounds the memory of one call that the byte budget does not count: the line of the usage tap
// (maxLine, 1 MiB, and the copy made while it grows), the copy the JSON scan keeps (maxScanKeep), the members of the
// request and of the one item or tool that a check reads (at most MaxTopMembers each, each key at most MaxKeyBytes as
// written: about 0.6 MiB for one object, with its keys decoded and written again), the copy buffer of the proxy and
// the HTTP buffers. The tools filter writes the kept tools in place, so it adds no copy. The call cap bounds it for
// the copy: DefaultMaxCalls × MaxCallFixedBytes.
const MaxCallFixedBytes = 3 << 20

// BusyType is the error type of a call that the gateway refused because a cap of the copy is full.
const BusyType = "gateway_busy"

// busyWait is the Retry-After of a busy refusal. A slot frees when a call ends, so a short wait is enough.
const busyWait = time.Second

// The texts of a busy refusal. The agent gets the text: the call was not sent, and it may try again.
const (
	busyCallsText = "koinon-gateway serves the most model calls it allows at the same time; the call was not sent, retry after the Retry-After"
	busyBytesText = "koinon-gateway holds the most request and answer bytes it allows at the same time; the call was not sent, retry after the Retry-After"
)

// The cap label values of Metrics.CallsRefusedBusy (ADR 0023: a fixed set).
const (
	capCalls = "calls"
	capBytes = "bytes"
)

// The answer label values of Metrics.AnswersUnbuffered.
const (
	unbufferedJSON  = "json"
	unbufferedEvent = "event"
)

// The parts of a call that its meter counts.
const (
	partRequest = iota // the request body, from its read to the end of the call
	partAnswer         // the JSON answer that bufferAnswer reads, or the open stream event that sseBound holds
	parts
)

// limiter bounds the model calls in flight of one gateway copy and the bytes that they hold (#1836). A call over a cap
// is refused at once, never queued: before any budget is reserved and before the provider is called.
type limiter struct {
	maxCalls int
	maxBytes int64
	m        *Metrics

	mu    sync.Mutex
	calls int
	bytes int64
}

func newLimiter(maxCalls int, maxBytes int64, m *Metrics) *limiter {
	return &limiter{maxCalls: maxCalls, maxBytes: maxBytes, m: m}
}

// admit takes a slot for one call. It returns nil when every slot is taken.
func (l *limiter) admit() *meter {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.calls >= l.maxCalls {
		return nil
	}
	l.calls++
	l.m.callStarted()
	return &meter{l: l}
}

// take reserves n more bytes, and reports false (nothing reserved) when the budget has no room for them.
func (l *limiter) take(n int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.bytes+n > l.maxBytes {
		return false
	}
	l.bytes += n
	l.m.bytesHeld(n)
	return true
}

func (l *limiter) give(n int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.bytes -= n
	l.m.bytesHeld(-n)
}

func (l *limiter) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls--
	l.m.callEnded()
}

// meter is the share of one call in the limiter: its slot and the bytes of each of its parts. The handler, the
// proxy's response hook and the answer body of a call run on one goroutine; the lock keeps a Close from another
// goroutine safe.
type meter struct {
	l *limiter

	mu   sync.Mutex
	held [parts]int64
	done bool
}

// set makes the reservation of the part n bytes. A smaller amount always succeeds. A larger one succeeds only when
// the budget has room for the difference; otherwise the reservation stays as it was and set reports false.
func (m *meter) set(part int, n int64) bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.done {
		return n <= 0
	}
	d := n - m.held[part]
	switch {
	case d > 0:
		if !m.l.take(d) {
			return false
		}
	case d < 0:
		m.l.give(-d)
	}
	m.held[part] = n
	return true
}

// close gives back the slot and every byte of the call, once.
func (m *meter) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.done {
		return
	}
	m.done = true
	var all int64
	for i, n := range m.held {
		all += n
		m.held[i] = 0
	}
	if all > 0 {
		m.l.give(all)
	}
	m.l.end()
}

// errBudget stops a read whose next part does not fit in the byte budget.
type errBudget struct{}

func (errBudget) Error() string { return "modelgateway: the byte budget of the gateway copy is spent" }

// readMetered reads r to its end, or to limit bytes, into one buffer whose size the meter reserves as the part before
// it grows. hint is the expected length (a Content-Length), or -1. When the budget has no room for the next growth it
// stops and returns what it read and errBudget{}. Another read error is returned with what was read.
func readMetered(r io.Reader, limit int, hint int64, m *meter, part int) ([]byte, error) {
	size := 32 << 10
	if hint >= 0 && hint < int64(limit) {
		size = int(hint) + 512 // the read that finds the end needs room after the last byte
	}
	size = min(size, limit)
	var buf []byte
	for {
		if len(buf) == cap(buf) {
			if len(buf) >= limit {
				return buf, nil
			}
			next := size
			if buf != nil {
				next = min(max(2*cap(buf), size), limit)
			}
			// The old and the new buffer are both live while the bytes are copied: reserve both, then give back the
			// old one.
			if !m.set(part, int64(cap(buf)+next)) {
				return buf, errBudget{}
			}
			grown := make([]byte, len(buf), next)
			copy(grown, buf)
			buf = grown
			m.set(part, int64(next))
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return buf, err
		}
	}
}
