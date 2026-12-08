// SPDX-License-Identifier: Apache-2.0

package loadtest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ModelEndpoint is a model endpoint under load: the chat completions route of a gateway, or of the
// fake model server for the direct run.
type ModelEndpoint struct {
	// Driver names the gateway in the report.
	Driver string
	// BaseURL is the URL the route paths hang under, such as http://127.0.0.1:8080/v1.
	BaseURL string
	// Key is the agent's gateway key, sent as a bearer token. Empty sends none (the direct run).
	Key string
}

// The models of the fake model server's load scripts ([WriteModelScripts]).
const (
	// ModelChat answers at once.
	ModelChat = "load-chat"
	// ModelStream answers a stream of [StreamEvents] events, [StreamInterval] apart.
	ModelStream = "load-stream"
	// ModelDrain answers a stream of about 2.75 seconds, so calls are in flight at a signal.
	ModelDrain = "load-drain"
	// ModelSlow answers after 100 ms, so many calls are in flight at the same time (the budget run).
	ModelSlow = "load-slow"
)

// Every load script reports this usage, so every call has the same cost.
const (
	CallInputTokens  = 1000
	CallOutputTokens = 100
)

// StreamInterval is the time between two events of a [ModelStream] response, and StreamEvents the
// number of its SSE events with the usage chunk and [DONE]: the role chunk, 20 words, the finish
// chunk, the usage chunk and [DONE]. A stream lasts about (StreamEvents-1) * StreamInterval.
const (
	StreamInterval = 500 * time.Millisecond
	StreamEvents   = 24
)

// ModelCall is one chat completions call: its body and whether it streams.
type ModelCall struct {
	Model  string
	Stream bool
}

func (c ModelCall) body() []byte {
	m := map[string]any{
		"model": c.Model, "stream": c.Stream, "max_tokens": CallOutputTokens,
		"messages": []map[string]string{{"role": "user", "content": "load"}},
	}
	if c.Stream {
		// The gateway sets it itself; the direct run needs it for the usage chunk.
		m["stream_options"] = map[string]bool{"include_usage": true}
	}
	b, _ := json.Marshal(m)
	return b
}

// CallStats is what a stream call saw.
type CallStats struct {
	// FirstByte is the time from the start of the call to the first byte of the response body.
	FirstByte time.Duration
	// Events is the number of SSE data events received, [DONE] included.
	Events int
}

// Do makes one call and returns an error unless the answer is 200 and complete: a JSON body with
// usage, or a stream that ends with [DONE] after a usage chunk.
func (e ModelEndpoint) Do(ctx context.Context, c ModelCall) (CallStats, error) {
	var st CallStats
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(e.BaseURL, "/")+"/chat/completions", bytes.NewReader(c.body()))
	if err != nil {
		return st, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.Key != "" {
		req.Header.Set("Authorization", "Bearer "+e.Key)
	}
	t0 := time.Now()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return st, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return st, &StatusError{Status: resp.StatusCode, Body: string(b)}
	}
	if !c.Stream {
		var out struct {
			Usage *json.RawMessage `json:"usage"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return st, fmt.Errorf("read the answer: %w", err)
		}
		st.FirstByte = time.Since(t0)
		if out.Usage == nil {
			return st, errors.New("the answer has no usage")
		}
		return st, nil
	}
	sc := bufio.NewScanner(resp.Body)
	usage, done := false, false
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if st.Events == 0 {
			st.FirstByte = time.Since(t0)
		}
		st.Events++
		if data == "[DONE]" {
			done = true
			continue
		}
		usage = usage || strings.Contains(data, `"usage":{`)
	}
	switch {
	case sc.Err() != nil:
		return st, fmt.Errorf("read the stream: %w", sc.Err())
	case !done:
		return st, errors.New("the stream ended without [DONE]")
	case !usage:
		return st, errors.New("the stream has no usage chunk")
	}
	return st, nil
}

// StatusError is an answer other than 200.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	// The kind of the error (errorKind) is the text before the first digit: the refusal's own word first.
	word := "refused"
	for _, w := range []string{"budget_exceeded", "draining", "model_not_found", "unknown gateway key"} {
		if strings.Contains(e.Body, w) {
			word = w
			break
		}
	}
	return fmt.Sprintf("%s: HTTP %d", word, e.Status)
}

// IsBudgetRefusal reports whether err is the gateway's budget stop (429 budget_exceeded).
func IsBudgetRefusal(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == http.StatusTooManyRequests && strings.Contains(se.Body, "budget_exceeded")
}

// modelWorker is a worker whose calls are c. onDone, when set, gets the stats of each call that succeeded.
func (e ModelEndpoint) modelWorker(c ModelCall, onDone func(CallStats)) Worker {
	return Worker{Op: func(ctx context.Context) error {
		st, err := e.Do(ctx, c)
		if err == nil && onDone != nil {
			onDone(st)
		}
		return err
	}}
}

// NewModelWorker is a worker for a driver's own scenario (a drain): each call is c.
func (e ModelEndpoint) NewModelWorker(c ModelCall) Worker { return e.modelWorker(c, nil) }

// ChatCalls is the sustained-calls scenario of the model path: conc callers each make a
// non-streaming call in a loop (closed loop), as [Endpoint.ToolCalls] does on the MCP path.
func (e ModelEndpoint) ChatCalls(ctx context.Context, conc int, warmup, d time.Duration) (Result, error) {
	return e.run(ctx, Spec{
		Name: "chat/completions", Concurrency: conc, Duration: d, Warmup: warmup,
		NewWorker: func(context.Context, int) (Worker, error) {
			return e.modelWorker(ModelCall{Model: ModelChat}, nil), nil
		},
	})
}

// Streams is the long-stream scenario of the model path: conc callers each hold a stream of
// [StreamEvents] events, [StreamInterval] apart, in a loop. The notes eventsReceived and
// eventsExpected (completed calls times StreamEvents) show whether the gateway forwards every event,
// and ttftP50Ms and ttftP99Ms are the time to the first event.
func (e ModelEndpoint) Streams(ctx context.Context, conc int, d time.Duration) (Result, error) {
	var (
		mu    sync.Mutex
		ttft  []time.Duration
		got   atomic.Int64
		calls atomic.Int64
	)
	res, err := e.run(ctx, Spec{
		Name: fmt.Sprintf("stream %dx%s", StreamEvents, StreamInterval), Concurrency: conc, Duration: d,
		NewWorker: func(context.Context, int) (Worker, error) {
			return e.modelWorker(ModelCall{Model: ModelStream, Stream: true}, func(st CallStats) {
				calls.Add(1)
				got.Add(int64(st.Events))
				mu.Lock()
				ttft = append(ttft, st.FirstByte)
				mu.Unlock()
			}), nil
		},
	})
	slices.Sort(ttft)
	if res.Notes == nil {
		res.Notes = map[string]float64{}
	}
	res.Notes["eventsReceived"] = float64(got.Load())
	res.Notes["eventsExpected"] = float64(calls.Load() * StreamEvents)
	res.Notes["ttftP50Ms"] = msOf(Percentile(ttft, 50))
	res.Notes["ttftP99Ms"] = msOf(Percentile(ttft, 99))
	return res, err
}

func msOf(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// Custom runs a spec of the driver's own with this endpoint's name.
func (e ModelEndpoint) Custom(ctx context.Context, spec Spec) (Result, error) {
	return e.run(ctx, spec)
}

func (e ModelEndpoint) run(ctx context.Context, spec Spec) (Result, error) {
	res, err := Run(ctx, spec)
	res.Driver = e.Driver
	return res, err
}
