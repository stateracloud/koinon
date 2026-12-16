// SPDX-License-Identifier: Apache-2.0

package harnesses_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/acp"
	kgateway "github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/gatewaytest"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// The progressive tool surface end to end (ADR 0132, amendment of 2026-12-14 for #1918; #1921): an agent whose
// surface is progressive sees only search_tools and call_tool. These specs run the koinon-opencode image against
// Koinon's MCP gateway in this process, with the fake model: the model searches, finds the tool by its real name
// and calls it through call_tool. The transcript has both steps, and the audit has one row for each: the search,
// and the call with the real target and tool.
const (
	progressiveTarget = "tracker"
	progressiveTool   = "read_ticket"
	progressivePrompt = "KOINON-PROGRESSIVE: read ticket 7 of the tracker, please."
	progressiveQuery  = "read a ticket of the tracker"
	progressiveResult = "KOINON-TICKET-MARKER: ticket 7 is open."
	progressiveReply  = "Ticket 7 is open."
)

// auditRows records the audit rows of the gateway.
type auditRows struct {
	mu   sync.Mutex
	rows []mcpgateway.AuditRow
}

func (a *auditRows) Record(_ context.Context, row mcpgateway.AuditRow) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rows = append(a.rows, row)
	return nil
}

func (a *auditRows) all() []mcpgateway.AuditRow {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]mcpgateway.AuditRow(nil), a.rows...)
}

// trackerServer is an org's MCP server with one tool, read_ticket, and one other tool the search must rank lower.
func trackerServer(calls *[]string, mu *sync.Mutex) *httptest.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "tracker", Version: "0"}, nil)
	type ticketArgs struct {
		ID string `json:"id" jsonschema:"the ticket number"`
	}
	mcp.AddTool(s, &mcp.Tool{Name: progressiveTool, Description: "Reads one ticket of the tracker by its number."},
		func(_ context.Context, _ *mcp.CallToolRequest, a ticketArgs) (*mcp.CallToolResult, any, error) {
			mu.Lock()
			*calls = append(*calls, progressiveTool+" "+a.ID)
			mu.Unlock()
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: progressiveResult}}}, nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "post_comment", Description: "Posts a comment on a pull request."},
		func(context.Context, *mcp.CallToolRequest, ticketArgs) (*mcp.CallToolResult, any, error) {
			mu.Lock()
			*calls = append(*calls, "post_comment")
			mu.Unlock()
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "posted"}}}, nil, nil
		})
	return httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil))
}

var _ = Describe("koinon-opencode with a progressive tool surface behind Koinon's gateway (#1921)", Ordered, func() {
	var (
		audit   *auditRows
		gw      *gateway
		kgw     *koinonGateway
		h       *harness
		session acp.SessionID
		calls   []string
		callsMu sync.Mutex
	)
	agent := kgateway.AgentRef{Org: "acme", Name: "progressive"}
	realName := progressiveTarget + "_" + progressiveTool

	BeforeAll(func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		ensureImage(opencode)
		tracker := trackerServer(&calls, &callsMu)
		DeferCleanup(func() { tracker.CloseClientConnections(); tracker.Close() })
		guard := gatewaytest.NewFakeGuard()
		DeferCleanup(guard.Stop)

		k, err := kgateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		ready := readyServer()
		DeferCleanup(func() { ready.CloseClientConnections(); ready.Close() })
		state := kgateway.State{MCP: []kgateway.MCPTarget{
			{Name: progressiveTarget, Org: agent.Org, URL: tracker.URL + "/mcp"},
			{Name: kgateway.ReadyTarget, URL: ready.URL + "/mcp"},
		}}
		state.AddKey(k.Key)
		state.GrantTools(agent, kgateway.ToolGrant{Target: progressiveTarget, All: true})
		state.Progressive = map[kgateway.AgentRef]bool{agent: true}
		audit = &auditRows{}
		kgw = runAuditedGateway(ctx, state, guard.Ref().Local, audit)

		gw = newGateway(fakemodel.Script{Model: contractModel, Turns: []fakemodel.Turn{
			// 3. The tool's result: the answer.
			{When: fakemodel.When{ToolResult: fakemodel.AnyTool, ToolResultContains: "KOINON-TICKET-MARKER"}, Text: progressiveReply},
			// 2. The search found the tool by its real name: call it through call_tool.
			{
				When: fakemodel.When{ToolResult: mcpgateway.SearchToolsName, ToolResultContains: `"name":"` + realName + `"`},
				ToolCalls: []fakemodel.ToolCall{{Name: mcpgateway.CallToolName, Arguments: map[string]any{
					"name": realName, "arguments": map[string]any{"id": "7"},
				}}},
			},
			// 1. The prompt: search for a tool.
			{
				When:      fakemodel.When{UserContains: "KOINON-PROGRESSIVE"},
				ToolCalls: []fakemodel.ToolCall{{Name: mcpgateway.SearchToolsName, Arguments: map[string]any{"query": progressiveQuery}}},
			},
			{Text: helloReply},
		}})
		// The model is the in-process fake; only MCP goes through Koinon's gateway, with the agent's key.
		sb := newSandbox(opencode.image(), "OPENAI_API_KEY="+k.Material)
		bg, cancel := context.WithCancel(context.Background())
		DeferCleanup(func() {
			if h != nil {
				h.close()
			}
			cancel()
			sb.remove(context.Background())
		})
		sb.start(bg)
		sb.run(bg, "mkdir", "-p", workdir)
		sb.write(bg, instructionsPath, "# Koinon\n\n"+instructionsMarker+": you are a contract test agent.\n")
		h = sb.harness(bg, workdir, opencode.command(gw.url("/v1"), contractModel, kgw.sandboxURL()))

		_, err = h.conn.Initialize(ctx)
		Expect(err).NotTo(HaveOccurred())
		session, err = h.conn.NewSession(ctx, workdir)
		Expect(err).NotTo(HaveOccurred())
		Eventually(h.client.availableCommands).WithTimeout(racescale.D(30*time.Second)).
			Should(ContainElement("koinon:"+kgateway.ReadyPromptExposed), "the harness never announced the gateway's readiness prompt")
	}, NodeTimeout(5*time.Minute))

	AfterEach(func() {
		if CurrentSpecReport().Failed() && kgw != nil {
			AddReportEntry("koinon gateway logs", kgw.logs.String())
		}
	})

	It("searches for the tool, then calls it by its real name through call_tool", func(ctx SpecContext) {
		time.Sleep(readySettle)
		Expect(h.conn.SetModel(ctx, session, opencode.selectModel(contractModel))).To(Succeed())
		h.client.take()

		stop, err := h.conn.Prompt(ctx, session, progressivePrompt)
		Expect(err).NotTo(HaveOccurred())
		Expect(stop).To(Equal(acp.StopEndTurn))

		By("the model was offered only search_tools and call_tool of Koinon's server")
		offered := offeredTools(gw.modelBodies())
		AddReportEntry("tools offered to the model", offered)
		Expect(offered).To(ContainElements("koinon_"+mcpgateway.SearchToolsName, "koinon_"+mcpgateway.CallToolName))
		Expect(offered).NotTo(ContainElement(HaveSuffix(progressiveTool)), "no tool of the target in the list")

		By("the transcript has the search, then the call")
		updates, _ := h.client.take()
		var titles []string
		for _, u := range updates {
			if u.Kind == "tool_call" {
				titles = append(titles, u.ToolTitle)
			}
		}
		AddReportEntry("tool calls in the transcript", titles)
		Expect(titles).To(HaveLen(2))
		Expect(titles[0]).To(ContainSubstring(mcpgateway.SearchToolsName))
		Expect(titles[1]).To(ContainSubstring(mcpgateway.CallToolName))
		Expect(agentText(updates)).To(ContainSubstring(progressiveReply))

		By("the target ran the call once")
		callsMu.Lock()
		Expect(calls).To(Equal([]string{progressiveTool + " 7"}))
		callsMu.Unlock()

		By("the audit has the search, then the call with the real target and tool")
		rows := audit.all()
		AddReportEntry("audit rows", fmt.Sprintf("%+v", rows))
		var tools []mcpgateway.AuditRow
		for _, r := range rows {
			if r.Target != kgateway.ReadyTarget {
				tools = append(tools, r)
			}
		}
		Expect(tools).To(HaveLen(2))
		Expect(tools[0].Tool).To(Equal(mcpgateway.SearchToolsName))
		Expect(tools[0].Target).To(BeEmpty())
		Expect(tools[0].Outcome).To(Equal(mcpgateway.OutcomeOK))
		Expect(tools[0].Matches).NotTo(BeNil())
		Expect(*tools[0].Matches).To(BeNumerically(">=", 1))
		Expect(tools[1].Target).To(Equal(progressiveTarget))
		Expect(tools[1].Tool).To(Equal(progressiveTool))
		Expect(tools[1].Outcome).To(Equal(mcpgateway.OutcomeOK))
	}, SpecTimeout(3*time.Minute))
})

// offeredTools are the names of the tools in the model requests (chat completions form), each once.
func offeredTools(bodies []string) []string {
	var out []string
	for _, b := range bodies {
		var req struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if json.Unmarshal([]byte(b), &req) != nil {
			continue
		}
		for _, t := range req.Tools {
			if !slices.Contains(out, t.Function.Name) {
				out = append(out, t.Function.Name)
			}
		}
	}
	return out
}

// agentText is the text of the agent's message chunks in updates.
func agentText(updates []acp.Update) string {
	var b strings.Builder
	for _, u := range updates {
		if u.Kind == "agent_message_chunk" {
			b.WriteString(u.Text)
		}
	}
	return b.String()
}

// runAuditedGateway is runKoinonGateway with an audit of the gateway's rows.
func runAuditedGateway(ctx context.Context, s kgateway.State, guard mcpgateway.Guard, audit mcpgateway.Audit) *koinonGateway {
	GinkgoHelper()
	k := &koinonGateway{}
	gw := mcpgateway.New(mcpgateway.Options{
		Guard:  guard,
		Audit:  audit,
		Logger: slog.New(slog.NewTextHandler(&k.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	_, err := gw.ApplyMCP(ctx, s.MCPConfig())
	Expect(err).NotTo(HaveOccurred())
	mux := http.NewServeMux()
	mux.Handle("/mcp", gw.Handler())
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", "0.0.0.0:0")
	Expect(err).NotTo(HaveOccurred())
	k.srv = &httptest.Server{Listener: l, Config: &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}}
	k.srv.Start()
	DeferCleanup(func() {
		gw.Drain()
		k.srv.CloseClientConnections()
		k.srv.Close()
	})
	return k
}
