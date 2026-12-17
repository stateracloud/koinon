// SPDX-License-Identifier: Apache-2.0

package githubtools_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/askuser"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/githubtools"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

type bearer struct{ key string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

// replicas is two koinon-api replicas of one MCP server behind one Service address. pick chooses the
// replica of each request; served counts the requests of each.
type replicas struct {
	pick   func() int
	served [2]atomic.Int32
}

// alternate sends each request to the other replica.
func (r *replicas) alternate() {
	var n atomic.Int32
	r.pick = func() int { return int(n.Add(1)) % 2 }
}

// session serves handlers behind one address, puts a gateway in front with target on that address
// (a platform target, so the gateway sends the agent header), and returns the agent's session with
// the gateway. The gateway keeps one upstream session per target and agent.
func (r *replicas) session(ctx context.Context, f fixture, target string, handlers [2]http.Handler) *mcp.ClientSession {
	GinkgoHelper()
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		i := r.pick()
		r.served[i].Add(1)
		handlers[i].ServeHTTP(w, req)
	}))
	DeferCleanup(func() { svc.CloseClientConnections(); svc.Close() })
	agent := gateway.AgentRef{Org: f.org.Slug, Name: f.agent.ID.String()}
	// The agent calls with an actor token that names a run, so Koinon's own server gets a passport (ADR 0073
	// amendment 2026-12-14). These specs run the server's handler with no passport check of its own.
	actor := actortoken.Actor{Org: agent.Org, OrgID: f.org.ID.String(), Agent: agent.Name, Run: "run-test"}
	gw := mcpgateway.New(mcpgateway.Options{Actors: oneActor{actor: actor}, Passports: staticPassports{}})
	DeferCleanup(gw.Drain)
	mux := http.NewServeMux()
	mux.Handle("/mcp", gw.Handler())
	front := httptest.NewServer(mux)
	DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
	key, err := gateway.NewKey(agent)
	Expect(err).NotTo(HaveOccurred())
	_, err = gw.ApplyMCP(ctx, gateway.MCPConfig{Keys: []gateway.Key{key.Key}, MCPState: gateway.MCPState{
		MCP:   []gateway.MCPTarget{{Name: target, URL: svc.URL + "/mcp"}},
		Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: target, All: true}}},
	}})
	Expect(err).NotTo(HaveOccurred())
	c := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "0"}, nil)
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: front.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{key: fakeActorToken}},
		DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = s.Close() })
	return s
}

// callOK calls name through the gateway, expects no error, and decodes the structured result into out.
func callOK(ctx context.Context, s *mcp.ClientSession, name string, args, out any) string {
	GinkgoHelper()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	Expect(err).NotTo(HaveOccurred())
	var text []string
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			text = append(text, t.Text)
		}
	}
	Expect(res.IsError).To(BeFalse(), strings.Join(text, "\n"))
	b, err := json.Marshal(res.StructuredContent)
	Expect(err).NotTo(HaveOccurred())
	Expect(json.Unmarshal(b, out)).To(Succeed())
	return strings.Join(text, "\n")
}

// Two koinon-api replicas serve Koinon's own MCP servers behind one Service address (#1951).
var _ = Describe("Koinon's own MCP servers on two replicas behind the gateway", func() {
	var r *replicas

	BeforeEach(func() {
		needDB()
		r = &replicas{}
	})

	Describe("the GitHub tools", func() {
		var tools [2]*githubtools.Server

		BeforeEach(func() {
			for i := range tools {
				s, err := githubtools.New(pool, githubtools.Options{})
				Expect(err).NotTo(HaveOccurred())
				tools[i] = s
			}
		})

		call := func(ctx context.Context, s *mcp.ClientSession, tool string, args any) githubtools.Result {
			GinkgoHelper()
			var out githubtools.Result
			callOK(ctx, s, gateway.ReadyTarget+"_"+tool, args, &out)
			return out
		}

		// Two calls of one agent session: a comment to approve, then its status.
		twoCalls := func(ctx context.Context, s *mcp.ClientSession, between func()) {
			GinkgoHelper()
			c := call(ctx, s, githubtools.ToolCommentOnIssue, map[string]any{"issue_number": 3, "body": "Done."})
			Expect(c.Status).To(Equal("pending"))
			between()
			st := call(ctx, s, githubtools.ToolGetApprovalStatus, map[string]any{"id": c.ID})
			Expect(st.ID).To(Equal(c.ID))
			Expect(st.Status).To(Equal("pending"))
		}

		It("serves each request on either replica: requests alternate, and a session's second call passes", func(ctx SpecContext) {
			r.alternate()
			f := newFixture(ctx, standardGrant)
			s := r.session(ctx, f, gateway.ReadyTarget, [2]http.Handler{tools[0].Handler(), tools[1].Handler()})
			twoCalls(ctx, s, func() {})
			Expect(r.served[0].Load()).To(BeNumerically(">", 1))
			Expect(r.served[1].Load()).To(BeNumerically(">", 1))
		})

		It("opens a new session and sends the call once more when a stateful replica does not know the session", func(ctx SpecContext) {
			// A stateful server needs one replica for the whole session: the session moves to the other
			// replica between the two calls, as when the Service sends a new connection there.
			var moved atomic.Bool
			r.pick = func() int {
				if moved.Load() {
					return 1
				}
				return 0
			}
			f := newFixture(ctx, standardGrant)
			s := r.session(ctx, f, gateway.ReadyTarget, [2]http.Handler{tools[0].StatefulHandler(), tools[1].StatefulHandler()})
			twoCalls(ctx, s, func() { moved.Store(true) })
			Expect(r.served[1].Load()).To(BeNumerically(">=", 3)) // the 404, a new session, the call again
		})
	})

	Describe("ask_user", func() {
		It("serves each request on either replica: requests alternate, and a session's second call passes", func(ctx SpecContext) {
			r.alternate()
			f := newFixture(ctx, standardGrant)
			s := r.session(ctx, f, askuser.Target, [2]http.Handler{askuser.New(pool, askuser.Options{}).Handler(), askuser.New(pool, askuser.Options{}).Handler()})
			name := askuser.Target + "_" + askuser.ToolAskUser
			args := map[string]any{"question": "Post the fix?", "choices": []string{"post", "do not post"}, "default": "do not post"}
			var first, second askuser.Result
			text := callOK(ctx, s, name, args, &first)
			Expect(text).To(HavePrefix("question recorded: id=" + first.ID))
			callOK(ctx, s, name, args, &second)
			Expect(second.ID).NotTo(BeEmpty())
			Expect(r.served[0].Load()).To(BeNumerically(">", 1))
			Expect(r.served[1].Load()).To(BeNumerically(">", 1))
		})
	})
})

// fakeActorToken is the agent's actor token: not a gateway key, so the gateway checks it as an actor JWT.
const fakeActorToken = "koinon_test_not-a-real-actor-jwt"

type oneActor struct{ actor actortoken.Actor }

func (a oneActor) Identify(token string) (actortoken.Actor, error) {
	if token != fakeActorToken {
		return actortoken.Actor{}, actortoken.ErrSignature
	}
	return a.actor, nil
}

// staticPassports stands in for the passport cache of koinon-gateway.
type staticPassports struct{}

func (staticPassports) Passport(context.Context, mcpgateway.PassportRequest) (mcpgateway.Passport, error) {
	return mcpgateway.Passport{Token: "koinon_test_not-a-real-passport", ID: "jti-test"}, nil
}
