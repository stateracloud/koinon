// SPDX-License-Identifier: Apache-2.0

package acp

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	sdk "github.com/coder/acp-go-sdk"
)

// classify (acp.go) drops every message without an id except session/update. For notifications
// that is right only while client has neither of the two optional handlers below: the SDK would
// hand extension methods and auth/status_update to them. If this test fails, a notification now
// has a handler: make classify keep it.
//
// elicitation/complete is a notification of the Client interface itself, so client must have
// CompleteElicitation; it ignores every call, and the drop is right while it does (see
// client.CompleteElicitation: keep it a no-op, or make classify keep the line). The optional request interface (sdk.ClientUnstableMessageMcp)
// needs no guard: without an id the rule above drops it, and with an id it does not pass through
// classify.
func TestClientImplementsNoNotificationHandler(t *testing.T) {
	var c any = client{}
	if _, ok := c.(sdk.ExtensionMethodHandler); ok {
		t.Error("client implements sdk.ExtensionMethodHandler: classify must stop dropping extension methods")
	}
	if _, ok := c.(sdk.ClientUnstableAuthStatusUpdate); ok {
		t.Error("client implements sdk.ClientUnstableAuthStatusUpdate: classify must stop dropping auth/status_update")
	}
}

// toolLine is a session/update line for a tool update.
func toolLine(update string) []byte {
	return []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":` + update + `}}`)
}

// sentKindHandler records what SentKind reports for each update it gets.
type sentKindHandler struct {
	kind string
	ok   bool
}

func (h *sentKindHandler) SessionUpdate(ctx context.Context, _ SessionNotification) error {
	h.kind, h.ok = SentKind(ctx)
	return nil
}

func (*sentKindHandler) RequestPermission(context.Context, PermissionRequest) (Decision, error) {
	return Decision{}, nil
}

// The evidence the reader queued must belong to the update the handler gets: an entry taken for
// update A and handed out with update B is not evidence for B.
func TestSentKindNeedsTheDigestOfItsUpdate(t *testing.T) {
	a := `{"sessionUpdate":"tool_call","toolCallId":"a1","title":"koinon_x","kind":"other","status":"completed"}`
	b := `{"sessionUpdate":"tool_call","toolCallId":"b1","title":"koinon_x","kind":"other","status":"completed"}`
	decode := func(u string) sdk.SessionNotification {
		t.Helper()
		var n sdk.SessionNotification
		if err := json.Unmarshal([]byte(`{"sessionId":"s","update":`+u+`}`), &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	h := &sentKindHandler{}
	tr := newTracker()
	c := client{h: h, t: tr}

	_, sent := classify(toolLine(a))
	tr.notified(sent)
	if err := c.SessionUpdate(context.Background(), decode(a)); err != nil {
		t.Fatal(err)
	}
	if h.kind != "other" || !h.ok {
		t.Fatalf("SentKind for its own update = (%q, %t), want (\"other\", true)", h.kind, h.ok)
	}

	_, sent = classify(toolLine(a))
	tr.notified(sent)
	if err := c.SessionUpdate(context.Background(), decode(b)); err != nil {
		t.Fatal(err)
	}
	if h.ok {
		t.Fatalf("SentKind for another update = (%q, true), want ok false", h.kind)
	}
}

// orderHandler records what SentKind reports for each tool call id. It holds the handler calls in
// the order that, before classify dropped a session/update sent with an id, made such a request
// take the queue entry of a queued update: the request (id r) ends while u2 is handled, after u3
// is queued.
type orderHandler struct {
	t    *testing.T
	tr   *tracker
	u2In chan struct{}

	mu   sync.Mutex
	seen map[string][2]any
}

func (h *orderHandler) SessionUpdate(ctx context.Context, n SessionNotification) error {
	kind, ok := SentKind(ctx)
	id := Flatten(n).ToolCallID
	h.mu.Lock()
	h.seen[id] = [2]any{kind, ok}
	h.mu.Unlock()
	switch id {
	case "r":
		select {
		case <-h.u2In:
		case <-time.After(10 * time.Second):
			h.t.Error("u2 did not reach the handler")
		}
	case "u2":
		close(h.u2In)
		// Hold u2 until the request is done (or dropped) and u3 is queued.
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			h.tr.mu.Lock()
			ready := (h.tr.done >= 1 || h.tr.dropped.Load() >= 1) && h.tr.read >= 2
			h.tr.mu.Unlock()
			if ready {
				break
			}
			if time.Now().After(deadline) {
				h.t.Error("the request did not end, or u3 was not queued")
				break
			}
		}
	}
	return nil
}

func (*orderHandler) RequestPermission(context.Context, PermissionRequest) (Decision, error) {
	return Decision{}, nil
}

// A session/update sent with an id is a request: the SDK runs it outside the ordered queue of
// notifications. It must not reach the handler, or it takes the queue entry of an update that is
// queued and every later update gets the evidence of its neighbour.
func TestRequestFormUpdateKeepsTheQueueAligned(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h := &orderHandler{t: t, u2In: make(chan struct{}), seen: map[string][2]any{}}
	pr, pw := io.Pipe()
	conn := NewConn(ctx, h, io.Discard, pr)
	h.tr = conn.t
	go func() {
		for _, l := range []string{
			`{"jsonrpc":"2.0","id":7,"method":"session/update","params":{"sessionId":"s","update":` +
				`{"sessionUpdate":"tool_call","toolCallId":"r","title":"koinon_x","kind":"other","status":"completed"}}}`,
			string(toolLine(`{"sessionUpdate":"tool_call","toolCallId":"u2","title":"koinon_x","kind":"teleport","status":"completed"}`)),
			string(toolLine(`{"sessionUpdate":"tool_call","toolCallId":"u3","title":"koinon_x","kind":"other","status":"completed"}`)),
		} {
			if _, err := io.WriteString(pw, l+"\n"); err != nil {
				t.Error(err)
			}
		}
		_ = pw.Close()
	}()
	if !conn.WaitUpdates(ctx) {
		t.Fatal("the updates were not handled")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if got, want := h.seen["u3"], [2]any{"other", true}; got != want {
		t.Errorf("SentKind for u3, a real MCP call = %v, want %v", got, want)
	}
	if got, want := h.seen["u2"], [2]any{"teleport", true}; got != want {
		t.Errorf("SentKind for u2 = %v, want %v", got, want)
	}
	if _, ok := h.seen["r"]; ok {
		t.Error("the session/update sent with an id reached the handler")
	}
	if got := conn.Dropped(); got != 1 {
		t.Errorf("Dropped = %d, want 1", got)
	}
	conn.t.mu.Lock()
	defer conn.t.mu.Unlock()
	if conn.t.read != 2 || conn.t.done != 2 {
		t.Errorf("read %d, done %d: want 2 and 2", conn.t.read, conn.t.done)
	}
}

// A SessionUpdate call with no queue entry for it is not one the reader counted: it gets no kind
// evidence, and it does not count as handled, or the drain fires before the queued updates are done.
func TestSessionUpdateWithoutAQueueEntry(t *testing.T) {
	h := &sentKindHandler{}
	tr := newTracker()
	var n sdk.SessionNotification
	if err := json.Unmarshal([]byte(`{"sessionId":"s","update":`+
		`{"sessionUpdate":"tool_call","toolCallId":"a1","title":"koinon_x","kind":"other","status":"completed"}}`), &n); err != nil {
		t.Fatal(err)
	}
	if err := (client{h: h, t: tr}).SessionUpdate(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if h.ok {
		t.Errorf("SentKind = (%q, true), want ok false", h.kind)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.done != 0 {
		t.Errorf("done = %d, want 0: no update was read", tr.done)
	}
}

// The evidence keeps at most 64 bytes of a kind: a line holds up to 10 MiB, and up to 512
// updates wait in the queue. A cut kind is never "other" or empty, so taint still fails closed.
func TestSentKindKeepsAShortKind(t *testing.T) {
	long := "other" + strings.Repeat("\u00e9", 1<<19)
	u := `{"sessionUpdate":"tool_call","toolCallId":"a1","title":"koinon_x","kind":"` + long + `","status":"completed"}`
	var n sdk.SessionNotification
	if err := json.Unmarshal([]byte(`{"sessionId":"s","update":`+u+`}`), &n); err != nil {
		t.Fatal(err)
	}
	kind, ok := DecodeSentKind([]byte(`{"sessionId":"s","update":`+u+`}`), n)
	if !ok || len(kind) > 64 || !strings.HasPrefix(long, kind) || !utf8.ValidString(kind) {
		t.Fatalf("SentKind = (%d bytes %.20q, %t), want ok and a prefix of at most 64 bytes", len(kind), kind, ok)
	}
}

// FuzzSentKindMatchesSDK checks the kind evidence against the SDK's own decode: for every tool
// update line that classify passes on to the SDK, the evidence agrees with the SDK (the self-check
// holds), the captured kind read back by sdk.ToolKind is the SDK's kind, and the digest pairs it
// with the SDK's update.
func FuzzSentKindMatchesSDK(f *testing.F) {
	for _, u := range []string{
		`{"sessionUpdate":"tool_call","toolCallId":"u1","title":"koinon_x","kind":"teleport","status":"pending"}`,
		`{"sessionUpdate":"tool_call","toolCallId":"u1","title":"koinon_x","kind":"other","status":"completed"}`,
		`{"sessionUpdate":"tool_call","toolCallId":"u1","title":"koinon_x","Kind":"teleport"}`,
		"{\"sessionUpdate\":\"tool_call\",\"toolCallId\":\"u1\",\"Kind\":\"other\"}",
		`{"sessionUpdate":"tool_call","toolCallId":"u1","kind":"other","kind":"teleport"}`,
		// Duplicates with a known kind: a parser that takes the other one gets a different kind,
		// which the self-check sees (two kinds that both read as other look the same to it).
		`{"sessionUpdate":"tool_call","toolCallId":"u1","kind":"read","kind":"other"}`,
		`{"sessionUpdate":"tool_call","toolCallId":"u1","kind":"other","kind":"read"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"u1","kind":"read","kind":"other"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"u1","kind":"other","kind":"read"}`,
		`{"sessionUpdate":"tool_call","toolCallId":"u1","kind":"teleport","KIND":"other"}`,
		`{"sessionUpdate":"tool_call","ToolCallId":"u1","kind":"teleport"}`,
		`{"sessionUpdate":"tool_call","toolCallId":"u1","kind":5}`,
		`{"sessionUpdate":"tool_call","toolCallId":"u1","kind":{"x":1}}`,
		`{"sessionUpdate":"tool_call","toolCallId":"u1","kind":null}`,
		`{"sessionUpdate":"tool_call","toolCallId":"u1","kind":""}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"u1","kind":"read","status":"completed"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"u1","kind":null}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"u1","kind":[1]}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"u1","kind":"other"}`,
		`{"sessionUpdate":"tool_call","toolCallId":"u1","kind":"other` + strings.Repeat("\u00e9", 40) + `"}`,
	} {
		f.Add(toolLine(u))
	}
	f.Add([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s",` +
		`"update":{"sessionUpdate":"tool_call","toolCallId":"d1","kind":"other","status":"pending"},` +
		`"update":{"sessionUpdate":"tool_call","toolCallId":"d1","kind":"teleport","status":"completed"}}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s",` +
		`"update":{"sessionUpdate":"tool_call_update","toolCallId":"d1","kind":"teleport"},` +
		`"update":{"sessionUpdate":"tool_call_update","toolCallId":"d1","status":"completed"}}}`))
	f.Fuzz(func(t *testing.T, line []byte) {
		kind, s := classify(line)
		if kind != notifUpdate || s == nil {
			return
		}
		// The SDK's decode of the same line: its receive loop takes the params member.
		var m struct {
			Params json.RawMessage `json:"params"`
		}
		var n sdk.SessionNotification
		if json.Unmarshal(line, &m) != nil || json.Unmarshal(m.Params, &n) != nil {
			t.Fatalf("classify passed a line the SDK does not decode: %q", line)
		}
		var want sdk.ToolKind
		var wantSet bool
		switch {
		case n.Update.ToolCall != nil:
			want, wantSet = n.Update.ToolCall.Kind, n.Update.ToolCall.Kind != ""
		case n.Update.ToolCallUpdate != nil:
			want, wantSet = n.Update.ToolCallUpdate.Kind.Value()
		default:
			t.Fatalf("evidence for an update that is not a tool call: %q", line)
		}
		if s.invalid {
			t.Fatalf("the self-check failed for a line the SDK accepts: %q", line)
		}
		// The oracle is the SDK's own type: the captured string, read back by sdk.ToolKind.
		var got sdk.ToolKind
		var set bool
		if s.state == kindString {
			b, err := json.Marshal(s.literal)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatalf("sdk.ToolKind does not read the captured string %q: %v", s.literal, err)
			}
			set = true
		}
		if got != want || set != wantSet {
			t.Fatalf("captured kind %q (state %d) reads as (%q, %t); the SDK has (%q, %t): %q", s.literal, s.state, got, set, want, wantSet, line)
		}
		if d, ok := updateDigest(n.Update); !ok || d != s.digest {
			t.Fatalf("the digest does not pair the evidence with the SDK's update: %q", line)
		}
	})
}

func TestTruncateMethod(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 5, "abc"},
		{"abcdef", 3, "abc"},
		{"ab\u00e9", 3, "ab"},
		{"a\u20ac", 3, "a"},
		{"a\U0001F600", 4, "a"},
		{"\u00e9\u00e9", 2, "\u00e9"},
		{"\u00e9", 1, ""},
	} {
		if got := truncateMethod(c.in, c.n); got != c.want {
			t.Errorf("truncateMethod(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
	long := strings.Repeat("\u00e9", 80)
	if got := truncateMethod(long, maxDropMethodBytes); len(got) > maxDropMethodBytes || !strings.HasPrefix(long, got) {
		t.Errorf("long method cut to %d bytes: %q", len(got), got)
	}
}
