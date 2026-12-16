// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// beginCounter is the write records of a gateway that count each record that a call starts.
type beginCounter struct {
	*mcpgateway.MemoryRecords
	begun atomic.Int32
}

func (b *beginCounter) Begin(ctx context.Context, key mcpgateway.RecordKey) (mcpgateway.RecordState, mcpgateway.Record, time.Time, error) {
	b.begun.Add(1)
	return b.MemoryRecords.Begin(ctx, key)
}

// A call that gets no passport is refused before the gateway keeps a record of the write: it sent nothing, so a later
// try of the run is a new call (ADR 0073 amendment 2026-12-14, D1; ADR 0029, issue #1899).
var _ = Describe("the agent passport and the write records of a run", func() {
	const orgID = "0b5d3c1e-6a3f-4c3e-9a51-6f1d2b7c8e90"
	agent := gateway.AgentRef{Org: "acme", Name: "7e2b9f4a-1c3d-4e5f-8a6b-9c0d1e2f3a4b"}
	actor := actortoken.Actor{Org: "acme", OrgID: orgID, Agent: agent.Name, Run: "run-1"}

	DescribeTable("a refused mint leaves no write record",
		func(ctx SpecContext, passports *fakePassports, wantRecord bool) {
			wiki := &passportUpstream{}
			up := wiki.start("wiki")
			records := &beginCounter{MemoryRecords: mcpgateway.NewMemoryRecords()}
			records.SetAttempt(agent.Org, actor.Run, 1)
			gw := mcpgateway.New(mcpgateway.Options{
				Audit: &auditLog{}, Guard: &recordingGuard{}, Actors: fakeActors{actorJWT: actor},
				Passports: passports, Records: records,
			})
			DeferCleanup(gw.Drain)
			_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{MCPState: gateway.MCPState{
				MCP:   []gateway.MCPTarget{{Name: "wiki", Org: "acme", URL: up.URL + "/mcp", Passport: true}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "wiki", All: true}}},
			}})
			Expect(err).NotTo(HaveOccurred())
			mux := http.NewServeMux()
			mux.Handle("/mcp", gw.Handler())
			front := httptest.NewServer(mux)
			DeferCleanup(func() { front.CloseClientConnections(); front.Close() })

			c := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0"}, nil)
			s, err := c.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:   front.URL + "/mcp?" + gateway.MCPAttemptParam + "=1",
				HTTPClient: &http.Client{Transport: bearer{key: actorJWT}}, DisableStandaloneSSE: true, MaxRetries: -1,
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = s.Close() })
			res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "wiki_read_item", Arguments: map[string]any{"text": "x"}})
			Expect(err).NotTo(HaveOccurred())

			calls := 0
			for _, r := range wiki.requests() {
				if r.method == "tools/call" {
					calls++
				}
			}
			if wantRecord {
				Expect(res.IsError).To(BeFalse())
				Expect(records.begun.Load()).To(BeEquivalentTo(1), "a call with a passport starts its record")
				Expect(calls).To(Equal(1))
				return
			}
			Expect(res.IsError).To(BeTrue())
			Expect(records.begun.Load()).To(BeZero(), "no record of a call that got no passport")
			Expect(calls).To(BeZero(), "nothing went upstream")
		},
		Entry("a passport for the call", &fakePassports{}, true),
		Entry("the first mint of the call is refused",
			&fakePassports{refuseCall: &mcpgateway.PassportError{Reason: "run_ended"}}, false),
		Entry("the second mint of the call, after the call check, is refused",
			&fakePassports{refuseCall: &mcpgateway.PassportError{Reason: "run_ended"}, callsBefore: 1}, false),
		Entry("koinon-api does not answer the second mint",
			&fakePassports{refuseCall: errors.New("koinon-api did not answer"), callsBefore: 1}, false),
	)
})
