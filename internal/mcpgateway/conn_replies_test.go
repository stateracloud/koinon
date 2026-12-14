// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// feedTransport connects to a target whose messages come from msgs.
type feedTransport struct{ msgs chan jsonrpc.Message }

func (f feedTransport) Connect(context.Context) (mcp.Connection, error) { return feedConn(f), nil }

type feedConn struct{ msgs chan jsonrpc.Message }

func (f feedConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	select {
	case m := <-f.msgs:
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (feedConn) Write(context.Context, jsonrpc.Message) error { return nil }
func (feedConn) Close() error                                 { return nil }
func (feedConn) SessionID() string                            { return "" }

// heldReplies is a guard that holds each reply from the target until release is closed.
type heldReplies struct{ release chan struct{} }

func (h heldReplies) Inspect(ctx context.Context, m Message) Verdict {
	if m.Dir == FromUpstream && m.Kind != KindRequest && m.Kind != KindNotification {
		select {
		case <-h.release:
		case <-ctx.Done():
		}
	}
	return Verdict{}
}

// A reply to a call that the gateway sent is always inspected, also when more replies than the
// worker bound are in inspection at the same time. The number of such replies is bounded by the
// calls in flight, which the call caps bound (#1858).
func TestRepliesToOwnCallsPassTheWorkerBound(t *testing.T) {
	const calls = 2*maxInboundWorkers + 8
	feed := make(chan jsonrpc.Message)
	guard := heldReplies{release: make(chan struct{})}
	tr := &guardTransport{inner: feedTransport{msgs: feed}, guard: guard, target: "t", timeout: 30 * time.Second}
	conn, err := tr.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx := context.Background()
	ids := make([]jsonrpc.ID, calls)
	for i := range calls {
		id, err := jsonrpc.MakeID(float64(i + 1))
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
		params, _ := json.Marshal(map[string]any{"name": "echo"})
		if err := conn.Write(ctx, &jsonrpc.Request{ID: id, Method: "tools/call", Params: params}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range ids {
		select {
		case feed <- &jsonrpc.Response{ID: id, Result: json.RawMessage(`{"content":[]}`)}:
		case <-time.After(5 * time.Second):
			t.Fatal("the gateway stopped reading the target")
		}
	}
	close(guard.release)
	seen := map[string]bool{}
	for range calls {
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		msg, err := conn.Read(rctx)
		cancel()
		if err != nil {
			t.Fatalf("after %d replies: %v", len(seen), err)
		}
		r, ok := msg.(*jsonrpc.Response)
		if !ok || r.Error != nil {
			t.Fatalf("got %#v, want a result", msg)
		}
		seen[idKey(r.ID)] = true
	}
	if len(seen) != calls {
		t.Fatalf("got %d distinct replies, want %d", len(seen), calls)
	}
}

// A reply that answers no call of the gateway still takes a place in the worker bound, and a
// reply with no place ends the connection.
func TestUnmatchedRepliesKeepTheWorkerBound(t *testing.T) {
	feed := make(chan jsonrpc.Message)
	guard := heldReplies{release: make(chan struct{})}
	tr := &guardTransport{inner: feedTransport{msgs: feed}, guard: guard, target: "t", timeout: 30 * time.Second}
	conn, err := tr.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for i := range maxInboundWorkers + 1 {
		id, _ := jsonrpc.MakeID(float64(1000 + i))
		select {
		case feed <- &jsonrpc.Response{ID: id, Result: json.RawMessage(`{}`)}:
		case <-time.After(5 * time.Second):
			t.Fatal("the gateway stopped reading the target")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for !tr.dead() {
		if time.Now().After(deadline) {
			t.Fatal("a reply over the bound did not end the connection")
		}
		time.Sleep(time.Millisecond)
	}
	close(guard.release)
	var gerr error
	for {
		rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, gerr = conn.Read(rctx)
		cancel()
		if gerr != nil {
			break
		}
	}
	if errors.Is(gerr, context.DeadlineExceeded) {
		t.Fatal("the connection did not end")
	}
}

// A reply to a request of the gateway that has no cap (tools/list, prompts/list, prompts/get, ping)
// keeps a place in the worker bound: only the call caps bound the replies that pass it (#1858).
func TestUncappedRepliesKeepTheWorkerBound(t *testing.T) {
	feed := make(chan jsonrpc.Message)
	guard := heldReplies{release: make(chan struct{})}
	tr := &guardTransport{inner: feedTransport{msgs: feed}, guard: guard, target: "t", timeout: 30 * time.Second}
	conn, err := tr.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	defer close(guard.release)
	ctx := context.Background()
	for i := range maxInboundWorkers + 1 {
		id, _ := jsonrpc.MakeID(float64(i + 1))
		if err := conn.Write(ctx, &jsonrpc.Request{ID: id, Method: "tools/list"}); err != nil {
			t.Fatal(err)
		}
		select {
		case feed <- &jsonrpc.Response{ID: id, Result: json.RawMessage(`{"tools":[]}`)}:
		case <-time.After(5 * time.Second):
			t.Fatal("the gateway stopped reading the target")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for !tr.dead() {
		if time.Now().After(deadline) {
			t.Fatal("a tools/list reply over the bound did not end the connection")
		}
		time.Sleep(time.Millisecond)
	}
}
