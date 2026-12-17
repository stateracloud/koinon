// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gojose "github.com/go-jose/go-jose/v4"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/auth"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/restorehold"
	"github.com/stateracloud/koinon/internal/runpark"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/secretstore/secretstoretest"
	"github.com/stateracloud/koinon/internal/testing/fakeoauth"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The values that only the authorization server and the gateway may hold. koinon-api must never see one.
const (
	accessToken  = "koinon_test_not-a-real-access-token"
	refreshToken = "koinon_test_not-a-real-refresh-token"
	dcrSecret    = "koinon_test_not-a-real-dcr-client-secret"
	dcrRAT       = "koinon_test_not-a-real-registration-access-token"
	authCode     = "koinon_test_not-a-real-authorization-code"
	publicURL    = "https://koinon.example.test"
)

// fakeAS is an authorization server: its metadata, a token endpoint that checks the code and the PKCE verifier,
// a DCR endpoint and a revocation endpoint. It records what it was sent.
type fakeAS struct {
	h         *host
	issuer    string
	mu        sync.Mutex
	meta      map[string]any
	challenge string
	tokens    []url.Values
	tokenAuth []string
	registers []map[string]any
	revoked   []string
	// revokes are the forms of the revocation requests.
	revokes []url.Values
	// tokenDelay holds each answer of the token endpoint and the registration endpoint, onToken and onRegister run
	// when a token or registration request comes in, noTokenType leaves token_type out of the answer, and
	// registerMethod is the method that a registration answer names.
	tokenDelay     time.Duration
	onToken        func()
	onRegister     func()
	noTokenType    bool
	registerMethod string
	// registerAlg is the token_endpoint_auth_signing_alg that a registration answer names, if any.
	registerAlg string
	// suffix is added to the tokens that the token endpoint gives, so a spec can tell two sign-ins apart.
	// revokeStatus is the status of the revocation endpoint (0 is 200), and onRevoke runs on each revocation request.
	suffix       string
	revokeStatus int
	onRevoke     func()
	// metaDelay holds each answer of the metadata endpoint.
	metaDelay time.Duration
	// deregs are the RFC 7592 requests to the client configuration endpoint (method and Authorization header), and
	// deregStatus is its status (0 is 204).
	deregs      []string
	deregStatus int
	// clientRefused makes the token endpoint answer 401 invalid_client (RFC 6749 section 5.2).
	clientRefused bool
}

func newFakeAS() *fakeAS {
	a := &fakeAS{h: newHost()}
	a.issuer = a.h.url("")
	a.meta = map[string]any{
		"issuer":                                         a.issuer,
		"authorization_endpoint":                         a.issuer + "/authorize",
		"token_endpoint":                                 a.issuer + "/token",
		"revocation_endpoint":                            a.issuer + "/revoke",
		"response_types_supported":                       []string{"code"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_basic"},
		"client_id_metadata_document_supported":          true,
		"scopes_supported":                               []string{"files:read", "offline_access"},
		"authorization_response_iss_parameter_supported": true,
	}
	a.h.mu.Lock()
	defer a.h.mu.Unlock()
	a.h.routes["/.well-known/oauth-authorization-server"] = func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		b, _ := json.Marshal(a.meta)
		delay := a.metaDelay
		a.mu.Unlock()
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}
	a.h.routes["/token"] = a.token
	a.h.routes["/register"] = a.register
	a.h.routes["/register/koinon-dcr-client"] = func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.deregs = append(a.deregs, r.Method+" "+r.Header.Get("Authorization"))
		status := a.deregStatus
		a.mu.Unlock()
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
	}
	a.h.routes["/revoke"] = func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		a.mu.Lock()
		a.revoked = append(a.revoked, r.PostForm.Get("token"))
		a.revokes = append(a.revokes, r.PostForm)
		status, hook := a.revokeStatus, a.onRevoke
		a.mu.Unlock()
		if hook != nil {
			hook()
		}
		if status != 0 {
			w.WriteHeader(status)
		}
	}
	return a
}

func (a *fakeAS) set(k string, v any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if v == nil {
		delete(a.meta, k)
		return
	}
	a.meta[k] = v
}

func (a *fakeAS) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	a.mu.Lock()
	a.tokens = append(a.tokens, r.PostForm)
	a.tokenAuth = append(a.tokenAuth, r.Header.Get("Authorization"))
	challenge, delay, hook, noType, suffix, refused := a.challenge, a.tokenDelay, a.onToken, a.noTokenType, a.suffix, a.clientRefused
	a.mu.Unlock()
	if hook != nil {
		hook()
	}
	time.Sleep(delay)
	if refused {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"koinon_test: the key is not registered"}`)
		return
	}
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	w.Header().Set("Content-Type", "application/json")
	if r.PostForm.Get("grant_type") == "refresh_token" && strings.HasPrefix(r.PostForm.Get("refresh_token"), refreshToken) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": accessToken + "-refreshed", "refresh_token": refreshToken + "-refreshed", "token_type": "Bearer", "expires_in": 3600,
		})
		return
	}
	if r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("code") != authCode ||
		base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"koinon_test_not-a-real-token in an error"}`)
		return
	}
	answer := map[string]any{
		"access_token": accessToken + suffix, "refresh_token": refreshToken + suffix, "token_type": "Bearer", "expires_in": 3600,
		"scope": "files:read offline_access",
	}
	if noType {
		delete(answer, "token_type")
	}
	_ = json.NewEncoder(w).Encode(answer)
}

func (a *fakeAS) register(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	a.mu.Lock()
	a.registers = append(a.registers, in)
	method, alg, delay, hook := a.registerMethod, a.registerAlg, a.tokenDelay, a.onRegister
	a.mu.Unlock()
	if hook != nil {
		hook()
	}
	time.Sleep(delay)
	if method == "" {
		method = "client_secret_basic"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	answer := map[string]any{
		"client_id": "koinon-dcr-client", "client_secret": dcrSecret, "client_secret_expires_at": 0,
		"registration_access_token": dcrRAT, "registration_client_uri": a.issuer + "/register/koinon-dcr-client",
		"token_endpoint_auth_method": method, "redirect_uris": in["redirect_uris"],
	}
	if method == "private_key_jwt" && in["token_endpoint_auth_method"] == "private_key_jwt" {
		// A key-based client gets no secret (RFC 7591 section 3.2.1).
		delete(answer, "client_secret")
		delete(answer, "client_secret_expires_at")
	}
	if alg != "" {
		answer["token_endpoint_auth_signing_alg"] = alg
	}
	_ = json.NewEncoder(w).Encode(answer)
}

func (a *fakeAS) tokenRequests() []url.Values {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]url.Values(nil), a.tokens...)
}

// assertionKeys holds the current client-assertion key of the gateway in a spec, as the keeper does.
type assertionKeys struct {
	s   atomic.Pointer[jws.PassportSigner]
	rsa sync.Map // the RSA keys by algorithm: *jws.RSAAssertionSigner
}

func (k *assertionKeys) Current() *jws.PassportSigner { return k.s.Load() }

func (k *assertionKeys) Signer(alg string) jws.AssertionSigner {
	if alg == jws.AlgES256 {
		if p := k.s.Load(); p != nil {
			return p
		}
		return nil
	}
	if v, ok := k.rsa.Load(alg); ok {
		return v.(*jws.RSAAssertionSigner)
	}
	return nil
}

// principals authenticates a browser request by the test header X-Test-User.
type principals map[string]*auth.Principal

func (p principals) AuthenticateRequest(r *http.Request) (*auth.Principal, error) {
	if pr, ok := p[r.Header.Get("X-Test-User")]; ok {
		return pr, nil
	}
	return nil, errors.New("no session")
}

// recorder keeps every byte that koinon-api received from the gateway.
type recorder struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	r.mu.Lock()
	r.buf.Write(b)
	r.mu.Unlock()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	return resp, nil
}

// lostAnswer is koinon-api's call to the gateway when koinon-api gets no answer. With hit, koinon-api stops waiting
// (a timeout) when hit closes, once the request reached the AS, and returns at once: the gateway goes on without
// it. Without hit, the gateway finishes the call and its answer is lost on the way back.
type lostAnswer struct {
	mcpsignin.GatewayCalls
	hit chan struct{}
}

// lose runs call and loses its answer.
func lose[T any](ctx context.Context, hit chan struct{}, call func(ctx context.Context) (T, error)) (T, error) {
	var zero T
	if hit == nil {
		if _, err := call(ctx); err != nil {
			return zero, err
		}
		return zero, &signinroute.CallError{Err: errors.New("koinon_test: the answer was lost")}
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-hit:
			cancel()
		case <-cctx.Done():
		}
	}()
	if _, err := call(cctx); err != nil {
		return zero, err
	}
	return zero, errors.New("koinon_test: the answer was not cut")
}

func (l lostAnswer) Redeem(ctx context.Context, in signinroute.RedeemRequest) (signinroute.RedeemResponse, error) {
	return lose(ctx, l.hit, func(ctx context.Context) (signinroute.RedeemResponse, error) { return l.GatewayCalls.Redeem(ctx, in) })
}

func (l lostAnswer) Register(ctx context.Context, in signinroute.RegisterRequest) (signinroute.RegisterResponse, error) {
	return lose(ctx, l.hit, func(ctx context.Context) (signinroute.RegisterResponse, error) {
		return l.GatewayCalls.Register(ctx, in)
	})
}

// beforeRedeem runs hook once, before the first redemption goes to the gateway. A redemption that hook makes goes
// to the gateway at once.
type beforeRedeem struct {
	mcpsignin.GatewayCalls
	ran  *atomic.Bool
	hook func()
}

func (b beforeRedeem) Redeem(ctx context.Context, in signinroute.RedeemRequest) (signinroute.RedeemResponse, error) {
	if b.ran.CompareAndSwap(false, true) {
		b.hook()
	}
	return b.GatewayCalls.Redeem(ctx, in)
}

// otherOrg sends each redemption under another org than the flow's.
type otherOrg struct {
	mcpsignin.GatewayCalls
}

func (o otherOrg) Redeem(ctx context.Context, in signinroute.RedeemRequest) (signinroute.RedeemResponse, error) {
	in.OrgID = "018f0000-0000-7000-8000-0000000000ee"
	return o.GatewayCalls.Redeem(ctx, in)
}

func (r *recorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// The sign-in flow (ADR 0096 A6, A7; issue #1799, slice 3b of #237). koinon-api starts the sign-in, keeps the
// pending flow and checks the callback; the gateway redeems the code and registers a client, and seals what it
// gets to its own key. Each side runs as the login of its database role, as the chart makes them, and koinon-api
// reaches the gateway only over the sign-in listener.
var _ = Describe("the MCP sign-in flow", Ordered, func() {
	var (
		owner, app, gw *pgxpool.Pool
		gk             *secretstore.RecipientKey
		kek            *secretstore.Keyring
	)
	BeforeAll(func(ctx SpecContext) {
		dsn := pgtest.Run(ctx, pgtest.Durable())
		var err error
		owner, err = pgxpool.New(ctx, dsn)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(owner.Close)
		for _, stmt := range []string{
			`DO $$ BEGIN CREATE ROLE koinon_app NOLOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO koinon_app`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO koinon_app`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO koinon_app`,
			`GRANT USAGE ON SCHEMA public TO koinon_app`,
		} {
			_, err := owner.Exec(ctx, stmt)
			Expect(err).NotTo(HaveOccurred(), stmt)
		}
		pgtest.Migrate(ctx, dsn)
		db := stdlib.OpenDBFromPool(owner)
		DeferCleanup(db.Close)
		Expect(pgtest.EnsureRole(ctx, db, migrations.GatewayRole)).To(Succeed())
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		_, err = migrations.GrantGatewayKeyRoles(ctx, db)
		Expect(err).NotTo(HaveOccurred())

		n := time.Now().UnixNano()
		login := func(group string) *pgxpool.Pool {
			role := fmt.Sprintf("flow_%s_%d", group, n)
			_, err := owner.Exec(ctx, `CREATE ROLE `+role+` NOLOGIN IN ROLE `+group)
			Expect(err).NotTo(HaveOccurred())
			cfg, err := pgxpool.ParseConfig(dsn)
			Expect(err).NotTo(HaveOccurred())
			cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
				_, err := c.Exec(ctx, `SET ROLE `+role)
				return err
			}
			p, err := pgxpool.NewWithConfig(ctx, cfg)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(p.Close)
			return p
		}
		app, gw = login("koinon_app"), login(migrations.GatewayRole)

		gk, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		Expect(gatewaykeys.Insert(ctx, owner, gk.Public())).To(Succeed())
		_, err = gatewaykeys.Move(ctx, owner, gk.ID(), gatewaykeys.Pending, gatewaykeys.Active)
		Expect(err).NotTo(HaveOccurred())
		kek = secretstoretest.Keyring()
	}, NodeTimeout(5*time.Minute))

	var (
		org, admin, otherAdmin pgtype.UUID
		serverID               string
		mcp                    *host
		as                     *fakeAS
		serverURL              string
		flows                  *mcpsignin.Flows
		fromGateway            *recorder
		flowCfg                mcpsignin.FlowConfig
		gwCfg                  mcpsignin.GatewayConfig
		served                 *sync.WaitGroup
		apiLogs, gwLogs        *bytes.Buffer
		people                 principals
		assertion              *assertionKeys
	)
	BeforeEach(func(ctx SpecContext) {
		// The fake authorization server of a spec can get the port, and so the issuer, of an earlier spec, and an
		// OAuth client's issuer and client ID belong to one org (migration 00149). So each spec starts with no
		// client. The container has its own database (pgtest.Run), and its specs run one after the other.
		Expect(owner.Exec(ctx, `DELETE FROM mcp_oauth_clients`)).Error().NotTo(HaveOccurred())
		org, admin, _ = pgtest.NewOrg(ctx, owner)
		_, otherAdmin, _ = pgtest.NewOrg(ctx, owner)
		_, err := owner.Exec(ctx, `INSERT INTO org_memberships (org_id, user_id, source, role) VALUES ($1, $2, 'manual', 'admin')`, org, otherAdmin)
		Expect(err).NotTo(HaveOccurred())
		_, err = owner.Exec(ctx, `UPDATE users SET display_name = 'Ada Admin' WHERE id = $1`, admin)
		Expect(err).NotTo(HaveOccurred())
		people = principals{
			"admin": {UserID: admin, Memberships: []auth.Membership{{OrgID: org, Role: store.OrgRoleOwner}}},
			"other": {UserID: otherAdmin, Memberships: []auth.Membership{{OrgID: org, Role: store.OrgRoleAdmin}}},
		}

		mcp, as = newHost(), newFakeAS()
		serverURL = mcp.url("/mcp")
		mcp.mu.Lock()
		mcp.routes["/mcp"] = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+mcp.url("/prm")+`", scope="files:read"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
		mcp.mu.Unlock()
		mcp.serveJSON("/prm", map[string]any{"resource": serverURL, "authorization_servers": []string{as.issuer}})
		var id pgtype.UUID
		Expect(owner.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, 'files', $2) RETURNING id`, org, serverURL).
			Scan(&id)).To(Succeed())
		serverID = id.String()

		roots := x509.NewCertPool()
		roots.AddCert(mcp.srv.Certificate())
		roots.AddCert(as.h.srv.Certificate())
		tlsConfig := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		policy := catalog.URLPolicy{AllowedHosts: []string{mcp.hostport(), as.h.hostport()}}

		// The gateway: its backend behind the sign-in listener, with the sign-in key.
		gwLogs, apiLogs = &bytes.Buffer{}, &bytes.Buffer{}
		DeferCleanup(func() {
			if CurrentSpecReport().Failed() {
				GinkgoWriter.Printf("koinon-api log:\n%s\nkoinon-gateway log:\n%s\n", apiLogs, gwLogs)
			}
		})
		assertion = &assertionKeys{}
		ak, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		as1, err := jws.NewClientAssertionSigner(ak)
		Expect(err).NotTo(HaveOccurred())
		assertion.s.Store(as1)
		gwCfg = mcpsignin.GatewayConfig{
			DB: gw, Keys: secretstore.NewRecipientKeyring(gk), Recipient: fixedKey{pub: gk.Public()}, Policy: policy, TLS: tlsConfig,
			AssertionKeys: assertion, Log: slog.New(slog.NewTextHandler(gwLogs, nil)),
		}
		backend, err := mcpsignin.NewGateway(gwCfg)
		Expect(err).NotTo(HaveOccurred())
		dir := GinkgoT().TempDir()
		const key = "koinon_test_not-a-real-signin-key-00000000"
		keyFile, hashFile := filepath.Join(dir, "token"), filepath.Join(dir, "token.sha256")
		Expect(os.WriteFile(keyFile, []byte(key), 0o600)).To(Succeed())
		Expect(os.WriteFile(hashFile, []byte(gateway.HashKey(key)), 0o600)).To(Succeed())
		h, err := signinroute.NewHandler(signinroute.HandlerConfig{
			KeyHash: func() (string, error) { return signinroute.ReadKeyHash(hashFile) }, Backend: backend,
			Log: slog.New(slog.NewTextHandler(gwLogs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		served = &sync.WaitGroup{}
		listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			served.Add(1)
			defer served.Done()
			h.ServeHTTP(w, r)
		}))
		DeferCleanup(listener.Close)
		fromGateway = &recorder{}
		client, err := signinroute.NewClient(signinroute.ClientConfig{URL: listener.URL, KeyFile: keyFile, HTTP: &http.Client{Transport: fromGateway}})
		Expect(err).NotTo(HaveOccurred())

		// koinon-api.
		flowCfg = mcpsignin.FlowConfig{
			DB: app, KEK: kek, Policy: policy, TLS: tlsConfig, Gateway: client, PublicURL: publicURL, Auth: people,
			Recipient: fixedKey{pub: gk.Public()}, Enabled: true, Log: slog.New(slog.NewTextHandler(apiLogs, nil)),
		}
		flows = mcpsignin.NewFlows(flowCfg)
	})

	start := func(ctx context.Context) (url.Values, error) {
		GinkgoHelper()
		s, err := flows.Start(ctx, org, admin, serverID)
		if err != nil {
			return nil, err
		}
		u, err := url.Parse(s.AuthorizationURL)
		Expect(err).NotTo(HaveOccurred())
		Expect(u.Scheme + "://" + u.Host + u.Path).To(Equal(as.issuer + "/authorize"))
		as.mu.Lock()
		as.challenge = u.Query().Get("code_challenge")
		as.mu.Unlock()
		return u.Query(), nil
	}
	// serve sends the browser of user back to koinon-api with q, and returns the result in the redirect and what
	// the browser got. callback does the same and keeps what the browser got in lastBody.
	serve := func(user string, q url.Values) (string, string) {
		GinkgoHelper()
		req := httptest.NewRequest(http.MethodGet, mcpsignin.CallbackPath+"?"+q.Encode(), nil)
		if user != "" {
			req.Header.Set("X-Test-User", user)
		}
		rec := httptest.NewRecorder()
		flows.Callback(rec, req)
		Expect(rec.Code).To(Equal(http.StatusSeeOther))
		loc, err := url.Parse(rec.Header().Get("Location"))
		Expect(err).NotTo(HaveOccurred())
		Expect(loc.Path).To(Equal("/mcp-servers"))
		return loc.Query().Get("mcp_sign_in"), rec.Body.String() + fmt.Sprint(rec.Header())
	}
	var lastBody string
	callback := func(user string, q url.Values) string {
		GinkgoHelper()
		res, body := serve(user, q)
		lastBody = body
		return res
	}
	answer := func(auth url.Values) url.Values {
		return url.Values{"code": {authCode}, "state": {auth.Get("state")}, "iss": {as.issuer}}
	}
	count := func(ctx context.Context, q string, args ...any) int {
		GinkgoHelper()
		var n int
		Expect(owner.QueryRow(ctx, q, args...).Scan(&n)).To(Succeed())
		return n
	}

	It("signs in: koinon-api checks the callback, the gateway redeems the code and seals the tokens to its key", func(ctx SpecContext) {
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(q.Get("response_type")).To(Equal("code"))
		Expect(q.Get("client_id")).To(Equal(publicURL+mcpsignin.CIMDPath), "the AS takes a client ID metadata document")
		Expect(q.Get("redirect_uri")).To(Equal(publicURL + mcpsignin.CallbackPath))
		Expect(q.Get("code_challenge_method")).To(Equal("S256"))
		Expect(q.Get("resource")).To(Equal(serverURL), "RFC 8707 on the authorization request")
		Expect(q.Get("scope")).To(Equal("files:read offline_access"), "the scope of the 401, and offline_access for unattended runs")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1 AND iss_required`, org)).To(Equal(1))

		Expect(callback("admin", answer(q))).To(Equal("signed_in"))

		reqs := as.tokenRequests()
		Expect(reqs).To(HaveLen(1))
		Expect(reqs[0].Get("resource")).To(Equal(serverURL), "RFC 8707 on the token request")
		Expect(reqs[0].Get("redirect_uri")).To(Equal(publicURL + mcpsignin.CallbackPath))
		Expect(reqs[0].Get("client_id")).To(Equal(publicURL + mcpsignin.CIMDPath))
		Expect(reqs[0].Has("client_secret")).To(BeFalse(), "a public client")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1 AND client_id = $2`, org, publicURL+mcpsignin.CIMDPath)).
			To(Equal(1), "the sign-in records the client of the token request, which a refresh uses")

		var (
			id             pgtype.UUID
			status         string
			signer         pgtype.UUID
			scopes         []string
			access, refrsh []byte
		)
		Expect(owner.QueryRow(ctx, `SELECT id, status, signed_in_by, scopes, access_token, refresh_token FROM mcp_sign_ins
			WHERE org_id = $1 AND mcp_server_id = $2`, org, serverID).Scan(&id, &status, &signer, &scopes, &access, &refrsh)).To(Succeed())
		Expect(status).To(Equal("active"))
		Expect(signer).To(Equal(admin))
		Expect(scopes).To(Equal([]string{"files:read", "offline_access"}))
		for raw, binding := range map[*[]byte]secretstore.Binding{
			&access: mcpsignin.AccessTokenBinding(org.String(), id.String()),
			&refrsh: mcpsignin.RefreshTokenBinding(org.String(), id.String()),
		} {
			var env secretstore.EnvelopeV2
			Expect(json.Unmarshal(*raw, &env)).To(Succeed())
			plain, err := gk.Open(binding, env)
			Expect(err).NotTo(HaveOccurred(), "sealed to the gateway key, bound to its own row and column")
			Expect(string(plain)).To(Or(Equal(accessToken), Equal(refreshToken)))
		}
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1`, org)).To(BeZero(), "the flow is spent")
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.create' AND target_id = $2`, org, id.String())).
			To(Equal(1))

		By("a sign-in again replaces the row and is audited as such")
		q, err = start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("signed_in"))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.replace' AND target_id = $2`, org, id.String())).
			To(Equal(1))

		By("the server list names who signed in, at which issuer, and that a refresh token is held")
		list, err := flows.List(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(list).To(HaveLen(1))
		Expect(list[0].ServerID).To(Equal(serverID))
		Expect(list[0].SignerName).To(Equal("Ada Admin"))
		Expect(list[0].Issuer).To(Equal(as.issuer))
		Expect(list[0].HasRefreshToken).To(BeTrue())
	})

	// The Verify of #1799: koinon-api never holds a token. Every path by which a value reaches koinon-api is read:
	// the answers of the gateway, the rows its database role can read, its log, and what it sends to the browser.
	It("never lets a token, a client secret or a registration access token reach koinon-api", func(ctx SpecContext) {
		as.set("client_id_metadata_document_supported", nil)
		as.set("registration_endpoint", as.issuer+"/register")
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(q.Get("client_id")).To(Equal("koinon-dcr-client"), "the gateway registered a client by DCR")
		Expect(callback("admin", answer(q))).To(Equal("signed_in"))
		Expect(as.tokenAuth).To(ContainElement(HavePrefix("Basic ")), "the DCR client's secret opens in the gateway only")

		seen := []string{fromGateway.String(), apiLogs.String(), lastBody}
		for _, table := range []string{"mcp_sign_ins", "mcp_sign_in_flows", "mcp_oauth_clients"} {
			rows, err := app.Query(ctx, `SELECT column_name FROM information_schema.column_privileges
				WHERE table_name = $1 AND privilege_type = 'SELECT' AND grantee = 'koinon_app'`, table)
			Expect(err).NotTo(HaveOccurred())
			cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
			Expect(err).NotTo(HaveOccurred())
			Expect(cols).NotTo(BeEmpty(), table)
			var all []string
			for _, c := range cols {
				all = append(all, fmt.Sprintf("coalesce(%s::text, '')", pgx.Identifier{c}.Sanitize()))
			}
			rows, err = app.Query(ctx, `SELECT `+strings.Join(all, ` || ' ' || `)+` FROM `+table)
			Expect(err).NotTo(HaveOccurred(), table)
			texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
			Expect(err).NotTo(HaveOccurred())
			seen = append(seen, texts...)
		}
		rows, err := app.Query(ctx, `SELECT to_jsonb(a)::text FROM audit_events a WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())
		events, err := pgx.CollectRows(rows, pgx.RowTo[string])
		Expect(err).NotTo(HaveOccurred())
		Expect(events).To(ContainElement(ContainSubstring("mcp_oauth_client.register")))
		Expect(events).To(ContainElement(ContainSubstring("mcp_sign_in.create")))
		seen = append(seen, events...)
		for _, col := range []string{
			"mcp_sign_ins.access_token", "mcp_sign_ins.refresh_token", "mcp_oauth_clients.client_secret",
			"mcp_oauth_clients.registration_access_token",
		} {
			t, c, _ := strings.Cut(col, ".")
			_, err := app.Exec(ctx, `SELECT `+c+` FROM `+t)
			Expect(err).To(MatchError(ContainSubstring("permission denied")), col)
		}
		for _, secret := range []string{accessToken, refreshToken, dcrSecret, dcrRAT} {
			for _, s := range seen {
				Expect(s).NotTo(ContainSubstring(secret))
			}
		}
		Expect(gwLogs.String()).NotTo(ContainSubstring("koinon_test_not-a-real"), "the gateway logs no token either")
	})

	It("refuses a wrong state: an unknown one, and one that another person started", func(ctx SpecContext) {
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		bad := answer(q)
		bad.Set("state", org.String()+".koinon-test-not-the-state-0000000000")
		Expect(callback("admin", bad)).To(Equal("expired"))
		Expect(callback("other", answer(q))).To(Equal("expired"), "the state is bound to the session of the person who started")
		Expect(callback("", answer(q))).To(Equal("signin"))
		Expect(as.tokenRequests()).To(BeEmpty(), "no code reached a token endpoint")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1`, org)).To(Equal(1), "the person's flow stays")

		Expect(callback("admin", answer(q))).To(Equal("signed_in"), "the person who started still signs in")
	})

	It("refuses an iss that is not the recorded issuer, and a missing iss when the AS sends one (RFC 9207)", func(ctx SpecContext) {
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		mixed := answer(q)
		mixed.Set("iss", "https://attacker.example.test")
		Expect(callback("admin", mixed)).To(Equal("issuer_mismatch"))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1`, org)).To(BeZero(), "the flow is spent")

		q, err = start(ctx)
		Expect(err).NotTo(HaveOccurred())
		missing := answer(q)
		missing.Del("iss")
		Expect(callback("admin", missing)).To(Equal("issuer_mismatch"))
		Expect(as.tokenRequests()).To(BeEmpty(), "the code went to no token endpoint")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero())

		By("an AS that does not say it sends iss may leave it out")
		as.set("authorization_response_iss_parameter_supported", nil)
		q, err = start(ctx)
		Expect(err).NotTo(HaveOccurred())
		missing = answer(q)
		missing.Del("iss")
		Expect(callback("admin", missing)).To(Equal("signed_in"))
	})

	DescribeTable("refuses an authorization URL that is not https (A7), and keeps no flow",
		func(ctx SpecContext, endpoint string) {
			as.set("authorization_endpoint", endpoint)
			_, err := start(ctx)
			Expect(err).To(HaveOccurred())
			Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1`, org)).To(BeZero())
		},
		Entry("javascript:", "javascript:alert(document.cookie)"),
		Entry("data:", "data:text/html,<script>alert(1)</script>"),
		Entry("file:", "file:///etc/passwd"),
		Entry("http:", "http://as.example.test/authorize"),
	)

	It("does not store a sign-in that was revoked meanwhile, and revokes the new tokens at the AS", func(ctx SpecContext) {
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("signed_in"))
		_, err = app.Exec(ctx, `UPDATE mcp_sign_ins SET status = 'revoked' WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())

		q, err = start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("revoked"))
		as.mu.Lock()
		revoked := append([]string(nil), as.revoked...)
		as.mu.Unlock()
		Expect(revoked).To(ConsistOf(refreshToken, accessToken))
	})

	It("redeems a code once when the same callback comes in many times at once", func(ctx SpecContext) {
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		as.mu.Lock()
		as.tokenDelay = 200 * time.Millisecond
		as.mu.Unlock()
		const n = 6
		results := make(chan string, n)
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				defer GinkgoRecover()
				res, _ := serve("admin", answer(q))
				results <- res
			})
		}
		wg.Wait()
		close(results)
		var got []string
		for r := range results {
			got = append(got, r)
		}
		Expect(got).To(ContainElement("signed_in"))
		Expect(got).To(HaveEach(Or(Equal("signed_in"), Equal("expired"))))
		Expect(as.tokenRequests()).To(HaveLen(1), "one claim of the flow, so one token request")
		as.mu.Lock()
		Expect(as.revoked).To(BeEmpty(), "no second pair of tokens to revoke")
		as.mu.Unlock()
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action LIKE 'mcp_sign_in.%'`, org)).To(Equal(1))
	})

	// The gateway stores and koinon-api audits. Whatever koinon-api gets back, each stored sign-in and each stored
	// DCR client has one audit event, by the person who started the flow (issue #1799).
	signInEvents := func(ctx context.Context) int {
		GinkgoHelper()
		return count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action LIKE 'mcp_sign_in.%'`, org)
	}
	cut := func() chan struct{} {
		hit := make(chan struct{})
		var once sync.Once
		as.mu.Lock()
		as.onToken = func() { once.Do(func() { close(hit) }) }
		as.onRegister = as.onToken
		as.tokenDelay = 300 * time.Millisecond
		as.mu.Unlock()
		return hit
	}

	It("audits a sign-in that the gateway stored when its answer is lost", func(ctx SpecContext) {
		cfg := flowCfg
		cfg.Gateway = lostAnswer{GatewayCalls: flowCfg.Gateway}
		flows = mcpsignin.NewFlows(cfg)
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("signed_in"), "the sign-in is stored although the answer was lost")
		var id pgtype.UUID
		Expect(owner.QueryRow(ctx, `SELECT id FROM mcp_sign_ins WHERE org_id = $1 AND status = 'active'`, org).Scan(&id)).To(Succeed())
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.create' AND target_id = $2
			AND actor_kind = 'user' AND actor_id = $3`, org, id.String(), admin.String())).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_pending_audits WHERE org_id = $1`, org)).To(BeZero())
	})

	It("keeps no sign-in without its audit event when koinon-api stops waiting while the gateway redeems the code", func(ctx SpecContext) {
		cfg := flowCfg
		cfg.Gateway = lostAnswer{GatewayCalls: flowCfg.Gateway, hit: cut()}
		flows = mcpsignin.NewFlows(cfg)
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("failed"), "koinon-api got no answer, and nothing was stored yet")

		By("the gateway finishes after koinon-api gave up: its store finds no flow, and it revokes the tokens")
		Eventually(func() []string {
			as.mu.Lock()
			defer as.mu.Unlock()
			return append([]string(nil), as.revoked...)
		}).WithTimeout(racescale.D(10 * time.Second)).Should(ConsistOf(refreshToken, accessToken))
		served.Wait()
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero())
		Expect(signInEvents(ctx)).To(BeZero())
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1`, org)).To(BeZero(), "the claimed flow is spent")
	})

	It("audits a sign-in that the gateway stores while koinon-api gives up", func(ctx SpecContext) {
		// The store of the gateway waits on a lock of the test: it holds the flow when koinon-api stops waiting.
		tx, err := owner.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		_, err = tx.Exec(ctx, `LOCK TABLE mcp_sign_ins IN SHARE MODE`)
		Expect(err).NotTo(HaveOccurred())
		waiting := func() int {
			return count(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
				WHERE NOT l.granted AND a.datname = current_database()`)
		}
		hit := make(chan struct{})
		cfg := flowCfg
		cfg.Gateway = lostAnswer{GatewayCalls: flowCfg.Gateway, hit: hit}
		flows = mcpsignin.NewFlows(cfg)
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		result := make(chan string, 1)
		go func() {
			defer GinkgoRecover()
			res, _ := serve("admin", answer(q))
			result <- res
		}()
		Eventually(waiting).Should(Equal(1), "the store holds the flow and waits")
		close(hit)
		Eventually(waiting).Should(BeNumerically(">=", 2), "koinon-api, which gave up, waits for the flow")
		Expect(tx.Commit(ctx)).To(Succeed())
		Eventually(result).WithTimeout(racescale.D(10*time.Second)).Should(Receive(Equal("signed_in")), "the sign-in of this flow is stored")
		served.Wait()
		var id pgtype.UUID
		Expect(owner.QueryRow(ctx, `SELECT id FROM mcp_sign_ins WHERE org_id = $1`, org).Scan(&id)).To(Succeed())
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.create' AND target_id = $2
			AND actor_id = $3`, org, id.String(), admin.String())).To(Equal(1))
	})

	It("audits a DCR client that the gateway stored when its answer is lost, once", func(ctx SpecContext) {
		as.set("client_id_metadata_document_supported", nil)
		as.set("registration_endpoint", as.issuer+"/register")
		cfg := flowCfg
		cfg.Gateway = lostAnswer{GatewayCalls: flowCfg.Gateway}
		flows = mcpsignin.NewFlows(cfg)
		_, err := start(ctx)
		Expect(err).To(MatchError(mcpsignin.ErrGatewayRefused))
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_oauth_client.register'
			AND actor_kind = 'user' AND actor_id = $2`, org, admin.String())).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1`, org)).To(BeZero(), "a failed start keeps no flow")

		By("the next start uses the client, and audits it no second time")
		flows = mcpsignin.NewFlows(flowCfg)
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(q.Get("client_id")).To(Equal("koinon-dcr-client"))
		Expect(callback("admin", answer(q))).To(Equal("signed_in"))
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_oauth_client.register'`, org)).To(Equal(1))
	})

	It("keeps no DCR client without its audit event when koinon-api stops waiting while the gateway registers it", func(ctx SpecContext) {
		as.set("client_id_metadata_document_supported", nil)
		as.set("registration_endpoint", as.issuer+"/register")
		cfg := flowCfg
		cfg.Gateway = lostAnswer{GatewayCalls: flowCfg.Gateway, hit: cut()}
		flows = mcpsignin.NewFlows(cfg)
		_, err := start(ctx)
		Expect(err).To(MatchError(mcpsignin.ErrGatewayRefused))

		By("the gateway finishes after koinon-api gave up: its store finds no flow of the start")
		Eventually(func() int {
			as.mu.Lock()
			defer as.mu.Unlock()
			return len(as.registers)
		}).Should(Equal(1))
		served.Wait()
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(BeZero())
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_oauth_client.register'`, org)).To(BeZero())
	})

	// The delete of a DCR client (ADR 0096, amendment of 2026-12-16 for #1856).
	dcrClient := func(ctx context.Context) pgtype.UUID {
		GinkgoHelper()
		as.set("client_id_metadata_document_supported", nil)
		as.set("registration_endpoint", as.issuer+"/register")
		_, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		var id pgtype.UUID
		Expect(owner.QueryRow(ctx, `SELECT id FROM mcp_oauth_clients WHERE org_id = $1 AND source = 'dcr'`, org).Scan(&id)).To(Succeed())
		return id
	}
	deregs := func() []string {
		as.mu.Lock()
		defer as.mu.Unlock()
		return append([]string(nil), as.deregs...)
	}
	deleteEvent := func(ctx context.Context, id pgtype.UUID, result string) int {
		GinkgoHelper()
		return count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_oauth_client.delete'
			AND target_id = $2 AND actor_id = $3 AND summary->'before'->>'issuer' = $4 AND summary->'after'->>'deregistration' = $5`,
			org, id.String(), admin.String(), as.issuer, result)
	}

	It("deletes a DCR client at its authorization server (RFC 7592), deletes its row, audits it, and registers a new client at the next sign-in", func(ctx SpecContext) {
		id := dcrClient(ctx)
		clients := mcpsignin.NewClients(app, fixedKey{pub: gk.Public()}).WithGateway(flowCfg.Gateway)
		result, err := clients.Delete(ctx, org, audit.User(admin), id.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(signinroute.DeregisterDeleted))
		Expect(deregs()).To(Equal([]string{"DELETE Bearer " + dcrRAT}))
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(BeZero())
		Expect(deleteEvent(ctx, id, signinroute.DeregisterDeleted)).To(Equal(1))
		Expect(gwLogs.String() + apiLogs.String()).NotTo(ContainSubstring(dcrRAT))

		By("the next sign-in registers a new client")
		_, err = start(ctx)
		Expect(err).NotTo(HaveOccurred())
		as.mu.Lock()
		Expect(as.registers).To(HaveLen(2))
		as.mu.Unlock()
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1 AND source = 'dcr' AND id <> $2`, org, id)).To(Equal(1))
	})

	It("deletes the row of a DCR client also when its authorization server refuses the delete, and says so", func(ctx SpecContext) {
		id := dcrClient(ctx)
		as.mu.Lock()
		as.deregStatus = http.StatusUnauthorized
		as.mu.Unlock()
		result, err := mcpsignin.NewClients(app, nil).WithGateway(flowCfg.Gateway).Delete(ctx, org, audit.User(admin), id.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(signinroute.DeregisterErrorResponse))
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(BeZero())
		Expect(deleteEvent(ctx, id, signinroute.DeregisterErrorResponse)).To(Equal(1))
	})

	It("deletes only the row of a DCR client without a registration access token, and sends no request", func(ctx SpecContext) {
		id := dcrClient(ctx)
		Expect(owner.Exec(ctx, `UPDATE mcp_oauth_clients SET registration_access_token = NULL WHERE id = $1`, id)).Error().NotTo(HaveOccurred())
		result, err := mcpsignin.NewClients(app, nil).WithGateway(flowCfg.Gateway).Delete(ctx, org, audit.User(admin), id.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(signinroute.DeregisterNotOffered))
		Expect(deregs()).To(BeEmpty())
		Expect(deleteEvent(ctx, id, signinroute.DeregisterNotOffered)).To(Equal(1))
	})

	It("deletes the row of a DCR client when the gateway does not answer", func(ctx SpecContext) {
		id := dcrClient(ctx)
		result, err := mcpsignin.NewClients(app, nil).Delete(ctx, org, audit.User(admin), id.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(mcpsignin.DeregisterGatewayUnavailable))
		Expect(deregs()).To(BeEmpty())
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(BeZero())
		Expect(deleteEvent(ctx, id, mcpsignin.DeregisterGatewayUnavailable)).To(Equal(1))
	})

	It("asks the gateway for no deregistration of a client that an admin entered, and the gateway refuses one", func(ctx SpecContext) {
		cl, err := mcpsignin.NewClients(app, nil).Enter(ctx, org, audit.User(admin), admin, mcpsignin.ClientInput{
			Issuer: as.issuer, ClientID: "koinon-entered-1856",
		})
		Expect(err).NotTo(HaveOccurred())
		var ce *signinroute.CallError
		_, err = flowCfg.Gateway.Deregister(ctx, signinroute.DeregisterRequest{OrgID: org.String(), ClientRowID: cl.ID})
		Expect(errors.As(err, &ce)).To(BeTrue())
		Expect(ce.Status).To(Equal(http.StatusConflict), "the gateway deletes only the clients it registered")
		_, err = flowCfg.Gateway.Deregister(ctx, signinroute.DeregisterRequest{OrgID: "018f0000-0000-7000-8000-0000000000ee", ClientRowID: cl.ID})
		Expect(errors.As(err, &ce)).To(BeTrue())
		Expect(ce.Status).To(Equal(http.StatusNotFound), "the client of another org is not found")
		result, err := mcpsignin.NewClients(app, nil).WithGateway(flowCfg.Gateway).Delete(ctx, org, audit.User(admin), cl.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(BeEmpty())
		Expect(deregs()).To(BeEmpty())
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_oauth_client.delete'
			AND target_id = $2 AND summary->'after' IS NULL`, org, cl.ID)).To(Equal(1))
	})

	It("redeems no code of a flow that koinon-api names under another org", func(ctx SpecContext) {
		cfg := flowCfg
		cfg.Gateway = otherOrg{GatewayCalls: flowCfg.Gateway}
		flows = mcpsignin.NewFlows(cfg)
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("expired"), "the gateway finds no flow of that org")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero())
		Expect(as.tokenRequests()).To(BeEmpty(), "no code reached a token endpoint")
	})

	It("registers no client for a flow that koinon-api names under another org, or for no flow, and asks no authorization server", func(ctx SpecContext) {
		as.set("registration_endpoint", as.issuer+"/register")
		_, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		var flowID pgtype.UUID
		Expect(app.QueryRow(ctx, `SELECT id FROM mcp_sign_in_flows WHERE org_id = $1`, org).Scan(&flowID)).To(Succeed())
		before := len(as.h.requested())
		for _, in := range []signinroute.RegisterRequest{
			{OrgID: "018f0000-0000-7000-8000-0000000000ee", FlowID: flowID.String()},
			{OrgID: org.String(), FlowID: "018f0000-0000-7000-8000-0000000000ef"},
		} {
			_, err := flowCfg.Gateway.Register(ctx, in)
			Expect(err).To(HaveOccurred(), "%+v", in)
		}
		Expect(as.h.requested()[before:]).To(BeEmpty(), "the gateway reads the issuer from the flow of the org")
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(BeZero())
	})

	It("audits no sign-in of another person when the gateway refuses the code", func(ctx SpecContext) {
		cfg := flowCfg
		cfg.Gateway = beforeRedeem{GatewayCalls: flowCfg.Gateway, ran: &atomic.Bool{}, hook: func() {
			// Another admin signs the server in while this person's code is on its way to the gateway. Their start
			// sets the challenge of the fake AS, so this person's code is refused.
			s, err := flows.Start(ctx, org, otherAdmin, serverID)
			Expect(err).NotTo(HaveOccurred())
			u, err := url.Parse(s.AuthorizationURL)
			Expect(err).NotTo(HaveOccurred())
			as.mu.Lock()
			as.challenge = u.Query().Get("code_challenge")
			as.mu.Unlock()
			Expect(callback("other", answer(u.Query()))).To(Equal("signed_in"))
		}}
		flows = mcpsignin.NewFlows(cfg)
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("refused"), "this person's code was refused")
		Expect(signInEvents(ctx)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action LIKE 'mcp_sign_in.%' AND actor_id = $2`,
			org, otherAdmin.String())).To(Equal(1), "the sign-in is the other admin's, and audited as theirs")
	})

	// leftIn adds n audit events that a store left 3 minutes ago in org o, by otherAdmin: their own start or callback
	// did not write them (koinon-api stopped).
	leftIn := func(ctx context.Context, o pgtype.UUID, n int, after string) {
		GinkgoHelper()
		Expect(owner.Exec(ctx, `INSERT INTO mcp_sign_in_pending_audits (org_id, flow_id, target_kind, target_id, action, actor_id, after, created_at)
			SELECT $1, uuidv7(), 'mcp_sign_in', uuidv7(), 'mcp_sign_in.create', $2, $4::jsonb, now() - interval '3 minutes'
			FROM generate_series(1, $3::int)`, o, otherAdmin, n, after)).Error().NotTo(HaveOccurred())
	}
	left := func(ctx context.Context, n int) {
		GinkgoHelper()
		leftIn(ctx, org, n, `{"issuer":"https://as.example.test"}`)
	}
	writtenIn := func(ctx context.Context, o pgtype.UUID) int {
		GinkgoHelper()
		return count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.create' AND actor_id = $2`,
			o, otherAdmin.String())
	}
	leftWritten := func(ctx context.Context) int {
		GinkgoHelper()
		return writtenIn(ctx, org)
	}
	pendingIn := func(ctx context.Context, o pgtype.UUID) int {
		GinkgoHelper()
		return count(ctx, `SELECT count(*) FROM mcp_sign_in_pending_audits WHERE org_id = $1`, o)
	}

	It("writes the left audit events of an org with no sign-in activity, at most 100 for each org and pass", func(ctx SpecContext) {
		left(ctx, 101)
		_, err := flows.SweepLeftAudits(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(leftWritten(ctx)).To(Equal(100))
		Expect(pendingIn(ctx, org)).To(Equal(1))
		_, err = flows.SweepLeftAudits(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(leftWritten(ctx)).To(Equal(101))
		Expect(pendingIn(ctx, org)).To(BeZero())
	})

	It("leaves the audit event of a store that is newer than 2 minutes to its own start or callback", func(ctx SpecContext) {
		Expect(owner.Exec(ctx, `INSERT INTO mcp_sign_in_pending_audits (org_id, flow_id, target_kind, target_id, action, actor_id, after, created_at)
			VALUES ($1, uuidv7(), 'mcp_sign_in', uuidv7(), 'mcp_sign_in.create', $2, '{}', now() - interval '1 minute')`,
			org, otherAdmin)).Error().NotTo(HaveOccurred())
		_, err := flows.SweepLeftAudits(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(leftWritten(ctx)).To(BeZero())
		Expect(pendingIn(ctx, org)).To(Equal(1))
	})

	It("writes no left audit event at a start, a callback or a list: the sweep does", func(ctx SpecContext) {
		left(ctx, 1)
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("signed_in"))
		_, err = flows.List(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(leftWritten(ctx)).To(BeZero())
		Expect(pendingIn(ctx, org)).To(Equal(1))
	})

	It("goes on with the next org when the events of one org cannot be written", func(ctx SpecContext) {
		other, _, _ := pgtest.NewOrg(ctx, owner)
		// The sweep takes the orgs in the order of their IDs. The org that fails is the one that comes first.
		bad, good := org, other
		if bytes.Compare(other.Bytes[:], org.Bytes[:]) < 0 {
			bad, good = other, org
		}
		// The audit table refuses the events of that org, as a failed write does.
		fn := "koinon_test_refuse_" + strings.ReplaceAll(bad.String(), "-", "")
		Expect(owner.Exec(ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'koinon_test: refused'; END $$`)).Error().NotTo(HaveOccurred())
		Expect(owner.Exec(ctx, `CREATE TRIGGER `+fn+` BEFORE INSERT ON audit_events FOR EACH ROW
			WHEN (NEW.org_id = '`+bad.String()+`') EXECUTE FUNCTION `+fn+`()`)).Error().NotTo(HaveOccurred())
		DeferCleanup(func(ctx context.Context) {
			_, err := owner.Exec(ctx, `DROP TRIGGER `+fn+` ON audit_events; DROP FUNCTION `+fn+`()`)
			Expect(err).NotTo(HaveOccurred())
		})
		leftIn(ctx, bad, 1, `{"issuer":"https://as.example.test"}`)
		leftIn(ctx, good, 1, `{"issuer":"https://as.example.test"}`)
		_, err := flows.SweepLeftAudits(ctx)
		Expect(err).To(HaveOccurred(), "the error of the first org is returned")
		Expect(pendingIn(ctx, bad)).To(Equal(1), "the event that cannot be written stays")
		Expect(writtenIn(ctx, good)).To(Equal(1))
		Expect(pendingIn(ctx, good)).To(BeZero())
		Expect(strings.Count(apiLogs.String(), bad.String())).To(Equal(1), "the error names the org, once")
	})

	It("writes each left audit event once when two sweeps run at one time", func(ctx SpecContext) {
		left(ctx, 100)
		other := mcpsignin.NewFlows(flowCfg)
		var wg sync.WaitGroup
		for _, f := range []*mcpsignin.Flows{flows, other} {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				_, err := f.SweepLeftAudits(ctx)
				Expect(err).NotTo(HaveOccurred())
			}()
		}
		wg.Wait()
		Expect(leftWritten(ctx)).To(Equal(100))
		Expect(pendingIn(ctx, org)).To(BeZero())
	})

	It("sweeps nothing in restore-hold", func(ctx SpecContext) {
		left(ctx, 1)
		cfg := flowCfg
		cfg.RestoreHold = restorehold.NewGuard(true)
		n, err := mcpsignin.NewFlows(cfg).SweepLeftAudits(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeZero())
		Expect(leftWritten(ctx)).To(BeZero())
		Expect(pendingIn(ctx, org)).To(Equal(1))
	})

	It("audits a DCR client that the gateway stores while koinon-api gives up", func(ctx SpecContext) {
		as.set("client_id_metadata_document_supported", nil)
		as.set("registration_endpoint", as.issuer+"/register")
		// The store of the gateway waits on a lock of the test: it holds the flow when koinon-api stops waiting.
		tx, err := owner.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		_, err = tx.Exec(ctx, `LOCK TABLE mcp_oauth_clients IN SHARE MODE`)
		Expect(err).NotTo(HaveOccurred())
		waiting := func() int {
			return count(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
				WHERE NOT l.granted AND a.datname = current_database()`)
		}
		hit := make(chan struct{})
		cfg := flowCfg
		cfg.Gateway = lostAnswer{GatewayCalls: flowCfg.Gateway, hit: hit}
		flows = mcpsignin.NewFlows(cfg)
		started := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			_, err := flows.Start(ctx, org, admin, serverID)
			started <- err
		}()
		Eventually(waiting).WithTimeout(racescale.D(10*time.Second)).Should(Equal(1), "the store holds the flow and waits")
		close(hit)
		Eventually(waiting).WithTimeout(racescale.D(10*time.Second)).Should(BeNumerically(">=", 2), "koinon-api, which gave up, waits for the flow")
		Expect(tx.Commit(ctx)).To(Succeed())
		Eventually(started).WithTimeout(racescale.D(10 * time.Second)).Should(Receive(MatchError(mcpsignin.ErrGatewayRefused)))
		served.Wait()
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_oauth_client.register'
			AND actor_id = $2`, org, admin.String())).To(Equal(1), "the start that gave up wrote the event of its client")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_pending_audits WHERE org_id = $1`, org)).To(BeZero())
	})

	It("reads only the audit events of its own flow after a lost answer", func(ctx SpecContext) {
		cfg := flowCfg
		cfg.Gateway = lostAnswer{GatewayCalls: flowCfg.Gateway, hit: cut()}
		flows = mcpsignin.NewFlows(cfg)
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		// The event of another flow, whose own callback is still running.
		Expect(owner.Exec(ctx, `INSERT INTO mcp_sign_in_pending_audits (org_id, flow_id, target_kind, target_id, action, actor_id, after)
			VALUES ($1, uuidv7(), 'mcp_sign_in', uuidv7(), 'mcp_sign_in.create', $2, '{}')`, org, otherAdmin)).Error().NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("failed"), "nothing of this flow was stored")
		Eventually(func() []string {
			as.mu.Lock()
			defer as.mu.Unlock()
			return append([]string(nil), as.revoked...)
		}).WithTimeout(racescale.D(10 * time.Second)).Should(ConsistOf(refreshToken, accessToken))
		served.Wait()
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_pending_audits WHERE org_id = $1 AND actor_id = $2`, org, otherAdmin)).
			To(Equal(1), "the event of the other flow stays for its own callback")
		Expect(leftWritten(ctx)).To(BeZero())
	})

	It("refuses to start without an active gateway key, or while MCP sign-in is off, and keeps no flow", func(ctx SpecContext) {
		cfg := flowCfg
		cfg.Recipient = fixedKey{err: gatewaykeys.ErrNoActiveKey}
		_, err := mcpsignin.NewFlows(cfg).Start(ctx, org, admin, serverID)
		Expect(err).To(MatchError(mcpsignin.ErrNoGatewayKey))
		cfg = flowCfg
		cfg.Enabled = false
		_, err = mcpsignin.NewFlows(cfg).Start(ctx, org, admin, serverID)
		Expect(err).To(MatchError(mcpsignin.ErrSignInOff))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1`, org)).To(BeZero())

		By("a callback to an install that cannot sign in fails, and does not panic")
		cfg = flowCfg
		cfg.Auth = nil
		rec := httptest.NewRecorder()
		mcpsignin.NewFlows(cfg).Callback(rec, httptest.NewRequest(http.MethodGet, mcpsignin.CallbackPath+"?state=x&code=y", nil))
		Expect(rec.Header().Get("Location")).To(HaveSuffix("mcp_sign_in=failed"))

		By("a callback while MCP sign-in is off fails, and claims no flow")
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		cfg = flowCfg
		cfg.Enabled = false
		flows = mcpsignin.NewFlows(cfg)
		Expect(callback("admin", answer(q))).To(Equal("failed"))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1 AND claimed_at IS NULL`, org)).To(Equal(1))
		Expect(as.tokenRequests()).To(BeEmpty())
	})

	It("refuses an AS that does not list the code flow, a token with no token_type, and a DCR client with a method that Koinon does not use", func(ctx SpecContext) {
		as.set("response_types_supported", nil)
		_, err := start(ctx)
		Expect(err).To(MatchError(mcpsignin.ErrNoCodeFlow), "response_types_supported is required (RFC 8414 section 2)")
		as.set("response_types_supported", []string{"code"})

		as.mu.Lock()
		as.noTokenType = true
		as.mu.Unlock()
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("refused"))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero())

		as.set("client_id_metadata_document_supported", nil)
		as.set("registration_endpoint", as.issuer+"/register")
		as.mu.Lock()
		as.registerMethod = "private_key_jwt"
		as.mu.Unlock()
		_, err = start(ctx)
		Expect(err).To(MatchError(mcpsignin.ErrGatewayRefused))
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(BeZero())
	})

	It("says when the person denied the sign-in, and spends the flow", func(ctx SpecContext) {
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", url.Values{"error": {"access_denied"}, "state": {q.Get("state")}, "iss": {as.issuer}})).To(Equal("denied"))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1`, org)).To(BeZero())
		Expect(as.tokenRequests()).To(BeEmpty())
	})
	// Revocation and delete (ADR 0096 A4; issue #1803).
	signedIn := func(ctx context.Context) pgtype.UUID {
		GinkgoHelper()
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("signed_in"))
		var id pgtype.UUID
		Expect(owner.QueryRow(ctx, `SELECT id FROM mcp_sign_ins WHERE org_id = $1`, org).Scan(&id)).To(Succeed())
		return id
	}
	revokedTokens := func() []string {
		as.mu.Lock()
		defer as.mu.Unlock()
		return append([]string(nil), as.revoked...)
	}

	It("revokes the tokens at the AS, the refresh token first, deletes the sign-in and audits it", func(ctx SpecContext) {
		id := signedIn(ctx)
		r, err := flows.Revoke(ctx, org, audit.User(admin), id.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Confirmed()).To(BeTrue())
		Expect(r.Warning).To(BeNil())
		Expect(revokedTokens()).To(Equal([]string{refreshToken, accessToken}))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero())
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.revoke' AND target_id = $2`, org, id.String())).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.revocation_failed'`, org)).To(BeZero())
		warnings, err := flows.Warnings(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(warnings).To(BeEmpty())
		_, err = flows.Revoke(ctx, org, audit.User(admin), id.String())
		Expect(err).To(MatchError(mcpsignin.ErrNotFound))
	})

	It("revokes the sign-in of a server that is deleted, and finds none for a server without one", func(ctx SpecContext) {
		signedIn(ctx)
		r, ok, err := flows.RevokeServer(ctx, org, audit.User(admin), serverID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(r.ServerID).To(Equal(serverID))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero())
		_, ok, err = flows.RevokeServer(ctx, org, audit.User(admin), serverID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})

	DescribeTable("deletes the sign-in also when the revocation fails, audits the reason and keeps a warning that names the provider",
		func(ctx SpecContext, reason string, fail func()) {
			id := signedIn(ctx)
			fail()
			r, err := mcpsignin.NewFlows(flowCfg).Revoke(ctx, org, audit.User(admin), id.String())
			Expect(err).NotTo(HaveOccurred())
			Expect(r.Confirmed()).To(BeFalse())
			Expect(r.Result).To(Equal(reason))
			Expect(r.Warning).NotTo(BeNil())
			Expect(r.Warning.Text).To(Equal("Koinon deleted its copy of this sign-in, but " + as.issuer +
				" did not confirm the revocation. Revoke Koinon's access at " + as.issuer + " by hand."))
			Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero(), "Koinon's copy is deleted in every case")
			Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.revocation_failed'
				AND target_id = $2 AND summary->'after'->>'reason' = $3 AND summary->'after'->>'issuer' = $4`, org, id.String(), reason, as.issuer)).To(Equal(1))
			warnings, err := flows.Warnings(ctx, org)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(HaveLen(1))
			Expect(warnings[0].ServerName).To(Equal("files"))
			Expect(warnings[0].Reason).To(Equal(reason))

			Expect(flows.DismissWarning(ctx, org, audit.User(admin), warnings[0].ID)).To(Succeed())
			warnings, err = flows.Warnings(ctx, org)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
			Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.revocation_warning.dismiss'`, org)).To(Equal(1))
			Expect(flows.DismissWarning(ctx, org, audit.User(admin), r.Warning.ID)).To(MatchError(mcpsignin.ErrNotFound))
			Expect(apiLogs.String()+gwLogs.String()).NotTo(ContainSubstring(accessToken), "no token in a log")
			Expect(apiLogs.String()+gwLogs.String()).NotTo(ContainSubstring(refreshToken), "no token in a log")
		},
		Entry("no revocation endpoint", signinroute.RevokeNoEndpoint, func() { as.set("revocation_endpoint", nil) }),
		Entry("an error answer", signinroute.RevokeErrorResponse, func() {
			as.mu.Lock()
			defer as.mu.Unlock()
			as.revokeStatus = http.StatusServiceUnavailable
		}),
		Entry("an endpoint that cannot be reached", signinroute.RevokeUnreachable, func() {
			as.set("revocation_endpoint", "https://koinon-test-not-a-real-host.invalid/revoke")
		}),
		Entry("no answer of the gateway", mcpsignin.RevokeGatewayUnavailable, func() { flowCfg.Gateway = failingGateway{flowCfg.Gateway} }),
	)

	It("lets a refresh in flight revoke its own tokens: the row is revoked, not yet deleted, when the refresh writes", func(ctx SpecContext) {
		id := signedIn(ctx)
		_, err := owner.Exec(ctx, `UPDATE mcp_sign_ins SET expires_at = now() - interval '1 minute' WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())
		roots := x509.NewCertPool()
		roots.AddCert(as.h.srv.Certificate())
		d, err := mcpsignin.NewDelivery(mcpsignin.DeliveryConfig{
			DB: gw, Keys: secretstore.NewRecipientKeyring(gk), Recipient: fixedKey{pub: gk.Public()},
			Policy: catalog.URLPolicy{AllowedHosts: []string{as.h.hostport()}}, TLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			Holder: "copy-a", Log: slog.New(slog.NewTextHandler(gwLogs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		// The token answer waits until the gateway revokes the stored tokens (the row is `revoked`), and the
		// revocation waits until the refresh tried to store: so the refresh writes to a revoked row that still exists.
		atAS, releaseRefresh, atRevoke, refreshed := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		var tokenOnce, revokeOnce atomic.Bool
		var releaseOnce, refreshedOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseRefresh) }) }
		done := func() { refreshedOnce.Do(func() { close(refreshed) }) }
		// A failed spec must not leave a handler of the fake AS waiting.
		DeferCleanup(func() { release(); done() })
		as.mu.Lock()
		as.onToken = func() {
			if tokenOnce.CompareAndSwap(false, true) {
				close(atAS)
				<-releaseRefresh
			}
		}
		as.onRevoke = func() {
			if revokeOnce.CompareAndSwap(false, true) {
				close(atRevoke)
				<-refreshed
			}
		}
		as.mu.Unlock()
		tokenErr := make(chan error, 1)
		go func() {
			_, err := d.Token(context.Background(), org.String(), serverID, serverURL)
			tokenErr <- err
		}()
		Eventually(atAS).Should(BeClosed())
		revoked := make(chan mcpsignin.Revocation, 1)
		go func() {
			r, _ := flows.Revoke(context.Background(), org, audit.User(admin), id.String())
			revoked <- r
		}()
		Eventually(atRevoke).Should(BeClosed())
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1 AND status = 'revoked'`, org)).To(Equal(1), "revoked, not deleted")
		release()
		var se *mcpgateway.SignInError
		Eventually(tokenErr).Should(Receive(BeAssignableToTypeOf(se)), "the copy uses no token of a revoked sign-in")
		done()
		Eventually(revoked).Should(Receive(Satisfy(mcpsignin.Revocation.Confirmed)))
		Expect(revokedTokens()).To(ConsistOf(refreshToken, accessToken, refreshToken+"-refreshed", accessToken+"-refreshed"),
			"the stored tokens by the revocation, and the new tokens by the refresh that could not store them")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero())
	})

	// The revocation does not stop when koinon-api leaves, but it ends at koinon-api's deadline, or at the revoke limit
	// when the call has none. The gateway then answers that the AS cannot be reached, and deletes nothing.
	DescribeTable("ends a revocation whose discovery is slow at the limit, and keeps the row for koinon-api to delete",
		func(ctx SpecContext, limit time.Duration, deadline time.Duration) {
			id := signedIn(ctx)
			_, err := owner.Exec(ctx, `UPDATE mcp_sign_ins SET status = 'revoked' WHERE org_id = $1 AND id = $2`, org, id)
			Expect(err).NotTo(HaveOccurred())
			as.mu.Lock()
			as.metaDelay = racescale.D(10 * time.Second)
			as.mu.Unlock()
			cfg := gwCfg
			cfg.RevokeLimit = limit
			backend, err := mcpsignin.NewGateway(cfg)
			Expect(err).NotTo(HaveOccurred())
			cctx := context.Context(ctx)
			if deadline > 0 {
				var cancel context.CancelFunc
				cctx, cancel = context.WithTimeout(ctx, deadline)
				defer cancel()
			}
			began := time.Now()
			res, err := backend.Revoke(cctx, signinroute.RevokeRequest{OrgID: org.String(), SignInID: id.String()})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Result).To(Equal(signinroute.RevokeUnreachable))
			Expect(time.Since(began)).To(BeNumerically("<", racescale.D(5*time.Second)), "the revocation ends at the limit, not after the slow AS")
			Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1 AND id = $2 AND status = 'revoked'`, org, id)).
				To(Equal(1), "the gateway deletes nothing: koinon-api deletes the row")
		},
		Entry("the limit of the gateway, when the call has no deadline", 300*time.Millisecond, time.Duration(0)),
		Entry("the deadline of koinon-api's call", time.Duration(0), 300*time.Millisecond),
	)

	It("revokes only a revoked sign-in at the gateway, and refuses a call that names none", func(ctx SpecContext) {
		id := signedIn(ctx)
		var ce *signinroute.CallError
		_, err := flowCfg.Gateway.Revoke(ctx, signinroute.RevokeRequest{OrgID: org.String(), SignInID: id.String()})
		Expect(errors.As(err, &ce)).To(BeTrue())
		Expect(ce.Status).To(Equal(http.StatusConflict), "an active sign-in is not revoked: koinon-api sets it revoked first")
		_, err = flowCfg.Gateway.Revoke(ctx, signinroute.RevokeRequest{OrgID: org.String(), SignInID: "018f0000-0000-7000-8000-0000000000ee"})
		Expect(errors.As(err, &ce)).To(BeTrue())
		Expect(ce.Status).To(Equal(http.StatusNotFound))
		_, err = flowCfg.Gateway.Revoke(ctx, signinroute.RevokeRequest{})
		Expect(errors.As(err, &ce)).To(BeTrue())
		Expect([]any{ce.Status, ce.Reason}).To(Equal([]any{http.StatusBadRequest, signinroute.ReasonBadRequest}),
			"the answer that keys revoke-sign-ins checks before it changes a sign-in")
		Expect(revokedTokens()).To(BeEmpty())
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1 AND status = 'active'`, org)).To(Equal(1))
	})

	// private_key_jwt (ADR 0096, amendment of 2026-12-14 for #1806). assertionOf checks the client assertion of a
	// request with the current client-assertion key and returns its header and claims.
	assertionOf := func(form url.Values) (map[string]any, map[string]any) {
		GinkgoHelper()
		Expect(form.Get("client_assertion_type")).To(Equal(mcpsignin.ClientAssertionType))
		Expect(form.Has("client_secret")).To(BeFalse())
		p := strings.Split(form.Get("client_assertion"), ".")
		Expect(p).To(HaveLen(3))
		sig, err := base64.RawURLEncoding.DecodeString(p[2])
		Expect(err).NotTo(HaveOccurred())
		Expect(sig).To(HaveLen(64))
		pub, err := assertion.Current().PublicJWK().PublicKey()
		Expect(err).NotTo(HaveOccurred())
		h := sha256.Sum256([]byte(p[0] + "." + p[1]))
		Expect(ecdsa.Verify(pub, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))).To(BeTrue(), "signed with the client-assertion key")
		dec := func(s string) map[string]any {
			raw, err := base64.RawURLEncoding.DecodeString(s)
			Expect(err).NotTo(HaveOccurred())
			var m map[string]any
			Expect(json.Unmarshal(raw, &m)).To(Succeed())
			return m
		}
		return dec(p[0]), dec(p[1])
	}
	enterKeyClient := func(ctx context.Context, audience string) {
		GinkgoHelper()
		as.set("client_id_metadata_document_supported", nil)
		as.set("token_endpoint_auth_methods_supported", []string{"private_key_jwt"})
		_, err := mcpsignin.NewClients(app, fixedKey{pub: gk.Public()}).Enter(ctx, org, audit.User(admin), admin, mcpsignin.ClientInput{
			Issuer: as.issuer, ClientID: "koinon-entered", AuthMethod: mcpsignin.AuthPrivateKeyJWT, AssertionAudience: audience,
		})
		Expect(err).NotTo(HaveOccurred())
	}

	// ADR 0097, amendment of 2026-12-17, item 6: the forget of a lost gateway key clears the secret of an admin-entered
	// client and sets secret_lost_at. A start at that issuer names the cause and registers nothing.
	It("refuses a start whose admin-entered client lost its secret with a lost gateway key (#1829)", func(ctx SpecContext) {
		as.set("client_id_metadata_document_supported", nil)
		cl, err := mcpsignin.NewClients(app, fixedKey{pub: gk.Public()}).Enter(ctx, org, audit.User(admin), admin, mcpsignin.ClientInput{
			Issuer: as.issuer, ClientID: "koinon-entered", ClientSecret: "koinon_test_not-a-real-client-secret",
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = owner.Exec(ctx, `UPDATE mcp_oauth_clients SET client_secret = NULL, secret_lost_at = now() WHERE org_id = $1 AND id = $2`, org, cl.ID)
		Expect(err).NotTo(HaveOccurred())
		_, err = mcpsignin.NewFlows(flowCfg).Start(ctx, org, admin, serverID)
		Expect(err).To(MatchError(mcpsignin.ErrClientSecretLost))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE org_id = $1`, org)).To(BeZero(), "no flow stays")
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1 AND source = 'dcr'`, org)).To(BeZero(), "nothing registers")
	})

	It("signs in, refreshes and revokes with private_key_jwt, with a new assertion for each request", func(ctx SpecContext) {
		enterKeyClient(ctx, "")
		id := signedIn(ctx)
		jtis := map[any]bool{}
		check := func(form url.Values) {
			GinkgoHelper()
			Expect(form.Get("client_id")).To(Equal("koinon-entered"))
			hdr, claims := assertionOf(form)
			Expect(hdr).To(HaveKeyWithValue("typ", "client-authentication+jwt"))
			Expect(hdr).To(HaveKeyWithValue("alg", "ES256"))
			Expect(claims).To(HaveKeyWithValue("iss", "koinon-entered"))
			Expect(claims).To(HaveKeyWithValue("sub", "koinon-entered"))
			Expect(claims).To(HaveKeyWithValue("aud", as.issuer), "the issuer, one string")
			Expect(jtis).NotTo(HaveKey(claims["jti"]), "a new assertion for each request")
			jtis[claims["jti"]] = true
		}
		reqs := as.tokenRequests()
		Expect(reqs).To(HaveLen(1))
		check(reqs[0])
		as.mu.Lock()
		Expect(as.tokenAuth[0]).To(BeEmpty(), "no Authorization header")
		as.mu.Unlock()

		By("the refresh")
		_, err := owner.Exec(ctx, `UPDATE mcp_sign_ins SET expires_at = now() - interval '1 minute' WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())
		roots := x509.NewCertPool()
		roots.AddCert(as.h.srv.Certificate())
		d, err := mcpsignin.NewDelivery(mcpsignin.DeliveryConfig{
			DB: gw, Keys: secretstore.NewRecipientKeyring(gk), Recipient: fixedKey{pub: gk.Public()}, AssertionKeys: assertion,
			Policy: catalog.URLPolicy{AllowedHosts: []string{as.h.hostport()}}, TLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			Holder: "copy-a", Log: slog.New(slog.NewTextHandler(gwLogs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		tok, err := d.Token(ctx, org.String(), serverID, serverURL)
		Expect(err).NotTo(HaveOccurred())
		Expect(tok.Access).To(Equal(accessToken + "-refreshed"))
		reqs = as.tokenRequests()
		Expect(reqs).To(HaveLen(2))
		Expect(reqs[1].Get("grant_type")).To(Equal("refresh_token"))
		check(reqs[1])

		By("the revocation")
		r, err := flows.Revoke(ctx, org, audit.User(admin), id.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Confirmed()).To(BeTrue())
		as.mu.Lock()
		revokes := append([]url.Values(nil), as.revokes...)
		as.mu.Unlock()
		Expect(revokes).To(HaveLen(2))
		for _, f := range revokes {
			check(f)
		}
	})

	It("sends the token endpoint as the audience, with no typ, for a client that an admin set so", func(ctx SpecContext) {
		enterKeyClient(ctx, mcpsignin.AudienceTokenEndpoint)
		signedIn(ctx)
		reqs := as.tokenRequests()
		Expect(reqs).To(HaveLen(1))
		hdr, claims := assertionOf(reqs[0])
		Expect(hdr).NotTo(HaveKey("typ"))
		Expect(claims).To(HaveKeyWithValue("aud", as.issuer+"/token"))
	})

	It("sends no token request for a private_key_jwt client without a current key, or with the token endpoint on another origin", func(ctx SpecContext) {
		enterKeyClient(ctx, mcpsignin.AudienceTokenEndpoint)
		saved := assertion.Current()
		assertion.s.Store(nil)
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("refused"))
		Expect(as.tokenRequests()).To(BeEmpty())
		Expect(apiLogs.String()).To(ContainSubstring("reason=no_client"), "the cause is Koinon's key, not the AS")
		Expect(apiLogs.String()).NotTo(ContainSubstring("reason=authorization_server"))

		assertion.s.Store(saved)
		as.set("token_endpoint", "https://koinon-test-other.invalid/token")
		q, err = start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("refused"))
		Expect(as.tokenRequests()).To(BeEmpty())
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero())
		Expect(apiLogs.String()).NotTo(ContainSubstring("reason=authorization_server"), "the cause is the client setting, not the AS")
	})

	It("sends no refresh or revocation assertion to a server that does not list private_key_jwt any more", func(ctx SpecContext) {
		enterKeyClient(ctx, "")
		id := signedIn(ctx)
		as.set("token_endpoint_auth_methods_supported", []string{"client_secret_basic"})
		_, err := owner.Exec(ctx, `UPDATE mcp_sign_ins SET expires_at = now() - interval '1 minute' WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())
		roots := x509.NewCertPool()
		roots.AddCert(as.h.srv.Certificate())
		d, err := mcpsignin.NewDelivery(mcpsignin.DeliveryConfig{
			DB: gw, Keys: secretstore.NewRecipientKeyring(gk), Recipient: fixedKey{pub: gk.Public()}, AssertionKeys: assertion,
			Policy: catalog.URLPolicy{AllowedHosts: []string{as.h.hostport()}}, TLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			Holder: "copy-a", Log: slog.New(slog.NewTextHandler(gwLogs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = d.Token(ctx, org.String(), serverID, serverURL)
		Expect(err).To(HaveOccurred())
		Expect(as.tokenRequests()).To(HaveLen(1), "only the token request of the sign-in")

		r, err := flows.Revoke(ctx, org, audit.User(admin), id.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Result).To(Equal(signinroute.RevokeUnreachable))
		Expect(revokedTokens()).To(BeEmpty())
	})

	It("does not start a private_key_jwt sign-in at a server whose signing algorithms do not include ES256", func(ctx SpecContext) {
		enterKeyClient(ctx, "")
		as.set("token_endpoint_auth_signing_alg_values_supported", []string{"RS256"})
		_, err := start(ctx)
		Expect(err).To(MatchError(mcpsignin.ErrAssertionAlg), "the message names the cause")
		Expect(as.tokenRequests()).To(BeEmpty())
	})

	// #1931: an admin-entered client with an RSA key, at a server that takes an uploaded key (Auth0, Entra ID).
	It("signs in, refreshes and revokes with an RSA key: PS256 by default, RS256 when the server lists RS256 and not PS256, the certificate named by x5t#S256", func(ctx SpecContext) {
		keys := map[string]*rsa.PublicKey{}
		certs := map[string][]byte{}
		for _, alg := range []string{jws.AlgPS256, jws.AlgRS256} {
			k, err := rsa.GenerateKey(rand.Reader, 2048)
			Expect(err).NotTo(HaveOccurred())
			tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
			der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
			Expect(err).NotTo(HaveOccurred())
			s, err := jws.NewRSAClientAssertionSigner(k, alg, der)
			Expect(err).NotTo(HaveOccurred())
			assertion.rsa.Store(alg, s)
			keys[alg], certs[alg] = &k.PublicKey, der
		}
		as.set("client_id_metadata_document_supported", nil)
		as.set("token_endpoint_auth_methods_supported", []string{"private_key_jwt"})
		cl, err := mcpsignin.NewClients(app, fixedKey{pub: gk.Public()}).Enter(ctx, org, audit.User(admin), admin, mcpsignin.ClientInput{
			Issuer: as.issuer, ClientID: "koinon-rsa", AuthMethod: mcpsignin.AuthPrivateKeyJWT, AssertionAudience: mcpsignin.AudienceTokenEndpoint,
			AssertionKey: mcpsignin.AssertionKeyRSA,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(cl.AssertionKey).To(Equal(mcpsignin.AssertionKeyRSA))
		check := func(form url.Values, alg string) {
			GinkgoHelper()
			Expect(form.Get("client_id")).To(Equal("koinon-rsa"))
			parsed, err := gojose.ParseSignedCompact(form.Get("client_assertion"), []gojose.SignatureAlgorithm{gojose.SignatureAlgorithm(alg)})
			Expect(err).NotTo(HaveOccurred(), "signed with "+alg+" only")
			_, err = parsed.Verify(keys[alg])
			Expect(err).NotTo(HaveOccurred())
			sum := sha256.Sum256(certs[alg])
			Expect(parsed.Signatures[0].Protected.ExtraHeaders).To(HaveKeyWithValue(gojose.HeaderKey("x5t#S256"), base64.RawURLEncoding.EncodeToString(sum[:])))
		}

		By("a server that lists no signing algorithm: PS256")
		signedIn(ctx)
		reqs := as.tokenRequests()
		Expect(reqs).To(HaveLen(1))
		check(reqs[0], jws.AlgPS256)

		By("a server that lists RS256 and not PS256: RS256")
		as.set("token_endpoint_auth_signing_alg_values_supported", []string{"RS256", "ES256"})
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(callback("admin", answer(q))).To(Equal("signed_in"))
		reqs = as.tokenRequests()
		Expect(reqs).To(HaveLen(2))
		check(reqs[1], jws.AlgRS256)

		By("the refresh signs with the RSA key of the client")
		_, err = owner.Exec(ctx, `UPDATE mcp_sign_ins SET expires_at = now() - interval '1 minute' WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())
		roots := x509.NewCertPool()
		roots.AddCert(as.h.srv.Certificate())
		d, err := mcpsignin.NewDelivery(mcpsignin.DeliveryConfig{
			DB: gw, Keys: secretstore.NewRecipientKeyring(gk), Recipient: fixedKey{pub: gk.Public()}, AssertionKeys: assertion,
			Policy: catalog.URLPolicy{AllowedHosts: []string{as.h.hostport()}}, TLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			Holder: "copy-a", Log: slog.New(slog.NewTextHandler(gwLogs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		tok, err := d.Token(ctx, org.String(), serverID, serverURL)
		Expect(err).NotTo(HaveOccurred())
		Expect(tok.Access).To(Equal(accessToken + "-refreshed"))
		reqs = as.tokenRequests()
		Expect(reqs).To(HaveLen(3))
		Expect(reqs[2].Get("grant_type")).To(Equal("refresh_token"))
		check(reqs[2], jws.AlgRS256)

		By("the delete of the server revokes each token with the RSA key of the client")
		r, ok, err := flows.RevokeServer(ctx, org, audit.User(admin), serverID)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(r.Confirmed()).To(BeTrue())
		as.mu.Lock()
		revokes := append([]url.Values(nil), as.revokes...)
		as.mu.Unlock()
		Expect(revokes).To(HaveLen(2))
		for _, f := range revokes {
			check(f, jws.AlgRS256)
		}

		By("a server that lists no RSA algorithm: no sign-in, and the message names the key type")
		as.set("token_endpoint_auth_signing_alg_values_supported", []string{"ES256", "RS384"})
		_, err = start(ctx)
		Expect(err).To(MatchError(mcpsignin.ErrAssertionAlg))
		Expect(err.Error()).To(ContainSubstring("RSA key"))
		Expect(as.tokenRequests()).To(HaveLen(3))
	})

	// #1964: an authorization server that does not have the RSA key of Koinon refuses its client assertions.
	It("names the RSA key by its x5t#S256 in the sign-in result when the token endpoint refuses its client assertion with invalid_client", func(ctx SpecContext) {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
		Expect(err).NotTo(HaveOccurred())
		signer, err := jws.NewRSAClientAssertionSigner(k, jws.AlgPS256, der)
		Expect(err).NotTo(HaveOccurred())
		assertion.rsa.Store(jws.AlgPS256, signer)
		as.set("client_id_metadata_document_supported", nil)
		as.set("token_endpoint_auth_methods_supported", []string{"private_key_jwt"})
		_, err = mcpsignin.NewClients(app, fixedKey{pub: gk.Public()}).Enter(ctx, org, audit.User(admin), admin, mcpsignin.ClientInput{
			Issuer: as.issuer, ClientID: "koinon-rsa-1964", AuthMethod: mcpsignin.AuthPrivateKeyJWT, AssertionKey: mcpsignin.AssertionKeyRSA,
		})
		Expect(err).NotTo(HaveOccurred())

		By("a refresh that the server refuses: the gateway log names the key, as no person waits for a refresh")
		signedIn(ctx)
		as.mu.Lock()
		as.clientRefused = true
		as.mu.Unlock()
		_, err = owner.Exec(ctx, `UPDATE mcp_sign_ins SET expires_at = now() - interval '1 minute' WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())
		roots := x509.NewCertPool()
		roots.AddCert(as.h.srv.Certificate())
		d, err := mcpsignin.NewDelivery(mcpsignin.DeliveryConfig{
			DB: gw, Keys: secretstore.NewRecipientKeyring(gk), Recipient: fixedKey{pub: gk.Public()}, AssertionKeys: assertion,
			Policy: catalog.URLPolicy{AllowedHosts: []string{as.h.hostport()}}, TLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			Holder: "copy-a", Log: slog.New(slog.NewTextHandler(gwLogs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = d.Token(ctx, org.String(), serverID, serverURL)
		Expect(err).To(HaveOccurred())
		Expect(gwLogs.String()).To(ContainSubstring("x5t_s256=" + jws.X5tS256(der)))
		Expect(owner.Exec(ctx, `DELETE FROM mcp_sign_ins WHERE org_id = $1`, org)).Error().NotTo(HaveOccurred())

		By("a sign-in that the server refuses: the result names the key that signed, also when a rotation comes during the request")
		k2, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		der2, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k2.PublicKey, k2)
		Expect(err).NotTo(HaveOccurred())
		rotated, err := jws.NewRSAClientAssertionSigner(k2, jws.AlgPS256, der2)
		Expect(err).NotTo(HaveOccurred())
		as.mu.Lock()
		as.onToken = func() { assertion.rsa.Store(jws.AlgPS256, rotated) }
		as.mu.Unlock()
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		req := httptest.NewRequest(http.MethodGet, mcpsignin.CallbackPath+"?"+answer(q).Encode(), nil)
		req.Header.Set("X-Test-User", "admin")
		rec := httptest.NewRecorder()
		flows.Callback(rec, req)
		loc, err := url.Parse(rec.Header().Get("Location"))
		Expect(err).NotTo(HaveOccurred())
		Expect(loc.Query().Get(mcpsignin.ResultParam)).To(Equal(string(mcpsignin.ResultKeyRefused)))
		Expect(loc.Query().Get(mcpsignin.KeyParam)).To(Equal(jws.X5tS256(der)), "the x5t#S256 of the key that signed, not of the new one")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero())
		as.mu.Lock()
		as.onToken = nil
		as.mu.Unlock()

		By("an EC client that the server refuses gets the result refused, with no key")
		Expect(owner.Exec(ctx, `DELETE FROM mcp_oauth_clients WHERE org_id = $1`, org)).Error().NotTo(HaveOccurred())
		_, err = mcpsignin.NewClients(app, fixedKey{pub: gk.Public()}).Enter(ctx, org, audit.User(admin), admin, mcpsignin.ClientInput{
			Issuer: as.issuer, ClientID: "koinon-ec-1964", AuthMethod: mcpsignin.AuthPrivateKeyJWT,
		})
		Expect(err).NotTo(HaveOccurred())
		q, err = start(ctx)
		Expect(err).NotTo(HaveOccurred())
		req = httptest.NewRequest(http.MethodGet, mcpsignin.CallbackPath+"?"+answer(q).Encode(), nil)
		req.Header.Set("X-Test-User", "admin")
		rec = httptest.NewRecorder()
		flows.Callback(rec, req)
		loc, err = url.Parse(rec.Header().Get("Location"))
		Expect(err).NotTo(HaveOccurred())
		Expect(loc.Query().Get(mcpsignin.ResultParam)).To(Equal(string(mcpsignin.ResultRefused)))
		Expect(loc.Query().Has(mcpsignin.KeyParam)).To(BeFalse())
	})

	It("refuses a DCR answer for private_key_jwt whose signing algorithm is not ES256, and stores no client", func(ctx SpecContext) {
		as.set("client_id_metadata_document_supported", nil)
		as.set("token_endpoint_auth_methods_supported", []string{"private_key_jwt"})
		as.set("registration_endpoint", as.issuer+"/register")
		as.mu.Lock()
		as.registerMethod, as.registerAlg = "private_key_jwt", "RS256"
		as.mu.Unlock()
		_, err := start(ctx)
		Expect(err).To(MatchError(mcpsignin.ErrGatewayRefused))
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(BeZero())
	})

	// The delete of a server revokes its sign-in at the authorization server of the kind e2e (the fake of
	// internal/testing/fakeoauth, which counts every request to its revocation endpoint), through the gateway.
	It("revokes the tokens of a sign-in at the fake authorization server of the e2e when its server is deleted", func(ctx SpecContext) {
		fake := fakeoauth.New("")
		fmux := http.NewServeMux()
		fake.Mount(fmux, "/oauth-mcp")
		fsrv := httptest.NewTLSServer(fmux)
		DeferCleanup(fsrv.Close)
		issuer := fsrv.URL + fakeoauth.IssuerPath
		roots := x509.NewCertPool()
		roots.AddCert(fsrv.Certificate())
		ftls := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		fpolicy := catalog.URLPolicy{AllowedHosts: []string{strings.TrimPrefix(fsrv.URL, "https://")}}

		var fserver, signIn pgtype.UUID
		Expect(owner.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, 'oauth-files', $2) RETURNING id`,
			org, fsrv.URL+"/oauth-mcp").Scan(&fserver)).To(Succeed())
		_, err := owner.Exec(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method)
			VALUES ($1, $2, 'dcr', 'koinon-e2e-client', 'none')`, org, issuer)
		Expect(err).NotTo(HaveOccurred())
		Expect(owner.QueryRow(ctx, `SELECT uuidv7()`).Scan(&signIn)).To(Succeed())
		seal := func(b secretstore.Binding, v string) []byte {
			env, err := secretstore.SealV2(gk.Public(), b, []byte(v))
			Expect(err).NotTo(HaveOccurred())
			raw, err := json.Marshal(env)
			Expect(err).NotTo(HaveOccurred())
			return raw
		}
		_, err = owner.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, id, owner_kind, owner_id, mcp_server_id, issuer, resource, access_token,
			refresh_token, status, client_id) VALUES ($1, $2, 'org', $1, $3, $4, $5, $6, $7, 'active', 'koinon-e2e-client')`,
			org, signIn, fserver, issuer, fsrv.URL+"/oauth-mcp",
			seal(mcpsignin.AccessTokenBinding(org.String(), signIn.String()), "koinon_test_not-a-real-access"),
			seal(mcpsignin.RefreshTokenBinding(org.String(), signIn.String()), "koinon_test_not-a-real-refresh"))
		Expect(err).NotTo(HaveOccurred())

		cfg := gwCfg
		cfg.Policy, cfg.TLS = fpolicy, ftls
		backend, err := mcpsignin.NewGateway(cfg)
		Expect(err).NotTo(HaveOccurred())
		dir := GinkgoT().TempDir()
		const key = "koinon_test_not-a-real-signin-key-00000001"
		keyFile, hashFile := filepath.Join(dir, "token"), filepath.Join(dir, "token.sha256")
		Expect(os.WriteFile(keyFile, []byte(key), 0o600)).To(Succeed())
		Expect(os.WriteFile(hashFile, []byte(gateway.HashKey(key)), 0o600)).To(Succeed())
		h, err := signinroute.NewHandler(signinroute.HandlerConfig{
			KeyHash: func() (string, error) { return signinroute.ReadKeyHash(hashFile) }, Backend: backend,
			Log: slog.New(slog.NewTextHandler(gwLogs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		listener := httptest.NewServer(h)
		DeferCleanup(listener.Close)
		client, err := signinroute.NewClient(signinroute.ClientConfig{URL: listener.URL, KeyFile: keyFile})
		Expect(err).NotTo(HaveOccurred())
		fc := flowCfg
		fc.Policy, fc.TLS, fc.Gateway = fpolicy, ftls, client
		r, ok, err := mcpsignin.NewFlows(fc).RevokeServer(ctx, org, audit.User(admin), fserver.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(r.Result).To(Equal(signinroute.RevokeConfirmed), "the gateway log:\n%s", gwLogs.String())
		st := fakeControl(ctx, fsrv)
		Expect(st.Revocations).To(Equal(2), "the refresh token and the access token")
	})

	// An OAuth client's issuer and client ID belong to one org (ADR 0096, amendment of 2026-12-14 for #1806).
	It("stores no DCR client whose issuer and client ID belong to another org, and ends the sign-in", func(ctx SpecContext) {
		as.set("client_id_metadata_document_supported", nil)
		as.set("registration_endpoint", as.issuer+"/register")
		other, _, _ := pgtest.NewOrg(ctx, owner)
		_, err := owner.Exec(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method)
			VALUES ($1, $2, 'admin', 'koinon-dcr-client', 'none')`, other, as.issuer)
		Expect(err).NotTo(HaveOccurred())
		_, err = start(ctx)
		Expect(err).To(HaveOccurred())
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(BeZero())
		Expect(as.tokenRequests()).To(BeEmpty())
		Expect(gwLogs.String()).To(ContainSubstring("an OAuth client's issuer and client ID belong to one org"))
	})

	It("registers a private_key_jwt client by DCR with the jwks_uri of the install when the server takes no public client", func(ctx SpecContext) {
		as.set("client_id_metadata_document_supported", nil)
		as.set("token_endpoint_auth_methods_supported", []string{"client_secret_basic", "private_key_jwt"})
		as.set("registration_endpoint", as.issuer+"/register")
		as.mu.Lock()
		as.registerMethod = "private_key_jwt"
		as.mu.Unlock()
		signedIn(ctx)
		as.mu.Lock()
		regs := append([]map[string]any(nil), as.registers...)
		as.mu.Unlock()
		Expect(regs).To(HaveLen(1))
		Expect(regs[0]).To(HaveKeyWithValue("token_endpoint_auth_method", "private_key_jwt"), "a key before a shared secret")
		Expect(regs[0]).To(HaveKeyWithValue("jwks_uri", publicURL+mcpsignin.ClientJWKSPath))
		Expect(regs[0]).To(HaveKeyWithValue("token_endpoint_auth_signing_alg", "ES256"))
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1 AND source = 'dcr'
			AND token_endpoint_auth_method = 'private_key_jwt' AND client_secret IS NULL AND assertion_audience = 'issuer'`, org)).To(Equal(1))
		reqs := as.tokenRequests()
		Expect(reqs).To(HaveLen(1))
		Expect(reqs[0].Get("client_id")).To(Equal("koinon-dcr-client"))
		_, claims := assertionOf(reqs[0])
		Expect(claims).To(HaveKeyWithValue("aud", as.issuer))
	})

	It("lets a sign-in that completes during the revocation fail and leave no stored token", func(ctx SpecContext) {
		id := signedIn(ctx)
		q, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		var second string
		var first atomic.Bool
		as.mu.Lock()
		as.suffix = "-second"
		as.onRevoke = func() {
			// The person finishes a new sign-in while the gateway revokes the stored tokens.
			if first.CompareAndSwap(false, true) {
				second, _ = serve("admin", answer(q))
			}
		}
		as.mu.Unlock()
		r, err := flows.Revoke(ctx, org, audit.User(admin), id.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Confirmed()).To(BeTrue())
		Expect(second).To(Equal("revoked"), "the store refuses a revoked sign-in")
		Expect(revokedTokens()).To(ConsistOf(refreshToken, accessToken, refreshToken+"-second", accessToken+"-second"),
			"the gateway revokes the tokens of the new sign-in that it could not store")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero(), "no token is stored")
	})

	// parkedOnServer makes a run of a new agent that is parked on the sign-in of the server (ADR 0096 A3.1), as agentd
	// parks it before the sandbox.
	claimedRun := func(ctx context.Context) (store.Run, store.Task) {
		GinkgoHelper()
		q := store.New(owner)
		agent, err := q.CreateAgent(ctx, store.CreateAgentParams{OrgID: org, DisplayName: "files agent", Harness: "opencode", CreatedBy: admin})
		Expect(err).NotTo(HaveOccurred())
		version, err := q.CreateAgentVersion(ctx, store.CreateAgentVersionParams{OrgID: org, AgentID: agent.ID, Config: []byte(`{"instructions":"help"}`), CreatedBy: admin})
		Expect(err).NotTo(HaveOccurred())
		_, err = q.ActivateAgent(ctx, store.ActivateAgentParams{OrgID: org, ID: agent.ID, VersionID: version.ID, ActivatedBy: admin})
		Expect(err).NotTo(HaveOccurred())
		task, err := q.CreateTask(ctx, store.CreateTaskParams{
			OrgID: org, Title: "read the files", AgentID: agent.ID, CreatedByKind: store.TaskCreatorKindUser, CreatedByUserID: admin,
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = q.CreateRun(ctx, store.CreateRunParams{OrgID: org, AgentID: agent.ID, TaskID: task.ID, MaxWallClockSeconds: 1800})
		Expect(err).NotTo(HaveOccurred())
		claimed, err := q.ClaimNextRun(ctx, store.ClaimNextRunParams{OrgID: org, OwnerID: "agentd-a", LeaseSeconds: 60})
		Expect(err).NotTo(HaveOccurred())
		return claimed, task
	}
	parkedOnServer := func(ctx context.Context) (store.Run, store.Task) {
		GinkgoHelper()
		claimed, task := claimedRun(ctx)
		q := store.New(owner)
		var server pgtype.UUID
		Expect(server.Scan(serverID)).To(Succeed())
		parked, err := q.ParkRunOnSignIn(ctx, store.ParkRunOnSignInParams{
			OrgID: org, ID: claimed.ID, Epoch: claimed.Epoch, McpServerID: server,
			ParkExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = q.SetTaskStateFrom(ctx, store.SetTaskStateFromParams{
			OrgID: org, ID: task.ID, ToState: store.TaskStateInputRequired, FromStates: []string{string(store.TaskStateSubmitted)},
		})
		Expect(err).NotTo(HaveOccurred())
		return parked, task
	}
	runOf := func(ctx context.Context, r store.Run) store.Run {
		GinkgoHelper()
		got, err := store.New(owner).GetRun(ctx, store.GetRunParams{OrgID: org, ID: r.ID})
		Expect(err).NotTo(HaveOccurred())
		return got
	}

	It("resumes the runs parked on the server when a person signs in, and their tasks wait no more (A3.3)", func(ctx SpecContext) {
		r, task := parkedOnServer(ctx)
		Expect(runOf(ctx, r).ReadyAt.Valid).To(BeFalse())
		list, err := flows.List(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(list).To(BeEmpty(), "no sign-in yet")

		signedIn(ctx)
		resumed := runOf(ctx, r)
		Expect(resumed.State).To(Equal(store.RunStateParked), "an owner claims it")
		Expect(resumed.ReadyAt.Valid).To(BeTrue(), "claimable")
		got, err := store.New(owner).GetTask(ctx, store.GetTaskParams{OrgID: org, ID: task.ID})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.State).To(Equal(store.TaskStateWorking))
	})

	It("resumes the runs parked on the server when the server is deleted: nothing they wait for comes back (A3.3)", func(ctx SpecContext) {
		r, _ := parkedOnServer(ctx)
		Expect(mcpservers.New(app, nil).Delete(ctx, org, audit.User(admin), serverID)).To(Succeed())
		resumed := runOf(ctx, r)
		Expect(resumed.ReadyAt.Valid).To(BeTrue())
		Expect(resumed.ParkMcpServerID.Valid).To(BeFalse(), "the delete cleared the server of the park")
	})

	It("resumes in the sweep a run whose server has an active sign-in, when the resume of the sign-in was not written", func(ctx SpecContext) {
		signedIn(ctx)
		r, _ := parkedOnServer(ctx) // parked after the sign-in: its resume did not see the run
		Expect(runOf(ctx, r).ReadyAt.Valid).To(BeFalse())
		_, err := audit.InTx(ctx, app, func(q *store.Queries, b audit.Batch) error {
			_, err := runpark.ResolveUsableServers(ctx, q, b, org)
			return err
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(runOf(ctx, r).ReadyAt.Valid).To(BeTrue())
	})

	It("lets a sign-in that completes while a run parks wait for the park, and then resumes that run (A3.1)", func(ctx SpecContext) {
		signedIn(ctx)
		_, err := owner.Exec(ctx, `UPDATE mcp_sign_ins SET status = 'needs_sign_in' WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())
		r, _ := claimedRun(ctx) // starting: the check before the sandbox parks it below
		_, err = owner.Exec(ctx, `INSERT INTO agent_mcp_servers (org_id, agent_id, server_id) VALUES ($1, $2, $3::uuid)`, org, r.AgentID, serverID)
		Expect(err).NotTo(HaveOccurred())

		// The park reads the sign-ins in its transaction, as runoutcome does under the run lock.
		tx, err := app.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = tx.Rollback(context.Background()) })
		q := store.New(tx)
		waits, err := q.ListUnusableSignInsOfAgent(ctx, store.ListUnusableSignInsOfAgentParams{OrgID: org, AgentID: r.AgentID})
		Expect(err).NotTo(HaveOccurred())
		Expect(waits).To(HaveLen(1))

		q2, err := start(ctx)
		Expect(err).NotTo(HaveOccurred())
		done := make(chan string, 1)
		go func() {
			defer GinkgoRecover()
			done <- callback("admin", answer(q2))
		}()
		Consistently(done, 500*time.Millisecond).ShouldNot(Receive(), "the store of the sign-in waits for the park")

		run := runOf(ctx, r)
		_, err = q.ParkRunOnSignIn(ctx, store.ParkRunOnSignInParams{
			OrgID: org, ID: r.ID, Epoch: run.Epoch, McpServerID: waits[0].McpServerID,
			ParkExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(tx.Commit(ctx)).To(Succeed())

		Eventually(done).WithTimeout(racescale.D(20 * time.Second)).Should(Receive(Equal("signed_in")))
		Expect(runOf(ctx, r).ReadyAt.Valid).To(BeTrue(), "the resume of the sign-in sees the park")
	})

	It("counts the runs that wait for a sign-in of the server, for the admins' Sign in again item", func(ctx SpecContext) {
		signedIn(ctx)
		_, err := owner.Exec(ctx, `UPDATE mcp_sign_ins SET status = 'needs_sign_in' WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())
		parkedOnServer(ctx)
		waits, err := flows.Waits(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(waits).To(ConsistOf(HaveField("Runs", int32(1))))
		Expect(waits[0].ServerID).To(Equal(serverID))

		By("a revoke deletes the sign-in row, and the runs still wait")
		_, err = owner.Exec(ctx, `DELETE FROM mcp_sign_ins WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())
		waits, err = flows.Waits(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(waits).To(HaveLen(1))
	})

	It("flags a sign-in whose signer is no longer a member of the org", func(ctx SpecContext) {
		signedIn(ctx)
		list, err := flows.List(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(list).To(HaveLen(1))
		Expect(list[0].SignerLeft).To(BeFalse())
		// The second admin signed in, then left the org.
		_, err = owner.Exec(ctx, `UPDATE mcp_sign_ins SET signed_in_by = $2 WHERE org_id = $1`, org, otherAdmin)
		Expect(err).NotTo(HaveOccurred())
		list, err = flows.List(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(list[0].SignerLeft).To(BeFalse())
		_, err = owner.Exec(ctx, `DELETE FROM org_memberships WHERE org_id = $1 AND user_id = $2`, org, otherAdmin)
		Expect(err).NotTo(HaveOccurred())
		list, err = flows.List(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(list[0].SignerLeft).To(BeTrue())
	})

	It("revokes every sign-in of the org with revoke all, and goes on after a failed revocation", func(ctx SpecContext) {
		as.mu.Lock()
		as.revokeStatus = http.StatusServiceUnavailable
		as.mu.Unlock()
		signedIn(ctx)
		var other pgtype.UUID
		Expect(owner.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, 'docs', $2) RETURNING id`, org, mcp.url("/docs")).Scan(&other)).To(Succeed())
		_, err := owner.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, status, client_id)
			VALUES ($1, 'org', $1, $2, $3, $4, 'needs_sign_in', 'koinon-test-client')`, org, other, as.issuer, mcp.url("/docs"))
		Expect(err).NotTo(HaveOccurred())
		revs, err := flows.RevokeAll(ctx, org, audit.CLI("keys revoke-sign-ins"))
		Expect(err).NotTo(HaveOccurred())
		Expect(revs).To(HaveLen(2))
		results := []string{revs[0].Result, revs[1].Result}
		Expect(results).To(ConsistOf(signinroute.RevokeErrorResponse, signinroute.RevokeConfirmed),
			"the sign-in with tokens failed at the AS, and the one without a token went on")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE org_id = $1`, org)).To(BeZero())
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.revoke'`, org)).To(Equal(2))
	})
})

var _ = Describe("the authorization URL checks (A7)", func() {
	DescribeTable("refuses a dangerous or unsafe authorization endpoint",
		func(endpoint string) {
			Expect(mcpsignin.CheckAuthorizationURL(endpoint)).To(MatchError(mcpsignin.ErrAuthorizationURL))
		},
		Entry("javascript:", "javascript:alert(1)"),
		Entry("data:", "data:text/html;base64,PHNjcmlwdD4="),
		Entry("file:", "file:///etc/passwd"),
		Entry("vbscript:", "vbscript:msgbox(1)"),
		Entry("http:", "http://as.example.test/authorize"),
		Entry("no host", "https:///authorize"),
		Entry("user information", "https://user@as.example.test/authorize"),
		Entry("a fragment", "https://as.example.test/authorize#x"),
		Entry("not a URL", "https://as.example.test/%zz"),
	)

	It("takes an https endpoint, with a query that it keeps", func() {
		Expect(mcpsignin.CheckAuthorizationURL("https://as.example.test/authorize?tenant=a")).To(Succeed())
	})
})

// failingGateway answers no revocation, as a gateway that cannot be reached.
type failingGateway struct {
	mcpsignin.GatewayCalls
}

func (failingGateway) Revoke(context.Context, signinroute.RevokeRequest) (signinroute.RevokeResponse, error) {
	return signinroute.RevokeResponse{}, errors.New("koinon_test: the gateway cannot be reached")
}

// fakeControl reads the counters of a fake authorization server of internal/testing/fakeoauth.
func fakeControl(ctx context.Context, srv *httptest.Server) fakeoauth.Stats {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+fakeoauth.ControlPath, strings.NewReader(`{}`))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Content-Type", "application/json")
	res, err := srv.Client().Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = res.Body.Close() }()
	var st fakeoauth.Stats
	Expect(json.NewDecoder(res.Body).Decode(&st)).To(Succeed())
	return st
}
