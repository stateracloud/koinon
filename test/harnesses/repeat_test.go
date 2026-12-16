// SPDX-License-Identifier: Apache-2.0

package harnesses_test

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/acp"
	kgateway "github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/gatewaytest"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// repeatActorJWT is the bearer of the spec's harness: a fake actor JWT that oneActor accepts.
const repeatActorJWT = "koinon_test_not-a-real-actor-jwt"

// repeatArgs are the arguments of the spec's write tool.
type repeatArgs struct {
	Text string `json:"text"`
}

// oneActor accepts repeatActorJWT as its actor.
type oneActor actortoken.Actor

func (a oneActor) Identify(token string) (actortoken.Actor, error) {
	if token != repeatActorJWT {
		return actortoken.Actor{}, actortoken.ErrSignature
	}
	return actortoken.Actor(a), nil
}

// The write records of a run's MCP calls (ADR 0029, ADR 0119, issue #1899) send an identical write of one attempt
// again: in one attempt only the agent repeats a call. This spec checks that koinon-opencode does not send a call
// by itself when the model stream that carried the call fails after it: OpenCode gives the call an error result and
// asks the model to go on, so a new call is the model's own. It also checks that the MCP URL keeps the attempt mark
// that koinon-agentd puts there. It runs the koinon-opencode image against the gateway in this process, with
// the fake model.
var _ = Describe("koinon-opencode and a model stream that fails after an MCP write (#1899)", func() {
	const (
		repeatTarget = "tracker"
		repeatTool   = "post_comment"
		repeatPrompt = "KOINON-REPEAT please post the comment"
		repeatRun    = "0195f3b4-0000-7000-8000-000000001899"
	)
	agent := kgateway.AgentRef{Org: "acme", Name: "repeat"}

	It("runs no call of a stream that failed after it, and sends the model's next call once, with the attempt mark", func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		ensureImage(opencode)

		// The target counts the calls of its write tool.
		var calls atomic.Int32
		target := mcp.NewServer(&mcp.Implementation{Name: repeatTarget, Version: "0"}, nil)
		mcp.AddTool(target, &mcp.Tool{Name: repeatTool, Description: "posts a comment"},
			func(context.Context, *mcp.CallToolRequest, repeatArgs) (*mcp.CallToolResult, any, error) {
				n := calls.Add(1)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("posted #%d", n)}}}, nil, nil
			})
		up := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return target }, nil))
		DeferCleanup(func() { up.CloseClientConnections(); up.Close() })
		ready := readyServer()
		DeferCleanup(func() { ready.CloseClientConnections(); ready.Close() })

		// The harness's bearer is the actor of one run, in its first attempt, as a Substrate sandbox has it.
		state := kgateway.State{MCP: []kgateway.MCPTarget{
			{Name: repeatTarget, Org: agent.Org, URL: up.URL},
			{Name: kgateway.ReadyTarget, URL: ready.URL + "/mcp"},
		}}
		state.GrantTools(agent, kgateway.ToolGrant{Target: repeatTarget, Tools: []string{repeatTool}})
		records := mcpgateway.NewMemoryRecords()
		records.SetAttempt(agent.Org, repeatRun, 1)
		guard := gatewaytest.NewFakeGuard()
		DeferCleanup(guard.Stop)
		var logs lockedBuffer
		gw := mcpgateway.New(mcpgateway.Options{
			Guard: guard.Ref().Local, Records: records, Actors: oneActor{Org: agent.Org, Agent: agent.Name, Run: repeatRun},
			Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
		_, err := gw.ApplyMCP(ctx, state.MCPConfig())
		Expect(err).NotTo(HaveOccurred())
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		var lc net.ListenConfig
		l, err := lc.Listen(ctx, "tcp", "0.0.0.0:0")
		Expect(err).NotTo(HaveOccurred())
		front := &httptest.Server{Listener: l, Config: &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}}
		front.Start()
		DeferCleanup(func() { gw.Drain(); front.CloseClientConnections(); front.Close() })
		DeferCleanup(func() {
			if CurrentSpecReport().Failed() {
				AddReportEntry("koinon gateway logs", logs.String())
			}
		})
		mcpURL := fmt.Sprintf("http://host.docker.internal:%d/mcp?%s=1", l.Addr().(*net.TCPAddr).Port, kgateway.MCPAttemptParam)

		// The first stream that carries the call fails after the call; every later request is answered in full.
		model := newGateway(fakemodel.Script{Model: contractModel, Faults: fakemodel.Faults{BreakAfterToolCalls: 1}, Turns: []fakemodel.Turn{
			{When: fakemodel.When{ToolResult: fakemodel.AnyTool}, Text: "the comment is posted"},
			// The model makes the call again after OpenCode tells it that its last answer was cut.
			{When: fakemodel.When{UserContains: "interrupted", SystemContains: instructionsMarker}, ToolCalls: []fakemodel.ToolCall{
				{Name: "koinon_" + repeatTarget + "_" + repeatTool, Arguments: map[string]any{"text": "once"}},
			}},
			// Only the agent's request: OpenCode's title request quotes the prompt too.
			{When: fakemodel.When{UserContains: "KOINON-REPEAT", SystemContains: instructionsMarker}, ToolCalls: []fakemodel.ToolCall{
				{Name: "koinon_" + repeatTarget + "_" + repeatTool, Arguments: map[string]any{"text": "once"}},
			}},
			{Text: helloReply},
		}})
		sb := newSandbox(opencode.image(), "OPENAI_API_KEY="+repeatActorJWT)
		bg, cancel := context.WithCancel(context.Background())
		var h *harness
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
		h = sb.harness(bg, workdir, opencode.command(model.url("/v1"), contractModel, mcpURL))

		_, err = h.conn.Initialize(ctx)
		Expect(err).NotTo(HaveOccurred())
		session, err := h.conn.NewSession(ctx, workdir)
		Expect(err).NotTo(HaveOccurred())
		Eventually(h.client.availableCommands).WithTimeout(racescale.D(30*time.Second)).
			Should(ContainElement("koinon:"+kgateway.ReadyPromptExposed), "the harness never announced the gateway's readiness prompt")
		time.Sleep(readySettle)
		Expect(h.conn.SetModel(ctx, session, opencode.selectModel(contractModel))).To(Succeed())

		stop, err := h.conn.Prompt(ctx, session, repeatPrompt)
		Expect(err).NotTo(HaveOccurred())
		Expect(stop).To(Equal(acp.StopEndTurn))
		var agentRequests []string
		for _, r := range model.model.Requests() {
			if strings.Contains(string(r.Body), instructionsMarker) {
				agentRequests = append(agentRequests, string(r.Body))
			}
		}
		Expect(agentRequests).To(HaveLen(3), "the broken stream, the request after it, and the request with the result")
		Expect(agentRequests[1]).To(And(ContainSubstring("interrupted"), ContainSubstring("provider.internal")),
			"OpenCode gave the call of the broken stream an error result and asked the model to go on")
		Expect(calls.Load()).To(BeEquivalentTo(1),
			"OpenCode ran no call of the broken stream, and the model's next call reached the target once, with the attempt mark")
		Consistently(calls.Load).WithTimeout(racescale.D(2 * time.Second)).Should(BeEquivalentTo(1))
	}, SpecTimeout(4*time.Minute))
})
