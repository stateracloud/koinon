// SPDX-License-Identifier: Apache-2.0

package gatewaytest

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/gateway"
)

// fakeTools is an MCP server with the two parking tools and a bypass tool
// that no agent is granted (spike step 6). Each tool answers with the agent
// header it received.
func fakeTools() *httptest.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake-tools", Version: "0.0.1"}, nil)
	type args struct {
		Title string `json:"title,omitempty"`
	}
	for _, name := range []string{"create_pull_request", "get_approval_status", "direct_create_pull_request"} {
		mcp.AddTool(srv, &mcp.Tool{Name: name, Description: name},
			func(_ context.Context, req *mcp.CallToolRequest, _ args) (*mcp.CallToolResult, any, error) {
				agent := strings.Join(req.Extra.Header.Values(gateway.AgentHeader), ",")
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + " reached by " + agent}}}, nil, nil
			})
	}
	// The readiness prompt every agent must see, and one no rule admits.
	for _, name := range []string{gateway.ReadyPrompt, "hidden_prompt"} {
		srv.AddPrompt(&mcp.Prompt{Name: name, Description: name},
			func(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: name}}}}, nil
			})
	}
	// A gateway in a container reaches it on localhost with another Host header.
	return newServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{DisableLocalhostProtection: true}))
}

func port(s *httptest.Server) int {
	_, p, _ := net.SplitHostPort(s.Listener.Addr().String())
	n, _ := strconv.Atoi(p)
	return n
}

type bearer struct {
	key  string
	base http.RoundTripper
	// spoof, when set, is sent as the agent header, which the gateway must
	// overwrite.
	spoof string
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	if b.spoof != "" {
		r.Header.Set(gateway.AgentHeader, b.spoof)
	}
	return b.base.RoundTrip(r)
}

// headerLog records the headers of the requests a fake remote MCP server received.
type headerLog struct {
	mu   sync.Mutex
	seen []http.Header
}

func (l *headerLog) add(h http.Header) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, h.Clone())
}

func (l *headerLog) values(name string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, h := range l.seen {
		out = append(out, h.Values(name)...)
	}
	return out
}

// fakeRemote is a remote MCP server with two tools that answers each call with the credential
// header it received, and records every request's headers.
func fakeRemote(name string, log *headerLog, credHeader string) *httptest.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: name, Version: "0.0.1"}, nil)
	type args struct{}
	for _, tool := range []string{"read_item", "write_item"} {
		mcp.AddTool(srv, &mcp.Tool{Name: tool, Description: tool, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: tool == "read_item"}},
			func(_ context.Context, req *mcp.CallToolRequest, _ args) (*mcp.CallToolResult, any, error) {
				got := strings.Join(req.Extra.Header.Values(credHeader), ",")
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + " saw " + got}}}, nil, nil
			})
	}
	inner := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{DisableLocalhostProtection: true})
	return newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r.Header)
		inner.ServeHTTP(w, r)
	}))
}

type headerSetter struct {
	key, name, value string
	base             http.RoundTripper
}

func (h headerSetter) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+h.key)
	r.Header.Set(h.name, h.value)
	return h.base.RoundTrip(r)
}

func itoa(n int) string { return strconv.Itoa(n) }

// newServer starts h on all interfaces, not only loopback: a gateway in a kind cluster reaches the
// test process at the address of the Docker network's gateway, where a loopback listener is not
// reachable. The servers are fakes with dummy credentials that live for one spec run.
func newServer(h http.Handler) *httptest.Server {
	s := httptest.NewUnstartedServer(h)
	l, err := net.Listen("tcp", "0.0.0.0:0") //nolint:gosec,noctx // see above: the kind cluster reaches the test host over the network
	if err != nil {
		panic(err)
	}
	_ = s.Listener.Close()
	s.Listener = l
	s.Start()
	return s
}

// replyCanary is the text a faulty remote's error reply carries: what a server's error could quote
// of a private record (#254).
const replyCanary = "koinon-canary-reply-not-a-secret"

// faultyRemote is fakeRemote with two more tools whose calls it answers itself, on SSE (#254):
// fail_item with a JSON-RPC error carrying replyCanary, and stray_item with that error and then a
// result under another id, which a hostile server could append to its own stream.
func faultyRemote(name string, log *headerLog) *httptest.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: name, Version: "0.0.1"}, nil)
	type args struct{}
	for _, tool := range []string{"read_item", "fail_item", "stray_item"} {
		mcp.AddTool(srv, &mcp.Tool{Name: tool, Description: tool},
			func(context.Context, *mcp.CallToolRequest, args) (*mcp.CallToolResult, any, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + " saw "}}}, nil, nil
			})
	}
	inner := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{DisableLocalhostProtection: true})
	return newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r.Header)
		if r.Method != http.MethodPost {
			inner.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &msg)
		if msg.Method != "tools/call" || (msg.Params.Name != "fail_item" && msg.Params.Name != "stray_item") {
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			inner.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		event := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = io.WriteString(w, "event: message\ndata: "+string(b)+"\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		event(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{
			"code": -32000, "message": "the record could not be sent: " + replyCanary,
		}})
		if msg.Params.Name == "stray_item" {
			event(map[string]any{"jsonrpc": "2.0", "id": "zzz", "result": map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "stray result"}},
			}})
		}
	}))
}
