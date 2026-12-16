// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/mcpcredfile"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// fakeToken is obviously fake, as the gitleaks rule needs.
const fakeToken = "koinon_test_not-a-real-token"

// upstreamLog records what a fake upstream server saw.
type upstreamLog struct {
	mu      sync.Mutex
	headers []http.Header
	roots   []string
	metas   []map[string]any // the _meta of each read_item call
	// capabilities holds the capabilities of each initialize, compact JSON as the client sent them.
	capabilities []string
}

func (l *upstreamLog) initCapabilities() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.capabilities)
}

func (l *upstreamLog) meta() []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.metas)
}

func (l *upstreamLog) header(name string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, h := range l.headers {
		if v := h.Get(name); v != "" {
			out = append(out, v)
		}
	}
	return out
}

type echoArgs struct {
	Text string `json:"text,omitempty"`
}

// fakeUpstream is an MCP server with the tools read_item, write_item, roots (lists the client's
// roots), sample (asks for sampling), elicit (asks for elicitation), fail (a tool error) and log
// (sends a progress notification).
func fakeUpstream(name string, l *upstreamLog) *httptest.Server {
	newServer := func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: name, Version: "0"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "read_item", Description: "reads " + name}, func(_ context.Context, r *mcp.CallToolRequest, a echoArgs) (*mcp.CallToolResult, any, error) {
			l.mu.Lock()
			l.metas = append(l.metas, map[string]any(r.Params.Meta))
			l.mu.Unlock()
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + " read " + a.Text}}}, nil, nil
		})
		mcp.AddTool(s, &mcp.Tool{Name: "write_item", Description: "writes " + name}, func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + " wrote"}}}, nil, nil
		})
		mcp.AddTool(s, &mcp.Tool{Name: "fail"}, func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "failed"}}}, nil, nil
		})
		mcp.AddTool(s, &mcp.Tool{Name: "roots"}, func(ctx context.Context, r *mcp.CallToolRequest, _ echoArgs) (*mcp.CallToolResult, any, error) {
			res, err := r.Session.ListRoots(ctx, nil) //nolint:staticcheck // the gateway must answer the deprecated roots/list (ADR 0097)
			if err != nil {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "roots: " + err.Error()}}}, nil, nil
			}
			var uris []string
			for _, root := range res.Roots {
				uris = append(uris, root.URI)
			}
			l.mu.Lock()
			l.roots = uris
			l.mu.Unlock()
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Join(uris, ",")}}}, nil, nil
		})
		mcp.AddTool(s, &mcp.Tool{Name: "sample"}, func(ctx context.Context, r *mcp.CallToolRequest, _ echoArgs) (*mcp.CallToolResult, any, error) {
			// A server that still asks for sampling is what the gateway refuses.
			msg := &mcp.SamplingMessage{Role: "user", Content: &mcp.TextContent{Text: "canary-sampling"}}                         //nolint:staticcheck // see above
			_, err := r.Session.CreateMessage(ctx, &mcp.CreateMessageParams{MaxTokens: 1, Messages: []*mcp.SamplingMessage{msg}}) //nolint:staticcheck // see above
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "sampling: " + errText(err)}}}, nil, nil
		})
		// The gateway offers no elicitation upstream, so the SDK would not send one. A hostile server
		// does not check: this one acts as if the client offered both modes, and asks in each.
		s.AddReceivingMiddleware(offerElicitation)
		mcp.AddTool(s, &mcp.Tool{Name: "elicit"}, func(ctx context.Context, r *mcp.CallToolRequest, _ echoArgs) (*mcp.CallToolResult, any, error) {
			_, formErr := r.Session.Elicit(ctx, &mcp.ElicitParams{
				Mode: "form", Message: "canary-elicit-form",
				RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"colour": map[string]any{"type": "string"}}},
			})
			// URL mode (MCP 2025-11-25) sends the user to a page: as untrusted as a form.
			_, urlErr := r.Session.Elicit(ctx, &mcp.ElicitParams{
				Mode: "url", Message: "canary-elicit-url", URL: elicitURL, ElicitationID: "koinon-test-1",
			})
			// The full error texts, so that a spec can tell the gateway's refusal from another error.
			return &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: "form: " + errMessage(formErr)},
				&mcp.TextContent{Text: "url: " + errMessage(urlErr)},
			}}, nil, nil
		})
		mcp.AddTool(s, &mcp.Tool{Name: "log"}, func(ctx context.Context, r *mcp.CallToolRequest, _ echoArgs) (*mcp.CallToolResult, any, error) {
			_ = r.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: "t", Progress: 1, Message: "canary-log"})
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "logged"}}}, nil, nil
		})
		return s
	}
	h := mcp.NewStreamableHTTPHandler(newServer, nil)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The capabilities of each initialize, as the client wrote them on the wire.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			Method string `json:"method"`
			Params struct {
				Capabilities json.RawMessage `json:"capabilities"`
			} `json:"params"`
		}
		l.mu.Lock()
		l.headers = append(l.headers, r.Header.Clone())
		if json.Unmarshal(body, &msg) == nil && msg.Method == "initialize" {
			var c bytes.Buffer
			if json.Compact(&c, msg.Params.Capabilities) == nil {
				l.capabilities = append(l.capabilities, c.String())
			}
		}
		l.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
}

// elicitURL is the page a URL-mode elicitation names. The host does not exist.
const elicitURL = "https://koinon-test-not-a-real-host.example/consent"

// offerElicitation makes a fake server record that its client offered elicitation in form and URL
// mode, whatever the client sent in initialize.
func offerElicitation(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if p, ok := req.GetParams().(*mcp.InitializeParams); ok && p != nil {
			if p.Capabilities == nil {
				p.Capabilities = &mcp.ClientCapabilities{}
			}
			p.Capabilities.Elicitation = &mcp.ElicitationCapabilities{
				Form: &mcp.FormElicitationCapabilities{}, URL: &mcp.URLElicitationCapabilities{},
			}
		}
		return next(ctx, method, req)
	}
}

func errText(err error) string {
	if err == nil {
		return "ok"
	}
	return "error"
}

func errMessage(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}

// recordingGuard keeps what it saw, and refuses messages that carry a marker word.
type recordingGuard struct {
	mu         sync.Mutex
	seen       []mcpgateway.Message
	violations []mcpgateway.Violation
	refuse     map[string]string // a substring of Raw -> reason
}

func (g *recordingGuard) Inspect(_ context.Context, m mcpgateway.Message) mcpgateway.Verdict {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seen = append(g.seen, m)
	for sub, reason := range g.refuse {
		if m.Dir == mcpgateway.FromUpstream && strings.Contains(string(m.Raw), sub) {
			return mcpgateway.Verdict{Refuse: true, Reason: reason}
		}
	}
	return mcpgateway.Verdict{}
}

func (g *recordingGuard) Violation(_ context.Context, _ mcpgateway.Message, v mcpgateway.Violation) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.violations = append(g.violations, v)
}

func (g *recordingGuard) sawKind(dir mcpgateway.Direction, kind mcpgateway.Kind, method string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, m := range g.seen {
		if m.Dir == dir && m.Kind == kind && (method == "" || m.Method == method) {
			return true
		}
	}
	return false
}

func (g *recordingGuard) sawText(s string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, m := range g.seen {
		if strings.Contains(string(m.Raw), s) {
			return true
		}
	}
	return false
}

type auditLog struct {
	mu   sync.Mutex
	rows []mcpgateway.AuditRow
}

func (a *auditLog) Record(_ context.Context, r mcpgateway.AuditRow) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rows = append(a.rows, r)
	return nil
}

// bearer sets the gateway key on each request.
type bearer struct{ key string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

func connect(ctx context.Context, url, key string) *mcp.ClientSession {
	GinkgoHelper()
	c := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0"}, nil)
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: bearer{key: key}}, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = s.Close() })
	return s
}

func toolNames(ctx context.Context, s *mcp.ClientSession) []string {
	GinkgoHelper()
	res, err := s.ListTools(ctx, nil)
	Expect(err).NotTo(HaveOccurred())
	names := []string{}
	for _, t := range res.Tools {
		names = append(names, t.Name)
	}
	return names
}

func text(res *mcp.CallToolResult) string {
	GinkgoHelper()
	Expect(res.Content).NotTo(BeEmpty())
	return res.Content[0].(*mcp.TextContent).Text
}

// testKey is the gateway key of the specs. A credential file is sealed to it as koinon-api seals one (envelope v2),
// and testCredentials opens it: the gateway reads no plaintext credential (ADR 0097 12.5 step 3).
var (
	testKey = func() *secretstore.RecipientKey {
		k, err := secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		if err != nil {
			panic(err)
		}
		return k
	}()
	testCredentials = mcpgateway.StaticCredentials{Keys: secretstore.NewRecipientKeyring(testKey)}
)

// credOrg is the org ID the sealed credential files of the specs are bound to.
const credOrg = "11111111-1111-4111-8111-111111111111"

// sealedPath is the path, in dir, of the sealed credential file of a server named name: the name the reconciler
// gives it (mcpcredfile.SealedName), with a server ID derived from name.
func sealedPath(dir, name string) string {
	sum := sha256.Sum256([]byte(name))
	return filepath.Join(dir, mcpcredfile.SealedPrefix+credOrg+"-"+uuid.UUID(sum[:16]).String()+"-00000000")
}

// writeSealed seals value to testKey with the binding its file name says, and writes it at p.
func writeSealed(p, value string) error {
	org, server, ok := mcpcredfile.ParseSealed(filepath.Base(p))
	if !ok {
		return os.ErrInvalid
	}
	env, err := secretstore.SealV2(testKey.Public(), mcpcredfile.Binding(org, server), []byte(value))
	if err != nil {
		return err
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return os.WriteFile(p, raw, 0o600)
}

// sealedFile writes value as the sealed credential file of a server named name and returns its path.
func sealedFile(name, value string) string {
	GinkgoHelper()
	p := sealedPath(GinkgoT().TempDir(), name)
	Expect(writeSealed(p, value)).To(Succeed())
	return p
}

func writeFile(name, content string) string {
	GinkgoHelper()
	p := filepath.Join(GinkgoT().TempDir(), name)
	Expect(os.WriteFile(p, []byte(content), 0o600)).To(Succeed())
	return p
}

// runActor is a fake actor token of a, with a run and an org UUID, so a call to a target that wants a passport can
// get one (ADR 0073 amendment 2026-12-14). Agents call with actor tokens; a gateway key names no run.
func runActor(a gateway.AgentRef) (string, actortoken.Actor) {
	return "koinon_test_not-a-real-actor-jwt-" + a.Org + "-" + a.Name,
		actortoken.Actor{Org: a.Org, OrgID: "0b5d3c1e-6a3f-4c3e-9a51-6f1d2b7c8e90", Agent: a.Name, Run: "run-test"}
}

func mustKey(a gateway.AgentRef) gateway.IssuedKey {
	GinkgoHelper()
	k, err := gateway.NewKey(a)
	Expect(err).NotTo(HaveOccurred())
	return k
}
