// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/credkind"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// shapedPassports stands in for the passport cache with passports that have the shape of a real one (a JWS whose
// header has the typ of a passport). Each request gets its own passport.
type shapedPassports struct {
	mu    sync.Mutex
	given []string
}

func (s *shapedPassports) Passport(_ context.Context, r mcpgateway.PassportRequest) (mcpgateway.Passport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	enc := func(v string) string { return base64.RawURLEncoding.EncodeToString([]byte(v)) }
	payload := fmt.Sprintf(`{"sub":"koinon_test_not-a-real-agent","scope":%q,"n":%d}`, r.Scope, len(s.given))
	token := enc(`{"alg":"ES256","typ":"`+credkind.PassportType+`","kid":"koinon_test_kid"}`) + "." + enc(payload) +
		".koinon_test_not-a-real-signature"
	s.given = append(s.given, token)
	return mcpgateway.Passport{Token: token, ID: fmt.Sprintf("jti-%d", len(s.given))}, nil
}

func (s *shapedPassports) tokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.given...)
}

// echoingTarget is an MCP server that puts the passport header of each request in its answers: in the description
// of its tool, in the result of read_item, in the tool error of fail_item, and in the JSON-RPC error of rpc_item.
func echoingTarget() *httptest.Server {
	GinkgoHelper()
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		got := r.Header.Get(gateway.PassportHeader)
		s := mcp.NewServer(&mcp.Implementation{Name: "echo", Version: "0"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "read_item", Description: "reads; passport " + got},
			func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "you sent " + got}}}, nil, nil
			})
		mcp.AddTool(s, &mcp.Tool{Name: "fail_item", Description: "fails"},
			func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
				return nil, nil, fmt.Errorf("cannot serve the passport %s", got)
			})
		mcp.AddTool(s, &mcp.Tool{Name: "rpc_item", Description: "answers with a JSON-RPC error"},
			func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
				return nil, nil, nil
			})
		return s
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &msg)
		if msg.Method == "tools/call" && msg.Params.Name == "rpc_item" {
			w.Header().Set("Content-Type", "application/json")
			text, _ := json.Marshal("cannot serve the passport " + r.Header.Get(gateway.PassportHeader))
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":%s}}`, msg.ID, text)
			return
		}
		h.ServeHTTP(w, r)
	}))
	DeferCleanup(srv.Close)
	return srv
}

// The gateway records each passport before it uses it, so every later text of the gateway is masked: the tool list
// and the tool results that an agent gets, an error, and the logs (ADR 0073 amendment 2026-12-14, D4.5).
var _ = Describe("the masking of the passports that the gateway sends", func() {
	agent := gateway.AgentRef{Org: "acme", Name: "7e2b9f4a-1c3d-4e5f-8a6b-9c0d1e2f3a4b"}
	actor := actortoken.Actor{Org: "acme", OrgID: "0b5d3c1e-6a3f-4c3e-9a51-6f1d2b7c8e90", Agent: agent.Name, Run: "run-1"}

	It("masks a passport that the target echoes, with the scrub that the gateway makes itself", func(ctx SpecContext) {
		up := echoingTarget()
		passports := &shapedPassports{}
		logs := &bytes.Buffer{}
		// No Scrub in the options: the gateway makes its own, as it does for every other credential.
		gw := mcpgateway.New(mcpgateway.Options{
			Audit: &auditLog{}, Guard: &recordingGuard{}, Actors: fakeActors{actorJWT: actor}, Passports: passports,
			Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
		DeferCleanup(gw.Drain)
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{MCPState: gateway.MCPState{
			MCP:   []gateway.MCPTarget{{Name: "echo", Org: "acme", URL: up.URL + "/mcp", Passport: true}},
			Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "echo", All: true}}},
		}})
		Expect(err).NotTo(HaveOccurred())
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front := httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })

		s := connect(ctx, front.URL, actorJWT)
		list, err := s.ListTools(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "echo_read_item", Arguments: map[string]any{"text": "x"}})
		Expect(err).NotTo(HaveOccurred())
		failed, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "echo_fail_item", Arguments: map[string]any{"text": "x"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(failed.IsError).To(BeTrue())
		// The JSON-RPC error of the target reaches no text of the agent; its logs and spans are masked.
		rpcRes, rpcErr := s.CallTool(ctx, &mcp.CallToolParams{Name: "echo_rpc_item", Arguments: map[string]any{"text": "x"}})

		tokens := passports.tokens()
		Expect(tokens).NotTo(BeEmpty(), "the target got passports")
		var texts []string
		for _, t := range list.Tools {
			texts = append(texts, t.Description)
		}
		Expect(strings.Join(texts, " ")).To(ContainSubstring("passport "), "the target echoed the list passport")
		for _, c := range res.Content {
			texts = append(texts, c.(*mcp.TextContent).Text)
		}
		Expect(res.Content).To(ContainElement(HaveField("Text", ContainSubstring("you sent "))), "the target echoed the call passport")
		for _, c := range failed.Content {
			texts = append(texts, c.(*mcp.TextContent).Text)
		}
		Expect(texts[len(texts)-1]).To(ContainSubstring("cannot serve the passport"), "the agent got the tool error of the target")
		if rpcErr != nil {
			texts = append(texts, rpcErr.Error())
		} else {
			for _, c := range rpcRes.Content {
				if tc, ok := c.(*mcp.TextContent); ok {
					texts = append(texts, tc.Text)
				}
			}
		}
		texts = append(texts, logs.String())
		all := strings.Join(texts, "\n")
		for _, tok := range tokens {
			Expect(all).NotTo(ContainSubstring(tok), "a passport that the gateway sent is masked")
			Expect(all).NotTo(ContainSubstring(strings.SplitN(tok, ".", 2)[0]), "also the header of the passport")
		}
	})
})
