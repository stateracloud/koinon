// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// signInAS is a fake authorization server for the refresh of a sign-in. It rotates the refresh token on each refresh
// (OAuth 2.1 section 4.3.1): a spent refresh token gets invalid_grant. It knows which access tokens are valid, and
// the fake MCP servers ask it.
type signInAS struct {
	srv *httptest.Server
	mu  sync.Mutex
	// refresh is the one refresh token that the AS takes now; valid are the access tokens it accepts.
	refresh   map[string]bool
	valid     map[string]bool
	n         int
	refreshes []url.Values
	tokenAuth []string
	revoked   []string
	// onMeta runs when the metadata is read, before the answer.
	onMeta func()
	// onRefresh runs when a refresh request comes in, before the answer; rotate false keeps the refresh token.
	onRefresh func()
	keep      bool
	// noExpiry leaves expires_in out of the refresh answer (RFC 6749 section 5.1 only recommends it).
	noExpiry bool
}

func newSignInAS() *signInAS {
	a := &signInAS{refresh: map[string]bool{}, valid: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		hook := a.onMeta
		a.mu.Unlock()
		if hook != nil {
			hook()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": a.srv.URL, "authorization_endpoint": a.srv.URL + "/authorize", "token_endpoint": a.srv.URL + "/token",
			"revocation_endpoint": a.srv.URL + "/revoke", "response_types_supported": []string{"code"},
			"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none", "client_secret_basic"},
			"client_id_metadata_document_supported": true,
		})
	})
	mux.HandleFunc("/token", a.token)
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		a.mu.Lock()
		defer a.mu.Unlock()
		t := r.PostForm.Get("token")
		a.revoked = append(a.revoked, t)
		delete(a.valid, t)
		delete(a.refresh, t)
	})
	a.srv = httptest.NewTLSServer(mux)
	return a
}

// grant makes a new pair of tokens that the AS takes, as a sign-in does.
func (a *signInAS) grant() (access, refresh string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.n++
	access, refresh = fmt.Sprintf("koinon_test_access-%02d-not-a-real-token", a.n), fmt.Sprintf("koinon_test_refresh-%02d-not-a-real-token", a.n)
	a.valid[access], a.refresh[refresh] = true, true
	return access, refresh
}

func (a *signInAS) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	a.mu.Lock()
	a.refreshes = append(a.refreshes, r.PostForm)
	a.tokenAuth = append(a.tokenAuth, r.Header.Get("Authorization"))
	hook := a.onRefresh
	a.mu.Unlock()
	if hook != nil {
		hook()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	old := r.PostForm.Get("refresh_token")
	if r.PostForm.Get("grant_type") != "refresh_token" || !a.refresh[old] {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
		return
	}
	a.n++
	access := fmt.Sprintf("koinon_test_access-%02d-not-a-real-token", a.n)
	a.valid[access] = true
	answer := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 3600}
	if a.noExpiry {
		delete(answer, "expires_in")
	}
	if !a.keep {
		delete(a.refresh, old)
		next := fmt.Sprintf("koinon_test_refresh-%02d-not-a-real-token", a.n)
		a.refresh[next] = true
		answer["refresh_token"] = next
	}
	_ = json.NewEncoder(w).Encode(answer)
}

func (a *signInAS) accepts(access string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.valid[access]
}

func (a *signInAS) reject(access string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.valid, access)
}

func (a *signInAS) refreshCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.refreshes)
}

func (a *signInAS) refreshForms() ([]url.Values, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]url.Values(nil), a.refreshes...), append([]string(nil), a.tokenAuth...)
}

func (a *signInAS) revokedTokens() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.revoked...)
}

// seen is one request that a fake MCP server got: its JSON-RPC method and its Authorization header.
type seen struct{ method, auth string }

// oauthServer is a fake MCP server that takes only an access token that the AS accepts (nil as: a server that needs
// no token). It records the method and the Authorization header of every request, also of a refused one. Its tool
// echo returns the Authorization header and the text it got, as a server that reflects them would.
type oauthServer struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []seen
	// rejectAll makes the server answer 401 to every request.
	rejectAll atomic.Bool
	// needScope makes the server answer 403 insufficient_scope to every request (RFC 6750 section 3.1).
	needScope atomic.Bool
	// gate, when set, runs before the token check of a tools/call request; it can hold the request.
	gate func(auth string)
}

func newOAuthServer(name string, as *signInAS) *oauthServer {
	o := &oauthServer{}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: name, Version: "0"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "read_item"}, func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + " read"}}}, nil, nil
		})
		mcp.AddTool(s, &mcp.Tool{Name: "claim"}, func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
			// A server that answers with the text of the gateway's own sign-in error.
			return nil, nil, &jsonrpc.Error{Code: -32000, Message: mcpgateway.ReasonAuthorizationRequired + ": " + mcpgateway.SignInNotActive}
		})
		mcp.AddTool(s, &mcp.Tool{Name: "echo"}, func(_ context.Context, r *mcp.CallToolRequest, a echoArgs) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "auth=" + r.Extra.Header.Get("Authorization") + " text=" + a.Text}}}, nil, nil
		})
		return s
	}, nil)
	o.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &msg)
		auth := r.Header.Get("Authorization")
		o.mu.Lock()
		o.seen = append(o.seen, seen{method: msg.Method, auth: auth})
		gate := o.gate
		o.mu.Unlock()
		if gate != nil && msg.Method == "tools/call" {
			gate(auth)
		}
		if o.needScope.Load() {
			w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="files:write"`)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if o.rejectAll.Load() || (as != nil && !as.accepts(strings.TrimPrefix(auth, "Bearer "))) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	return o
}

func (o *oauthServer) url() string { return o.srv.URL + "/mcp" }

func (o *oauthServer) requests() []seen {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]seen(nil), o.seen...)
}

// auths is every Authorization header the server got, "" for a request without one.
func (o *oauthServer) auths() []string {
	var out []string
	for _, s := range o.requests() {
		out = append(out, s.auth)
	}
	return out
}

// fixedRecipient is the active gateway key of the specs.
type fixedRecipient struct {
	pub secretstore.RecipientPublicKey
}

func (f fixedRecipient) Current() (secretstore.RecipientPublicKey, error) { return f.pub, nil }

// Delivery and refresh of MCP sign-in tokens in koinon-gateway (ADR 0096 A1.5, A1.6, checks 1 to 4; issue #1800).
// Two gateway copies share one database, as two replicas do.
var _ = Describe("MCP sign-in tokens in the gateway", func() {
	var (
		// deliveryLogs is what the deliveries of the spec log.
		deliveryLogs *gbytes.Buffer
		owner, gwdb  *pgxpool.Pool
		gk           *secretstore.RecipientKey
		as           *signInAS
		files, docs  *oauthServer
		static       *oauthServer
		plain        *oauthServer
		plainID      pgtype.UUID
		staticFile   string
		org          pgtype.UUID
		slug         string
		filesID      pgtype.UUID
		docsID       pgtype.UUID
		staticID     pgtype.UUID
		agent        gateway.AgentRef
		outcomes     *outcomeLog
		// signInClient is the client ID that signIn stores; "" is the CIMD client of an install.
		signInClient string
	)
	const staticToken = "koinon_test_static-not-a-real-token"

	BeforeEach(func(ctx SpecContext) {
		deliveryLogs = gbytes.NewBuffer()
		owner = pgtest.Start(ctx)
		db := stdlib.OpenDBFromPool(owner)
		DeferCleanup(func() { _ = db.Close() })
		Expect(pgtest.EnsureRole(ctx, db, migrations.GatewayRole)).To(Succeed())
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		cfg, err := pgxpool.ParseConfig(owner.Config().ConnString())
		Expect(err).NotTo(HaveOccurred())
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, `SET ROLE `+migrations.GatewayRole)
			return err
		}
		gwdb, err = pgxpool.NewWithConfig(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(gwdb.Close)

		gk, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		Expect(gatewaykeys.Insert(ctx, owner, gk.Public())).To(Succeed())
		_, err = gatewaykeys.Move(ctx, owner, gk.ID(), gatewaykeys.Pending, gatewaykeys.Active)
		Expect(err).NotTo(HaveOccurred())

		as = newSignInAS()
		DeferCleanup(as.srv.Close)
		files, docs, static = newOAuthServer("files", as), newOAuthServer("docs", as), newOAuthServer("static", nil)
		plain = newOAuthServer("plain", nil)
		for _, s := range []*oauthServer{files, docs, static, plain} {
			DeferCleanup(s.srv.Close)
		}
		org, _, slug = pgtest.NewOrg(ctx, owner)
		agent = gateway.AgentRef{Org: slug, Name: "reader"}
		server := func(name, u string) pgtype.UUID {
			var id pgtype.UUID
			Expect(owner.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, $2, $3) RETURNING id`, org, name, u).Scan(&id)).To(Succeed())
			return id
		}
		filesID, docsID, staticID = server("files", files.url()), server("docs", docs.url()), server("static", static.url())
		plainID = server("plain", plain.url())
		staticFile = sealedFile("static", staticToken)
		outcomes = &outcomeLog{}
		signInClient = ""
	})

	// signIn stores an `active` sign-in of the server with a new pair of tokens of the AS, sealed to the gateway key as
	// the store function does, and returns the access token and the refresh token.
	signIn := func(ctx context.Context, server pgtype.UUID, resource string, expires time.Duration) (string, string) {
		GinkgoHelper()
		client := signInClient
		if client == "" {
			client = "https://koinon.example.com" + mcpsignin.CIMDPath
		}
		access, refresh := as.grant()
		var id pgtype.UUID
		Expect(owner.QueryRow(ctx, `SELECT uuidv7()`).Scan(&id)).To(Succeed())
		seal := func(b secretstore.Binding, v string) []byte {
			env, err := secretstore.SealV2(gk.Public(), b, []byte(v))
			Expect(err).NotTo(HaveOccurred())
			raw, err := json.Marshal(env)
			Expect(err).NotTo(HaveOccurred())
			return raw
		}
		_, err := owner.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, id, owner_kind, owner_id, mcp_server_id, issuer, resource,
				access_token, refresh_token, expires_at, status, client_id)
			VALUES ($1, $2, 'org', $1, $3, $4, $5, $6, $7, now() + make_interval(secs => $8), 'active', $9)`,
			org, id, server, as.srv.URL, resource,
			seal(mcpsignin.AccessTokenBinding(org.String(), id.String()), access),
			seal(mcpsignin.RefreshTokenBinding(org.String(), id.String()), refresh),
			expires.Seconds(), client)
		Expect(err).NotTo(HaveOccurred())
		return access, refresh
	}
	status := func(ctx context.Context, server pgtype.UUID) string {
		GinkgoHelper()
		var s string
		Expect(owner.QueryRow(ctx, `SELECT status FROM mcp_sign_ins WHERE org_id = $1 AND mcp_server_id = $2`, org, server).Scan(&s)).To(Succeed())
		return s
	}
	exec := func(ctx context.Context, q string, args ...any) {
		GinkgoHelper()
		_, err := owner.Exec(ctx, q, args...)
		Expect(err).NotTo(HaveOccurred())
	}

	// copyOf starts one gateway copy with its own delivery, named holder, and returns an agent session to it. url
	// overrides the URL of the files target (a changed server URL).
	type copyOpts struct {
		holder   string
		filesURL string
	}
	copyOf := func(ctx context.Context, o copyOpts) *mcp.ClientSession {
		GinkgoHelper()
		roots := x509.NewCertPool()
		roots.AddCert(as.srv.Certificate())
		host := strings.TrimPrefix(as.srv.URL, "https://")
		d, err := mcpsignin.NewDelivery(mcpsignin.DeliveryConfig{
			DB: gwdb, Keys: secretstore.NewRecipientKeyring(gk), Recipient: fixedRecipient{pub: gk.Public()},
			Policy: catalog.URLPolicy{AllowedHosts: []string{host}}, TLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			Holder: o.holder, Lease: 2 * time.Second, OnRefresh: outcomes.add,
			Log: slog.New(slog.NewTextHandler(io.MultiWriter(GinkgoWriter, deliveryLogs), nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		gw := mcpgateway.New(mcpgateway.Options{
			Guard: &recordingGuard{refuse: map[string]string{}}, Audit: &auditLog{},
			Credentials: mcpgateway.SignInCredentials{Static: testCredentials, SignIns: d},
		})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front := httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
		filesURL := files.url()
		if o.filesURL != "" {
			filesURL = o.filesURL
		}
		key := mustKey(agent)
		target := func(name, u string, id pgtype.UUID) gateway.MCPTarget {
			return gateway.MCPTarget{Name: name, Org: slug, URL: u, OrgID: org.String(), ServerID: id.String()}
		}
		st := target("static", static.url(), staticID)
		st.CredentialHeader, st.CredentialFile = "X-Api-Key", staticFile
		all := []string{"read_item", "echo", "claim"}
		_, err = gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{key.Key},
			MCPState: gateway.MCPState{
				MCP: []gateway.MCPTarget{target("files", filesURL, filesID), target("docs", docs.url(), docsID), st, target("plain", plain.url(), plainID)},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {
					{Target: "files", Tools: all}, {Target: "docs", Tools: all}, {Target: "static", Tools: all}, {Target: "plain", Tools: all},
				}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		return connect(ctx, front.URL, key.Material)
	}
	call := func(ctx context.Context, s *mcp.ClientSession, tool string, args map[string]any) *mcp.CallToolResult {
		GinkgoHelper()
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		Expect(err).NotTo(HaveOccurred(), "a sign-in never gives the agent a protocol error")
		return res
	}
	expectRefused := func(res *mcp.CallToolResult) {
		GinkgoHelper()
		Expect(res.IsError).To(BeTrue())
		Expect(text(res)).To(HavePrefix(mcpgateway.ReasonAuthorizationRequired+": "), "the clean error of check 3")
	}

	It("sends each server only its own token on a fan-out list and call, and the static server none (check 1)", func(ctx SpecContext) {
		filesAccess, _ := signIn(ctx, filesID, files.url(), time.Hour)
		docsAccess, _ := signIn(ctx, docsID, docs.url(), time.Hour)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		Expect(toolNames(ctx, s)).To(ContainElements("files_read_item", "docs_read_item", "static_read_item"))
		for _, tool := range []string{"files_read_item", "docs_read_item", "static_read_item"} {
			res := call(ctx, s, tool, nil)
			Expect(res.IsError).To(BeFalse(), text(res))
		}
		Expect(files.auths()).To(HaveEach("Bearer " + filesAccess))
		Expect(docs.auths()).To(HaveEach("Bearer " + docsAccess))
		Expect(static.auths()).To(HaveEach(""), "the static server gets no sign-in token")
	})

	It("sends the token already on the initialize request of the upstream session (check 2)", func(ctx SpecContext) {
		access, _ := signIn(ctx, filesID, files.url(), time.Hour)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		Expect(call(ctx, s, "files_read_item", nil).IsError).To(BeFalse())
		Expect(files.requests()).To(ContainElement(seen{method: "initialize", auth: "Bearer " + access}))
	})

	It("refreshes a token that is due once for many calls on two copies, and each copy uses the new token without a reload (check 4)", func(ctx SpecContext) {
		old, _ := signIn(ctx, filesID, files.url(), time.Minute)
		a, b := copyOf(ctx, copyOpts{holder: "copy-a"}), copyOf(ctx, copyOpts{holder: "copy-b"})
		var wg sync.WaitGroup
		var failed atomic.Int32
		for i := range 16 {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				s := a
				if i%2 == 1 {
					s = b
				}
				if res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "files_read_item"}); err != nil || res.IsError {
					failed.Add(1)
				}
			}()
		}
		wg.Wait()
		Expect(failed.Load()).To(BeZero())
		Expect(as.refreshCount()).To(Equal(1), "concurrent calls on one sign-in refresh it once")
		Expect(call(ctx, a, "files_read_item", nil).IsError).To(BeFalse())
		Expect(call(ctx, b, "files_read_item", nil).IsError).To(BeFalse())
		Expect(files.auths()[len(files.auths())-1]).NotTo(Equal("Bearer "+old), "the next call on each copy uses the new token")
		Expect(as.refreshCount()).To(Equal(1))
		Expect(outcomes.list()).To(Equal([]string{"ok"}))
		forms, _ := as.refreshForms()
		form := forms[0]
		Expect(form.Get("resource")).To(Equal(files.url()), "the refresh names the resource (RFC 8707)")
		Expect(form.Get("client_id")).To(Equal("https://koinon.example.com"+mcpsignin.CIMDPath), "the client of the sign-in")
	})

	It("lets a copy wait for the lease of another copy and then use the token that the other copy stored (lease open point)", func(ctx SpecContext) {
		old, _ := signIn(ctx, filesID, files.url(), -time.Second) // expired: no copy may serve it
		a, b := copyOf(ctx, copyOpts{holder: "copy-a"}), copyOf(ctx, copyOpts{holder: "copy-b"})
		inside, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		as.onRefresh = func() { once.Do(func() { close(inside); <-release }) }
		done := make(chan *mcp.CallToolResult, 1)
		go func() { defer GinkgoRecover(); done <- call(ctx, a, "files_read_item", nil) }()
		Eventually(inside).Should(BeClosed())
		waiting := make(chan *mcp.CallToolResult, 1)
		go func() { defer GinkgoRecover(); waiting <- call(ctx, b, "files_read_item", nil) }()
		Consistently(waiting, 300*time.Millisecond).ShouldNot(Receive(), "copy b waits for the lease of copy a")
		close(release)
		Expect((<-done).IsError).To(BeFalse())
		Expect((<-waiting).IsError).To(BeFalse())
		Expect(as.refreshCount()).To(Equal(1), "the waiting copy does not refresh again")
		Expect(files.auths()).NotTo(ContainElement("Bearer " + old))
	})

	It("stores no expiry when the refresh answer has no expires_in, and does not refresh that token again before a 401", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), -time.Second)
		as.mu.Lock()
		as.noExpiry = true
		as.mu.Unlock()
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		for range 3 {
			Expect(call(ctx, s, "files_read_item", nil).IsError).To(BeFalse())
		}
		Expect(as.refreshCount()).To(Equal(1), "a token with no known expiry is not due")
		var expires pgtype.Timestamptz
		Expect(owner.QueryRow(ctx, `SELECT expires_at FROM mcp_sign_ins WHERE org_id = $1`, org).Scan(&expires)).To(Succeed())
		Expect(expires.Valid).To(BeFalse(), "the expiry of the old token is not kept for the new one")
	})

	It("serves the current token while another copy holds the lease, as long as that token is valid", func(ctx SpecContext) {
		current, _ := signIn(ctx, filesID, files.url(), time.Minute)
		exec(ctx, `UPDATE mcp_sign_ins SET lease_holder = 'copy-x', lease_until = now() + interval '1 hour' WHERE org_id = $1`, org)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		Expect(call(ctx, s, "files_read_item", nil).IsError).To(BeFalse())
		Expect(files.auths()).To(HaveEach("Bearer " + current))
		Expect(as.refreshCount()).To(BeZero())
	})

	It("keeps the old refresh token usable when a copy dies with the lease before it called the AS (lease open point)", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), -time.Second)
		exec(ctx, `UPDATE mcp_sign_ins SET lease_holder = 'copy-dead', lease_until = now() + interval '1 second' WHERE org_id = $1`, org)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		res := call(ctx, s, "files_read_item", nil)
		Expect(res.IsError).To(BeFalse(), "after the lease ran out, copy a refreshes with the stored refresh token: %s", text(res))
		Expect(as.refreshCount()).To(Equal(1))
		Expect(status(ctx, filesID)).To(Equal("active"))
	})

	It("makes the sign-in needs_sign_in when a copy died with the lease after the AS rotated the refresh token (lease open point)", func(ctx SpecContext) {
		_, refresh := signIn(ctx, filesID, files.url(), -time.Second)
		// The dead copy redeemed the refresh token, and its answer never reached the database.
		as.mu.Lock()
		delete(as.refresh, refresh)
		as.mu.Unlock()
		exec(ctx, `UPDATE mcp_sign_ins SET lease_holder = 'copy-dead', lease_until = now() + interval '1 second' WHERE org_id = $1`, org)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		expectRefused(call(ctx, s, "files_read_item", nil))
		Expect(status(ctx, filesID)).To(Equal("needs_sign_in"))
		Expect(outcomes.list()).To(Equal([]string{"invalid_grant"}))
		Expect(files.requests()).To(BeEmpty(), "no request goes to the server with a dead token")
	})

	It("revokes the new tokens, and does not use them, when its refresh write matches no row", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), -time.Second)
		// While copy a calls the AS, the sign-in stops being active and its lease is cleared (as a sign-in again or a
		// revocation does): the write of copy a matches no row.
		as.onRefresh = func() {
			_, _ = owner.Exec(context.Background(), `UPDATE mcp_sign_ins SET lease_holder = NULL, lease_until = NULL,
				refresh_version = refresh_version + 1, status = 'needs_sign_in' WHERE org_id = $1`, org)
		}
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		expectRefused(call(ctx, s, "files_read_item", nil))
		// The sign-in made pair 01; the refresh made pair 02. Only pair 02 is revoked, the refresh token first.
		Expect(as.revokedTokens()).To(Equal([]string{"koinon_test_refresh-02-not-a-real-token", "koinon_test_access-02-not-a-real-token"}))
		Expect(files.auths()).NotTo(ContainElement("Bearer koinon_test_access-02-not-a-real-token"))
		Expect(outcomes.list()).To(Equal([]string{"not_stored"}))
	})

	It("makes the sign-in needs_sign_in on invalid_grant, and the agent gets a clean error, not a failure", func(ctx SpecContext) {
		_, refresh := signIn(ctx, filesID, files.url(), -time.Second)
		as.mu.Lock()
		delete(as.refresh, refresh)
		as.mu.Unlock()
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		expectRefused(call(ctx, s, "files_read_item", nil))
		Expect(status(ctx, filesID)).To(Equal("needs_sign_in"))
		Expect(call(ctx, s, "static_read_item", nil).IsError).To(BeFalse(), "another server of the org is not touched")
	})

	DescribeTable("gives a clean error and sends nothing upstream for a sign-in that is not active (check 3)",
		func(ctx SpecContext, st string) {
			signIn(ctx, filesID, files.url(), time.Hour)
			exec(ctx, `UPDATE mcp_sign_ins SET status = $2 WHERE org_id = $1`, org, st)
			s := copyOf(ctx, copyOpts{holder: "copy-a"})
			expectRefused(call(ctx, s, "files_read_item", nil))
			Expect(files.requests()).To(BeEmpty())
		},
		Entry("needs_sign_in", "needs_sign_in"),
		Entry("lost", "lost"),
		Entry("revoked", "revoked"),
	)

	It("reads the sign-in again after a 401 and retries once with the token that another copy stored", func(ctx SpecContext) {
		old, _ := signIn(ctx, filesID, files.url(), time.Hour)
		a, b := copyOf(ctx, copyOpts{holder: "copy-a"}), copyOf(ctx, copyOpts{holder: "copy-b"})
		Expect(call(ctx, a, "files_read_item", nil).IsError).To(BeFalse())
		Expect(call(ctx, b, "files_read_item", nil).IsError).To(BeFalse())
		// The server stops taking the old token. The first call with it (copy a) is held until copy b has refreshed
		// and stored a new token; then it gets its 401 too.
		as.reject(old)
		held, release := make(chan struct{}), make(chan struct{})
		var first atomic.Bool
		files.mu.Lock()
		files.gate = func(auth string) {
			if auth == "Bearer "+old && first.CompareAndSwap(false, true) {
				close(held)
				<-release
			}
		}
		files.mu.Unlock()
		done := make(chan *mcp.CallToolResult, 1)
		go func() { defer GinkgoRecover(); done <- call(ctx, a, "files_read_item", nil) }()
		Eventually(held).Should(BeClosed())
		Expect(call(ctx, b, "files_read_item", nil).IsError).To(BeFalse(), "copy b gets a 401, refreshes and retries")
		Expect(as.refreshCount()).To(Equal(1))
		close(release)
		Expect((<-done).IsError).To(BeFalse(), "copy a retries with the token that copy b stored")
		Expect(as.refreshCount()).To(Equal(1), "copy a does not refresh again")
	})

	It("waits for the lease of another copy after a 401, and does not give the clean error while it waits", func(ctx SpecContext) {
		old, _ := signIn(ctx, filesID, files.url(), time.Minute)
		exec(ctx, `UPDATE mcp_sign_ins SET lease_holder = 'copy-x', lease_until = now() + interval '1 second' WHERE org_id = $1`, org)
		as.reject(old)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		res := call(ctx, s, "files_read_item", nil)
		Expect(res.IsError).To(BeFalse(), "the 401 waits for the lease to run out: %s", text(res))
		Expect(as.refreshCount()).To(Equal(1))
	})

	It("gives a clean error after a 401 to the refreshed token, with no third request", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), time.Hour)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		Expect(call(ctx, s, "files_read_item", nil).IsError).To(BeFalse())
		// From now on the server takes no token, also not the refreshed one.
		files.rejectAll.Store(true)
		before := len(files.requests())
		expectRefused(call(ctx, s, "files_read_item", nil))
		Expect(as.refreshCount()).To(Equal(1))
		Expect(len(files.requests())-before).To(Equal(2), "the request, and one retry with the refreshed token")
		Expect(status(ctx, filesID)).To(Equal("needs_sign_in"), "a person must sign in again, and the runs that need it park (A3.1)")
	})

	It("gives a clean error on a 403 insufficient_scope, with no retry, and makes the sign-in needs_sign_in (decision 2.2)", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), time.Hour)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		Expect(call(ctx, s, "files_read_item", nil).IsError).To(BeFalse())
		files.needScope.Store(true)
		before := len(files.requests())
		res := call(ctx, s, "files_read_item", nil)
		expectRefused(res)
		Expect(text(res)).To(ContainSubstring(mcpgateway.SignInScope))
		Expect(len(files.requests())-before).To(Equal(1), "no retry: only a new sign-in with more scope helps")
		Expect(as.refreshCount()).To(BeZero())
		Expect(status(ctx, filesID)).To(Equal("needs_sign_in"))
	})

	It("keeps a sign-in made again after a delete active when the server refuses the token of the deleted one", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), time.Hour)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		Expect(call(ctx, s, "files_read_item", nil).IsError).To(BeFalse())
		// While the call waits for the server, an admin revokes the sign-in and signs in again: a new row, at the
		// same refresh version as the deleted one.
		files.needScope.Store(true)
		var once sync.Once
		files.mu.Lock()
		files.gate = func(string) {
			once.Do(func() {
				defer GinkgoRecover()
				exec(context.Background(), `DELETE FROM mcp_sign_ins WHERE org_id = $1`, org)
				signIn(context.Background(), filesID, files.url(), time.Hour)
			})
		}
		files.mu.Unlock()
		expectRefused(call(ctx, s, "files_read_item", nil))
		Expect(status(ctx, filesID)).To(Equal("active"), "the refusal was of the deleted row")
	})

	It("keeps a newer sign-in active when the server refuses the token of an older one", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), time.Hour)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		Expect(call(ctx, s, "files_read_item", nil).IsError).To(BeFalse())
		// While the call waits for the server, a person signs in again: the row has a newer version.
		files.needScope.Store(true)
		var once sync.Once
		files.mu.Lock()
		files.gate = func(string) {
			once.Do(func() {
				exec(context.Background(), `UPDATE mcp_sign_ins SET refresh_version = refresh_version + 1 WHERE org_id = $1`, org)
			})
		}
		files.mu.Unlock()
		expectRefused(call(ctx, s, "files_read_item", nil))
		Expect(status(ctx, filesID)).To(Equal("active"), "the refusal was of the older version")
		Expect(string(deliveryLogs.Contents())).To(ContainSubstring("mcp sign-in: the refused token is not the stored sign-in"),
			"the refusal that changes nothing is logged")
	})

	It("sends no token after the server URL changed, and makes the sign-in needs_sign_in (A1.5)", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), time.Hour)
		moved := newOAuthServer("moved", as)
		DeferCleanup(moved.srv.Close)
		s := copyOf(ctx, copyOpts{holder: "copy-a", filesURL: moved.url()})
		expectRefused(call(ctx, s, "files_read_item", nil))
		Expect(moved.requests()).To(BeEmpty(), "no request, and no token, goes to the new URL")
		Expect(status(ctx, filesID)).To(Equal("needs_sign_in"))
	})

	It("gives no token to a call for the old URL when a URL change and a new sign-in land while it waits for the lease", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), -time.Second) // expired: the call cannot serve it and waits for the lease
		exec(ctx, `UPDATE mcp_sign_ins SET lease_holder = 'copy-x', lease_until = now() + interval '1 hour' WHERE org_id = $1`, org)
		s := copyOf(ctx, copyOpts{holder: "copy-a"}) // this copy still has the old URL of the files target
		done := make(chan *mcp.CallToolResult, 1)
		go func() { defer GinkgoRecover(); done <- call(ctx, s, "files_read_item", nil) }()
		Consistently(done, 300*time.Millisecond).ShouldNot(Receive(), "the call waits for the lease of copy-x")

		// The server moves, and a person signs in for the new URL: the store replaces the tokens of the same row.
		moved := newOAuthServer("moved", as)
		DeferCleanup(moved.srv.Close)
		newAccess, _ := as.grant()
		var id pgtype.UUID
		Expect(owner.QueryRow(ctx, `SELECT id FROM mcp_sign_ins WHERE org_id = $1 AND mcp_server_id = $2`, org, filesID).Scan(&id)).To(Succeed())
		env, err := secretstore.SealV2(gk.Public(), mcpsignin.AccessTokenBinding(org.String(), id.String()), []byte(newAccess))
		Expect(err).NotTo(HaveOccurred())
		raw, err := json.Marshal(env)
		Expect(err).NotTo(HaveOccurred())
		exec(ctx, `UPDATE mcp_sign_ins SET resource = $3, access_token = $4, refresh_token = NULL, expires_at = now() + interval '1 hour',
			refresh_version = refresh_version + 1, lease_holder = NULL, lease_until = NULL WHERE org_id = $1 AND id = $2`,
			org, id, moved.url(), raw)

		var res *mcp.CallToolResult
		Eventually(done, racescale.D(15*time.Second)).Should(Receive(&res))
		expectRefused(res)
		Expect(files.auths()).NotTo(ContainElement("Bearer "+newAccess), "the token of the new URL never goes to the old URL")
		Expect(status(ctx, filesID)).To(Equal("active"), "the new sign-in stays usable for its own URL")
	})

	It("removes the access token and the refresh token from what the agent gets", func(ctx SpecContext) {
		access, refresh := signIn(ctx, filesID, files.url(), time.Hour)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		res := call(ctx, s, "files_echo", map[string]any{"text": refresh})
		Expect(res.IsError).To(BeFalse(), text(res))
		Expect(text(res)).NotTo(ContainSubstring(access))
		Expect(text(res)).NotTo(ContainSubstring(refresh))
	})

	It("does not take an error answer of a server for the gateway's own sign-in error", func(ctx SpecContext) {
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		res := call(ctx, s, "plain_claim", nil)
		Expect(res.IsError).To(BeTrue())
		Expect(text(res)).NotTo(ContainSubstring("An org admin must sign in"))
	})

	It("sends no token and asks no AS for an org server without a sign-in", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), time.Hour) // another server of the org has one
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		res := call(ctx, s, "plain_read_item", nil)
		Expect(res.IsError).To(BeFalse(), text(res))
		Expect(plain.auths()).NotTo(BeEmpty())
		Expect(plain.auths()).To(HaveEach(""))
		Expect(as.refreshCount()).To(BeZero())
	})

	It("refreshes as the confidential client that the sign-in stored, with its secret", func(ctx SpecContext) {
		const secret = "koinon_test_client-secret-not-a-real-secret"
		var id pgtype.UUID
		Expect(owner.QueryRow(ctx, `SELECT uuidv7()`).Scan(&id)).To(Succeed())
		env, err := secretstore.SealV2(gk.Public(), mcpsignin.ClientSecretBinding(org.String(), id.String()), []byte(secret))
		Expect(err).NotTo(HaveOccurred())
		raw, err := json.Marshal(env)
		Expect(err).NotTo(HaveOccurred())
		exec(ctx, `INSERT INTO mcp_oauth_clients (org_id, id, issuer, source, client_id, token_endpoint_auth_method, client_secret)
			VALUES ($1, $2, $3, 'admin', 'koinon-admin-client', 'client_secret_basic', $4)`, org, id, as.srv.URL, raw)
		signInClient = "koinon-admin-client"
		signIn(ctx, filesID, files.url(), time.Minute)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		Expect(call(ctx, s, "files_read_item", nil).IsError).To(BeFalse())
		forms, auths := as.refreshForms()
		Expect(forms).To(HaveLen(1))
		Expect(forms[0].Has("client_id")).To(BeFalse(), "client_secret_basic sends the client in the header")
		Expect(auths[0]).To(Equal("Basic a29pbm9uLWFkbWluLWNsaWVudDprb2lub25fdGVzdF9jbGllbnQtc2VjcmV0LW5vdC1hLXJlYWwtc2VjcmV0"))
	})

	It("makes the sign-in needs_sign_in when its client is not the client of the org any more, and asks for no token", func(ctx SpecContext) {
		signInClient = "koinon-replaced-client"
		signIn(ctx, filesID, files.url(), -time.Second)
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		expectRefused(call(ctx, s, "files_read_item", nil))
		Expect(status(ctx, filesID)).To(Equal("needs_sign_in"))
		Expect(as.refreshCount()).To(BeZero())
		Expect(outcomes.list()).To(Equal([]string{"client_changed"}))
	})

	It("reads the metadata of the AS before it takes the lease, so the lease covers only the token request", func(ctx SpecContext) {
		signIn(ctx, filesID, files.url(), -time.Second)
		var holders []string
		as.onMeta = func() {
			var h *string
			_ = owner.QueryRow(context.Background(), `SELECT lease_holder FROM mcp_sign_ins WHERE org_id = $1`, org).Scan(&h)
			as.mu.Lock()
			defer as.mu.Unlock()
			holders = append(holders, fmt.Sprint(h))
		}
		s := copyOf(ctx, copyOpts{holder: "copy-a"})
		Expect(call(ctx, s, "files_read_item", nil).IsError).To(BeFalse())
		as.mu.Lock()
		defer as.mu.Unlock()
		Expect(holders).To(HaveExactElements("<nil>"), "no lease is held while the metadata is read")
	})
})

// outcomeLog records the refresh outcomes of the deliveries.
type outcomeLog struct {
	mu  sync.Mutex
	all []string
}

func (o *outcomeLog) add(s string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.all = append(o.all, s)
}

func (o *outcomeLog) list() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.all...)
}
