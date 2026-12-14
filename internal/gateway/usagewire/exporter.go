// SPDX-License-Identifier: Apache-2.0

package usagewire

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/stateracloud/koinon/internal/gateway"
)

// ExporterOptions configures an [Exporter].
type ExporterOptions struct {
	// URL is the base URL of koinon-api's internal listener, the one that serves the OTLP receiver and
	// the State stream. The exporter posts to URL + LogsPath.
	URL string
	// Token returns the bearer token of that listener, read afresh for every export so a rotated
	// token takes effect without a restart.
	Token func() (string, error)
	// HTTPClient sends the exports. Nil means a client with a 60 s timeout: the receiver writes a
	// batch to the ledger before it answers, and a client that gives up early only sends it again.
	HTTPClient *http.Client
	// Logger gets the exporter's own log lines. They carry counts, never records.
	Logger *slog.Logger
	// MaxQueue bounds the records kept while the receiver is away, the batches in flight included.
	// Zero means 10000. When it is full the oldest record is dropped and counted: the gateway serves
	// on, and a lost record is a lost charge, so Dropped is a metric to alert on.
	MaxQueue int
	// BatchSize is the most records in one export. Zero means 256.
	BatchSize int
	// Interval is how often a partial batch is sent. Zero means 1 second.
	Interval time.Duration
	// Concurrency is the most batches in flight at one time. Zero means 4. The receiver takes a
	// replayed record once, so the order in which batches land does not matter.
	Concurrency int
}

// The state of a queued record.
const (
	waiting  uint8 = iota // not sent, or its batch failed
	inFlight              // in a batch that has no answer yet
	taken                 // the receiver took its batch; it leaves once the records before it leave
)

// Exporter queues usage records and sends them to koinon-api as OTLP logs exports. Record never
// blocks the request path: it only appends to a bounded queue.
type Exporter struct {
	o ExporterOptions

	mu      sync.Mutex
	queue   []gateway.UsageRecord
	state   []uint8 // the state of each record in queue
	head    int64   // the sequence number of queue[0]
	dropped int64
	sent    int64
	wake    chan struct{}
	done    chan struct{}
}

// NewExporter returns an Exporter; Run sends.
func NewExporter(o ExporterOptions) *Exporter {
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.MaxQueue <= 0 {
		o.MaxQueue = 10000
	}
	if o.BatchSize <= 0 {
		o.BatchSize = 256
	}
	if o.Interval <= 0 {
		o.Interval = time.Second
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 4
	}
	return &Exporter{o: o, wake: make(chan struct{}, 1), done: make(chan struct{})}
}

// Record queues r for export.
func (e *Exporter) Record(r gateway.UsageRecord) {
	e.mu.Lock()
	if len(e.queue) >= e.o.MaxQueue {
		e.queue, e.state = e.queue[1:], e.state[1:]
		e.head++
		e.dropped++
		e.trim()
	}
	e.queue = append(e.queue, r)
	e.state = append(e.state, waiting)
	full := len(e.queue) >= e.o.BatchSize
	e.mu.Unlock()
	if full {
		select {
		case e.wake <- struct{}{}:
		default:
		}
	}
}

// trim removes the taken records at the head of the queue. The caller holds mu.
func (e *Exporter) trim() {
	i := 0
	for i < len(e.state) && e.state[i] == taken {
		i++
	}
	e.queue, e.state = e.queue[i:], e.state[i:]
	e.head += int64(i)
}

// Dropped is how many records the exporter has dropped: from the head of a full queue, refused by the receiver,
// and still queued when the last flush at shutdown ended.
func (e *Exporter) Dropped() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dropped
}

// Queued is how many records wait for export, the batches in flight included.
func (e *Exporter) Queued() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, s := range e.state {
		if s != taken {
			n++
		}
	}
	return n
}

// Run sends queued records until ctx ends, then makes a last attempt to send what is left (within
// flushTimeout) and returns. It backs off while the receiver fails and keeps the records.
func (e *Exporter) Run(ctx context.Context, flushTimeout time.Duration) {
	defer close(e.done)
	tick := time.NewTicker(e.o.Interval)
	defer tick.Stop()
	backoff := time.Duration(0)
	for {
		select {
		case <-ctx.Done():
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
			defer cancel()
			for e.Queued() > 0 {
				if err := e.drain(fctx); err != nil {
					e.o.Logger.Warn("usage export: records lost at shutdown", "queued", e.Queued(), "err", err)
					e.loseQueue()
					return
				}
			}
			return
		case <-tick.C:
		case <-e.wake:
		}
		if backoff > 0 {
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				continue
			}
		}
		err := e.drain(ctx)
		switch {
		case err == nil:
			backoff = 0
		case backoff == 0:
			backoff = time.Second
		default:
			backoff = min(backoff*2, 30*time.Second)
		}
		if err != nil && ctx.Err() == nil {
			e.o.Logger.Warn("usage export failed; records stay queued", "queued", e.Queued(), "err", err)
		}
	}
}

// loseQueue counts the records that are still queued as dropped and empties the queue: Run calls it when the last
// flush at shutdown ends with records left, which are lost (#1878). A lost record is a lost charge. A taken record
// behind a waiting one is already sent, so it is not counted. drain has returned, so no batch is in flight.
func (e *Exporter) loseQueue() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range e.state {
		if s != taken {
			e.dropped++
		}
	}
	e.head += int64(len(e.queue))
	e.queue, e.state = nil, nil
}

// Done is closed once Run has returned.
func (e *Exporter) Done() <-chan struct{} { return e.done }

// drain sends batches on up to Concurrency connections until no record waits, a post fails or ctx
// ends. It returns the first error.
func (e *Exporter) drain(ctx context.Context) error {
	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
	)
	stop, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	for range e.o.Concurrency {
		wg.Go(func() {
			for ctx.Err() == nil && stop.Err() == nil {
				more, err := e.flushOnce(ctx)
				if err != nil {
					once.Do(func() { first = err; cancel() })
					return
				}
				if !more {
					return
				}
			}
		})
	}
	wg.Wait()
	if first == nil {
		first = ctx.Err()
	}
	return first
}

// flushOnce takes the first waiting records off the queue as one batch and sends it. A batch the
// receiver took leaves the queue; a failed batch waits again. It reports false when no record waits.
func (e *Exporter) flushOnce(ctx context.Context) (bool, error) {
	e.mu.Lock()
	i := 0
	for i < len(e.state) && e.state[i] != waiting {
		i++
	}
	j := i
	for j < len(e.state) && j-i < e.o.BatchSize && e.state[j] == waiting {
		e.state[j] = inFlight
		j++
	}
	batch := append([]gateway.UsageRecord(nil), e.queue[i:j]...)
	from := e.head + int64(i)
	e.mu.Unlock()
	if len(batch) == 0 {
		return false, nil
	}
	err := e.post(ctx, batch)
	e.mu.Lock()
	defer e.mu.Unlock()
	// A record dropped from the head of a full queue meanwhile is no longer here (it was counted as
	// dropped); only the rest of the batch changes state.
	next := waiting
	if err == nil {
		next = taken
		e.sent += int64(len(batch))
	}
	for s := max(from, e.head); s < from+int64(len(batch)); s++ {
		e.state[s-e.head] = next
	}
	e.trim()
	return true, err
}

func (e *Exporter) post(ctx context.Context, batch []gateway.UsageRecord) error {
	token, err := e.o.Token()
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	body, err := proto.Marshal(Encode(batch))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.o.URL+LogsPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := e.o.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	// 200 is taken, partial success included: a record the receiver rejected (an unknown agent) is
	// rejected again on a replay. 4xx but 429 is final for the batch too; the rest is retried.
	switch {
	case resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusUnauthorized:
		e.o.Logger.Error("usage export refused; batch dropped", "status", resp.StatusCode, "records", len(batch))
		e.mu.Lock()
		e.dropped += int64(len(batch))
		e.mu.Unlock()
		return nil
	}
	return fmt.Errorf("receiver answered %d", resp.StatusCode)
}
