// SPDX-License-Identifier: Apache-2.0

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	"github.com/stateracloud/koinon/internal/testing/fakeoauth"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/test/e2e/e2eclient"
)

// fakeOAuthMCPURL is the fake MCP server that asks each user to sign in (cmd/koinon-fakemcp, /oauth-mcp). Its
// authorization server is the path /as of the same host (internal/testing/fakeoauth), on the run CA, which the
// kind values give to api.mcpSignIn.caBundle.
const fakeOAuthMCPURL = "https://fakemcp.koinon-e2e-fakes.svc:8080/oauth-mcp"

// fakeInCluster is the scheme and host that the fake names in its metadata; the driver reaches the same server at
// KOINON_E2E_FAKEMCP_URL (a port-forward on the same certificate).
const fakeInCluster = "https://fakemcp.koinon-e2e-fakes.svc:8080"

// mcpSignInE2E is the stage A e2e of MCP sign-in (ADR 0096 decision 2.4; issue #1805): the 401 discovery at add
// time, a callback with the wrong issuer that is refused, a sign-in (DCR, S256 PKCE, the code exchange in
// koinon-gateway), the token on the agent's call and on the prober's, a refresh with rotation that runs once for
// concurrent calls, the 403 insufficient_scope step-up, and a token for another resource that the server refuses.
// It leaves the agent with the servers that it had when the step began (it reads them, as an earlier step may have
// deleted a server), and deletes the server, which revokes the sign-in.
func mcpSignInE2E(ctx context.Context, c *e2eclient.Client, admin func(context.Context, string, string, ...string) (int, []byte), org, agentID string) {
	GinkgoHelper()
	fake := strings.TrimRight(os.Getenv("KOINON_E2E_FAKEMCP_URL"), "/")
	kubectl := os.Getenv("KOINON_E2E_KUBECTL")
	Expect(fake).NotTo(BeEmpty(), "KOINON_E2E_FAKEMCP_URL")
	// controlIn sets and reads the fake authorization server with the context of its caller: a cleanup passes its own,
	// as the context of the step is done when the cleanup runs.
	controlIn := func(ctx context.Context, body string) fakeoauth.Stats {
		GinkgoHelper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fake+fakeoauth.ControlPath, strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", "application/json")
		res, err := fakeMCPClient().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = res.Body.Close() }()
		var st fakeoauth.Stats
		Expect(json.NewDecoder(res.Body).Decode(&st)).To(Succeed())
		return st
	}
	control := func(body string) fakeoauth.Stats {
		GinkgoHelper()
		return controlIn(ctx, body)
	}
	control(`{"reset":true,"codeExpiresIn":3600,"refreshExpiresIn":3600,"tokenResource":"-","scope":"-"}`)

	By("a server that asks each user to sign in is added with the mark: the add-time check found the 401 and its metadata")
	code, body := admin(ctx, http.MethodPost, "/mcp-servers", fmt.Sprintf(`{"name":"files","url":%q,"caBundle":%q}`, fakeOAuthMCPURL, fakeMCPCA()))
	Expect(code).To(Equal(http.StatusCreated), string(body))
	var srv struct {
		ID string `json:"id"`
	}
	Expect(json.Unmarshal(body, &srv)).To(Succeed())
	listed, err := c.McpServers.ListServers(ctx, &mcpserverv1alpha1.ListServersRequest{OrgId: org})
	Expect(err).NotTo(HaveOccurred())
	marked := false
	for _, s := range listed.GetServers() {
		if s.GetId() == srv.ID {
			marked = s.GetSignInRequired()
		}
	}
	Expect(marked).To(BeTrue(), "the Servers page shows it as needing a sign-in")

	// signIn starts a sign-in as the person of the session, follows the authorization server as a browser would
	// (it approves at once), and calls the callback; edit may change the query that comes back. It returns the
	// result that the callback sends the browser on with.
	noRedirect := &http.Client{Transport: c.HTTP.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	signIn := func(edit func(url.Values)) string {
		GinkgoHelper()
		st, err := c.McpServers.StartSignIn(ctx, &mcpserverv1alpha1.StartSignInRequest{OrgId: org, ServerId: srv.ID})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.GetIssuer()).To(Equal(fakeInCluster+fakeoauth.IssuerPath), "the issuer of the protected resource metadata")
		authURL := strings.Replace(st.GetAuthorizationUrl(), fakeInCluster, fake, 1)
		Expect(authURL).To(HavePrefix(fake), "the authorization endpoint of the checked metadata")
		u, err := url.Parse(authURL)
		Expect(err).NotTo(HaveOccurred())
		Expect(u.Query().Get("code_challenge_method")).To(Equal("S256"))
		Expect(u.Query().Get("resource")).To(Equal(fakeOAuthMCPURL), "RFC 8707: the resource is the server URL")
		browser := fakeMCPClient()
		browser.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, authURL, nil)
		Expect(err).NotTo(HaveOccurred())
		res, err := browser.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_ = res.Body.Close()
		Expect(res.StatusCode).To(Equal(http.StatusFound))
		back, err := url.Parse(res.Header.Get("Location"))
		Expect(err).NotTo(HaveOccurred())
		q := back.Query()
		if edit != nil {
			edit(q)
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/oauth/callback?"+q.Encode(), nil)
		Expect(err).NotTo(HaveOccurred())
		res, err = noRedirect.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_ = res.Body.Close()
		to, err := url.Parse(res.Header.Get("Location"))
		Expect(err).NotTo(HaveOccurred(), "the callback sends the browser on: %d", res.StatusCode)
		return to.Query().Get("mcp_sign_in")
	}
	status := func() string {
		GinkgoHelper()
		list, err := c.McpServers.ListSignIns(ctx, &mcpserverv1alpha1.ListSignInsRequest{OrgId: org})
		Expect(err).NotTo(HaveOccurred())
		for _, s := range list.GetSignIns() {
			if s.GetServerId() == srv.ID {
				return s.GetStatus()
			}
		}
		return ""
	}

	By("a callback whose issuer is not the authorization server of the sign-in is refused (RFC 9207), and nothing is stored")
	Expect(signIn(func(q url.Values) { q.Set("iss", "https://koinon-test-not-a-real-issuer.example.test/as") })).To(Equal("issuer_mismatch"))
	Expect(status()).To(BeEmpty())

	By("an admin signs in: a client by DCR, S256 PKCE, and koinon-gateway redeems the code and stores the tokens")
	Expect(signIn(nil)).To(Equal("signed_in"))
	Expect(status()).To(Equal("active"))
	st := control(`{}`)
	Expect(st.Registrations).To(BeNumerically(">=", 1), "the client came from DCR")
	Expect(st.CodeGrants).To(Equal(1), "the code was redeemed once, with the right verifier")

	By("the prober lists the tools through the gateway with the token of the sign-in, and the server is healthy")
	Eventually(func(g Gomega) {
		code, body := admin(ctx, http.MethodGet, "/mcp-servers/"+srv.ID)
		g.Expect(code).To(Equal(http.StatusOK), string(body))
		var s struct {
			Health, HealthReason string
			ToolsSyncedAt        *time.Time
		}
		g.Expect(json.Unmarshal(body, &s)).To(Succeed())
		g.Expect(s.Health).To(Equal("healthy"), s.HealthReason)
		g.Expect(s.ToolsSyncedAt).NotTo(BeNil())
	}).WithContext(ctx).WithTimeout(racescale.D(8 * time.Minute)).WithPolling(5 * time.Second).Should(Succeed())
	setToolTierE2E(ctx, admin, srv.ID, "read_item", "auto")
	setToolTierE2E(ctx, admin, srv.ID, "write_item", "auto")
	// The step tests the sign-in, not the leak guard: the agent's guard session still holds both legs from the
	// earlier steps, and an undeclared tool is external-high, which needs an approval that a call outside a task
	// cannot get. The fake server is in the cluster, so both tools are declared internal: each call of the step then
	// passes the guard on its class, whatever the legs (internal/mcpguard, "outside a task, in the order of quickstart
	// step 6b").
	setToolSinkE2E(ctx, admin, srv.ID, "read_item", `{"sinkClass":"internal","derivation":"fixed","addressArgs":[]}`)
	setToolSinkE2E(ctx, admin, srv.ID, "write_item", `{"sinkClass":"internal","derivation":"fixed","addressArgs":[]}`)
	// The servers that the agent may use now, each with its tools as they are: the step adds its server to them, and
	// puts them back at the end.
	code, body = admin(ctx, http.MethodGet, "/agents/"+agentID+"/mcp-servers")
	Expect(code).To(Equal(http.StatusOK), string(body))
	var had struct {
		Servers []json.RawMessage `json:"servers"`
	}
	Expect(json.Unmarshal(body, &had)).To(Succeed())
	servers := func(extra ...string) string {
		parts := make([]string, 0, len(had.Servers)+len(extra))
		for _, s := range had.Servers {
			parts = append(parts, string(s))
		}
		for _, id := range extra {
			parts = append(parts, fmt.Sprintf(`{"serverId":%q}`, id))
		}
		return `{"servers":[` + strings.Join(parts, ",") + `]}`
	}
	code, body = admin(ctx, http.MethodPut, "/agents/"+agentID+"/mcp-servers", servers(srv.ID))
	Expect(code).To(Equal(http.StatusOK), string(body))
	DeferCleanup(func(ctx SpecContext) {
		// The agent goes back to the servers it had, and the delete revokes the sign-in at the authorization server.
		code, body := admin(ctx, http.MethodPut, "/agents/"+agentID+"/mcp-servers", servers())
		Expect(code).To(Equal(http.StatusOK), string(body))
		code, body = admin(ctx, http.MethodDelete, "/mcp-servers/"+srv.ID)
		Expect(code).To(BeElementOf(http.StatusOK, http.StatusNoContent), string(body))
		st := controlIn(ctx, `{}`)
		Expect(st.Revocations).To(BeNumerically(">=", 1),
			"the delete revoked the tokens at the authorization server: the delete answered %d %s; the fake authorization server: %+v",
			code, body, st)
		// A 200 carries the warning of a revocation that the provider did not confirm (ADR 0096 A4.3).
		Expect(code).To(Equal(http.StatusNoContent), "the provider confirmed the revocation: %s", body)
	})

	By("the agent's call reaches the server with the token of the sign-in")
	key := agentKey(ctx, kubectl, org, agentID)
	path := installMCPPath(ctx, kubectl)
	local := portForward(ctx, kubectl, path.service, path.port)
	client := mcp.NewClient(&mcp.Implementation{Name: "koinon-e2e-signin", Version: "0"}, nil)
	var session *mcp.ClientSession
	var read, write string
	Eventually(func(g Gomega) {
		s, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: "http://" + local + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{key: key}},
			DisableStandaloneSSE: true, MaxRetries: -1,
		}, nil)
		g.Expect(err).NotTo(HaveOccurred())
		res, err := s.ListTools(ctx, nil)
		g.Expect(err).NotTo(HaveOccurred())
		read, write = "", ""
		for _, tl := range res.Tools {
			switch {
			case strings.HasSuffix(tl.Name, "-files_read_item"):
				read = tl.Name
			case strings.HasSuffix(tl.Name, "-files_write_item"):
				write = tl.Name
			}
		}
		g.Expect(read).NotTo(BeEmpty())
		g.Expect(write).NotTo(BeEmpty())
		session = s
	}).WithContext(ctx).WithTimeout(racescale.D(3 * time.Minute)).WithPolling(5 * time.Second).Should(Succeed())
	DeferCleanup(func() { _ = session.Close() })
	callRead := func(title string) *mcp.CallToolResult {
		GinkgoHelper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: read, Arguments: map[string]any{"title": title}})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	res := callRead("signed in")
	Expect(res.IsError).To(BeFalse(), toolText(res))
	Expect(toolText(res)).To(ContainSubstring("read_item ok: signed in"))

	By("after the access tokens end, concurrent calls refresh once, and the rotated refresh token is never used again")
	control(`{"reset":true,"expireAccess":true}`)
	var wg sync.WaitGroup
	results := make([]*mcp.CallToolResult, 5)
	errs := make([]error, 5)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = session.CallTool(ctx, &mcp.CallToolParams{Name: read, Arguments: map[string]any{"title": fmt.Sprintf("call %d", i)}})
		}()
	}
	wg.Wait()
	for i := range results {
		Expect(errs[i]).NotTo(HaveOccurred())
		Expect(results[i].IsError).To(BeFalse(), toolText(results[i]))
	}
	st = control(`{}`)
	Expect(st.Refreshes).To(Equal(1), "one refresh for all copies and calls (the lease of the sign-in row)")
	Expect(st.RefusedRefreshes).To(BeZero(), "no copy used the rotated refresh token")
	Expect(status()).To(Equal("active"))

	By("a call that needs more scope gets the clean error, and the sign-in waits for a person (403 insufficient_scope)")
	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: write, Arguments: map[string]any{"title": "more scope"}})
	Expect(err).NotTo(HaveOccurred())
	Expect(res.IsError).To(BeTrue())
	Expect(toolText(res)).To(HavePrefix("authorization_required: "))
	Expect(control(`{}`).InsufficientScope).To(Equal(1))
	Expect(status()).To(Equal("needs_sign_in"))

	By("an admin signs in again with the larger scope, and the call goes through")
	control(`{"scope":"files:read files:write"}`)
	Expect(signIn(nil)).To(Equal("signed_in"))
	Expect(status()).To(Equal("active"))
	Eventually(func(g Gomega) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: write, Arguments: map[string]any{"title": "with scope"}})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsError).To(BeFalse(), toolText(res))
	}).WithContext(ctx).WithTimeout(racescale.D(time.Minute)).WithPolling(2 * time.Second).Should(Succeed())

	By("a token for another resource is refused by the server: after one refresh the agent gets the clean error")
	control(`{"reset":true,"scope":"-","tokenResource":"` + fakeInCluster + `/other-mcp","expireAccess":true}`)
	res = callRead("other resource")
	Expect(res.IsError).To(BeTrue())
	Expect(toolText(res)).To(HavePrefix("authorization_required: "))
	st = control(`{"tokenResource":"-"}`)
	Expect(st.Refreshes).To(Equal(1), "one refresh, then no third request")
	Expect(status()).To(Equal("needs_sign_in"))
	Expect(bytes.Contains([]byte(toolText(res)), []byte("koinon_test_not-a-real-"))).To(BeFalse(), "no token in the answer to the agent")
}
