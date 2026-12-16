// SPDX-License-Identifier: Apache-2.0

package signinroute_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
)

// The caller check of the sign-in listener of koinon-gateway (issue #1798, ADR 0096 amendment of 2026-12-10):
// only a caller with the sign-in key gets past it. The calls behind it come in later slices, so a caller with
// the key gets 501 for now.
var _ = Describe("the sign-in listener (issue #1798)", func() {
	const (
		key      = "koinon_test_not-a-real-signin-key-00000000"
		otherKey = "koinon_test_not-a-real-signin-key-11111111"
		// The egress probe key is another platform key: it opens the probe route only.
		probeKey = "koinon_test_not-a-real-probe-key-0000000000"
		// An actor JWT, as atenet-egress adds it to a sandbox's request. It is never the sign-in key.
		actorJWT = "koinon-test.not-a-real.actor-jwt"
		body     = `{"flow":"koinon-test-flow"}`
	)
	var (
		h        *signinroute.Handler
		srv      *httptest.Server
		keyFile  string
		hashFile string
		logs     *bytes.Buffer
	)

	start := func(held bool) {
		var err error
		h, err = signinroute.NewHandler(signinroute.HandlerConfig{
			KeyHash: func() (string, error) { return signinroute.ReadKeyHash(hashFile) },
			Held:    held,
			Log:     slog.New(slog.NewJSONHandler(logs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		srv = httptest.NewServer(h)
		DeferCleanup(srv.Close)
	}

	BeforeEach(func() {
		dir := GinkgoT().TempDir()
		keyFile = filepath.Join(dir, "token")
		hashFile = filepath.Join(dir, "token.sha256")
		Expect(os.WriteFile(keyFile, []byte(key+"\n"), 0o600)).To(Succeed())
		Expect(os.WriteFile(hashFile, []byte(gateway.HashKey(key)+"\n"), 0o600)).To(Succeed())
		logs = &bytes.Buffer{}
		start(false)
	})

	send := func(ctx context.Context, method, path string, auth []string, body string) (int, string) {
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		for _, a := range auth {
			req.Header.Add("Authorization", a)
		}
		resp, err := srv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode, string(b)
	}
	withKey := []string{"Bearer " + key}

	It("lets a caller with the key past the check on each sign-in call; the calls come in later slices", func(ctx SpecContext) {
		for _, p := range signinroute.Paths() {
			code, out := send(ctx, http.MethodPost, p, withKey, body)
			Expect(code).To(Equal(http.StatusNotImplemented), p)
			Expect(out).To(ContainSubstring(`"reason":"not_implemented"`), p)
		}
	})

	DescribeTable("refuses a caller without the sign-in key with 401, on every path and method",
		func(ctx SpecContext, auth []string) {
			for _, p := range append(signinroute.Paths(), "/", "/no-such-call") {
				for _, m := range []string{http.MethodPost, http.MethodGet} {
					code, out := send(ctx, m, p, auth, body)
					Expect(code).To(Equal(http.StatusUnauthorized), "%s %s", m, p)
					Expect(out).To(ContainSubstring(`"reason":"unauthorized"`))
				}
			}
		},
		Entry("no credential", nil),
		Entry("a wrong key", []string{"Bearer " + otherKey}),
		Entry("the hash as the key", []string{"Bearer " + gateway.HashKey(key)}),
		Entry("the egress probe key", []string{"Bearer " + probeKey}),
		Entry("an actor JWT, as a sandbox or atenet-egress sends it", []string{"Bearer " + actorJWT}),
		Entry("the key without the Bearer scheme", []string{key}),
		Entry("the key twice", []string{"Bearer " + key, "Bearer " + key}),
	)

	It("checks the key before the body: a large body without the key gets 401", func(ctx SpecContext) {
		big := strings.Repeat("A", 4*signinroute.MaxBodyBytes)
		code, _ := send(ctx, http.MethodPost, signinroute.PathRedeem, nil, big)
		Expect(code).To(Equal(http.StatusUnauthorized))
		code, out := send(ctx, http.MethodPost, signinroute.PathRedeem, withKey, big)
		Expect(code).To(Equal(http.StatusRequestEntityTooLarge))
		Expect(out).To(ContainSubstring(`"reason":"too_large"`))
		code, _ = send(ctx, http.MethodPost, signinroute.PathRedeem, withKey, strings.Repeat("A", signinroute.MaxBodyBytes))
		Expect(code).To(Equal(http.StatusNotImplemented), "a body at the limit passes")
	})

	It("takes POST on a known call only, after the key", func(ctx SpecContext) {
		code, _ := send(ctx, http.MethodGet, signinroute.PathRevoke, withKey, "")
		Expect(code).To(Equal(http.StatusMethodNotAllowed))
		code, out := send(ctx, http.MethodPost, "/no-such-call", withKey, body)
		Expect(code).To(Equal(http.StatusNotFound))
		Expect(out).To(ContainSubstring(`"reason":"not_found"`))
	})

	It("refuses every caller when the hash file is gone, and logs why without the key", func(ctx SpecContext) {
		Expect(os.Remove(hashFile)).To(Succeed())
		code, _ := send(ctx, http.MethodPost, signinroute.PathRedeem, nil, body)
		Expect(code).To(Equal(http.StatusUnauthorized))
		Expect(logs.String()).To(BeEmpty(), "a request without a key reads no hash file")
		code, _ = send(ctx, http.MethodPost, signinroute.PathRedeem, withKey, body)
		Expect(code).To(Equal(http.StatusUnauthorized))
		Expect(logs.String()).To(ContainSubstring("every sign-in call is refused"))
		Expect(logs.String()).NotTo(ContainSubstring(key))
	})

	It("answers 503 held to a caller with the key while the install is held, and 401 to any other caller", func(ctx SpecContext) {
		start(true)
		code, out := send(ctx, http.MethodPost, signinroute.PathRedeem, withKey, body)
		Expect(code).To(Equal(http.StatusServiceUnavailable))
		Expect(out).To(ContainSubstring(`"reason":"held"`))
		code, _ = send(ctx, http.MethodPost, signinroute.PathRedeem, []string{"Bearer " + actorJWT}, body)
		Expect(code).To(Equal(http.StatusUnauthorized), "the key comes first, also while held")
	})

	It("answers 503 draining to a caller with the key once the gateway drains, and 401 to any other caller", func(ctx SpecContext) {
		h.Drain()
		code, out := send(ctx, http.MethodPost, signinroute.PathRevoke, withKey, body)
		Expect(code).To(Equal(http.StatusServiceUnavailable))
		Expect(out).To(ContainSubstring(`"reason":"draining"`))
		code, _ = send(ctx, http.MethodPost, signinroute.PathRevoke, nil, body)
		Expect(code).To(Equal(http.StatusUnauthorized), "the key comes first, also while draining")
	})

	It("is never served open", func() {
		_, err := signinroute.NewHandler(signinroute.HandlerConfig{})
		Expect(err).To(MatchError(ContainSubstring("never served open")))
	})

	// The calls behind the check (issue #1799, slice 3b of #237): the code exchange and the registration.
	Describe("with a backend", func() {
		var be *fakeBackend
		BeforeEach(func() {
			be = &fakeBackend{}
			var err error
			h, err = signinroute.NewHandler(signinroute.HandlerConfig{
				KeyHash: func() (string, error) { return signinroute.ReadKeyHash(hashFile) },
				Backend: be,
				Log:     slog.New(slog.NewJSONHandler(logs, nil)),
			})
			Expect(err).NotTo(HaveOccurred())
			srv = httptest.NewServer(h)
			DeferCleanup(srv.Close)
		})

		It("runs the code exchange and the registration of its backend, through the client of koinon-api", func(ctx SpecContext) {
			c, err := signinroute.NewClient(signinroute.ClientConfig{URL: srv.URL, KeyFile: keyFile})
			Expect(err).NotTo(HaveOccurred())
			be.redeem = signinroute.RedeemResponse{SignInID: "018f0000-0000-7000-8000-0000000000aa"}
			got, err := c.Redeem(ctx, signinroute.RedeemRequest{OrgID: "018f0000-0000-7000-8000-0000000000aa", FlowID: "018f0000-0000-7000-8000-000000000001", Code: "koinon_test_code", CodeVerifier: "koinon_test_verifier"})
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(be.redeem))
			Expect(be.redeemIn).To(Equal(signinroute.RedeemRequest{OrgID: "018f0000-0000-7000-8000-0000000000aa", FlowID: "018f0000-0000-7000-8000-000000000001", Code: "koinon_test_code", CodeVerifier: "koinon_test_verifier"}))

			be.register = signinroute.RegisterResponse{ClientID: "koinon-test-client", AuthMethod: "none", Created: true}
			reg, err := c.Register(ctx, signinroute.RegisterRequest{OrgID: "018f0000-0000-7000-8000-000000000002", FlowID: "018f0000-0000-7000-8000-000000000003"})
			Expect(err).NotTo(HaveOccurred())
			Expect(reg).To(Equal(be.register))
			Expect(be.registerIn.OrgID).To(Equal("018f0000-0000-7000-8000-000000000002"))
			Expect(be.registerIn.FlowID).To(Equal("018f0000-0000-7000-8000-000000000003"), "the flow of the start reaches the backend")
		})

		It("answers a refusal of the backend with its status and reason, and any other error with 500 failed, without its text", func(ctx SpecContext) {
			be.err = &signinroute.Refusal{Status: http.StatusGone, Reason: signinroute.ReasonFlowNotFound}
			code, out := send(ctx, http.MethodPost, signinroute.PathRedeem, withKey, `{"flowId":"f","code":"c","codeVerifier":"v"}`)
			Expect(code).To(Equal(http.StatusGone))
			Expect(out).To(ContainSubstring(`"reason":"flow_not_found"`))

			be.err = errors.New("koinon_test_not-a-real-token leaked into an error")
			code, out = send(ctx, http.MethodPost, signinroute.PathRedeem, withKey, `{"flowId":"f","code":"c","codeVerifier":"v"}`)
			Expect(code).To(Equal(http.StatusInternalServerError))
			Expect(out).To(ContainSubstring(`"reason":"failed"`))
			Expect(out+logs.String()).NotTo(ContainSubstring("koinon_test_not-a-real-token"), "the text of an error is not sent or logged")
		})

		It("answers 400 to a body that is not the JSON of the call, and never calls the backend", func(ctx SpecContext) {
			for _, b := range []string{``, `[]`, `{"flowId":1}`, `{"flowId":"f","extra":true}`, `{"flowId":"f"} {}`} {
				code, out := send(ctx, http.MethodPost, signinroute.PathRedeem, withKey, b)
				Expect(code).To(Equal(http.StatusBadRequest), b)
				Expect(out).To(ContainSubstring(`"reason":"bad_request"`), b)
			}
			Expect(be.calls).To(BeZero())
		})

		It("passes a revocation to the backend and answers its result", func(ctx SpecContext) {
			be.revoke = signinroute.RevokeResponse{Result: signinroute.RevokeNoEndpoint}
			code, out := send(ctx, http.MethodPost, signinroute.PathRevoke, withKey, `{"orgId":"o","signInId":"s"}`)
			Expect(code).To(Equal(http.StatusOK))
			Expect(out).To(MatchJSON(`{"result":"no_endpoint"}`))
			Expect(be.revokeIn).To(Equal(signinroute.RevokeRequest{OrgID: "o", SignInID: "s"}))
			code, _ = send(ctx, http.MethodPost, signinroute.PathRevoke, withKey, `{"orgId":"o","signInId":"s","token":"x"}`)
			Expect(code).To(Equal(http.StatusBadRequest), "a field that the call does not have is refused")
		})

		It("passes a deregistration to the backend and answers its result", func(ctx SpecContext) {
			be.dereg = signinroute.DeregisterResponse{Result: signinroute.DeregisterDeleted}
			code, out := send(ctx, http.MethodPost, signinroute.PathDeregister, withKey, `{"orgId":"o","clientRowId":"c"}`)
			Expect(code).To(Equal(http.StatusOK))
			Expect(out).To(MatchJSON(`{"result":"deleted"}`))
			Expect(be.deregIn).To(Equal(signinroute.DeregisterRequest{OrgID: "o", ClientRowID: "c"}))
			code, _ = send(ctx, http.MethodPost, signinroute.PathDeregister, withKey, `{"orgId":"o","clientRowId":"c","token":"x"}`)
			Expect(code).To(Equal(http.StatusBadRequest), "a field that the call does not have is refused")
		})
	})

	Describe("the client of koinon-api", func() {
		It("sends the key from its file on each call", func(ctx SpecContext) {
			c, err := signinroute.NewClient(signinroute.ClientConfig{URL: srv.URL, KeyFile: keyFile})
			Expect(err).NotTo(HaveOccurred())
			err = c.Call(ctx, signinroute.PathRedeem, map[string]string{"flow": "koinon-test-flow"}, nil)
			var ce *signinroute.CallError
			Expect(errors.As(err, &ce)).To(BeTrue())
			Expect(ce.Status).To(Equal(http.StatusNotImplemented), "the key passed the check")
			Expect(ce.Reason).To(Equal(signinroute.ReasonNotImplemented))

			Expect(os.WriteFile(keyFile, []byte(otherKey), 0o600)).To(Succeed())
			err = c.Call(ctx, signinroute.PathRedeem, nil, nil)
			Expect(errors.As(err, &ce)).To(BeTrue())
			Expect(ce.Status).To(Equal(http.StatusUnauthorized), "the client read the new key")
			Expect(err.Error()).NotTo(ContainSubstring(otherKey))
		})

		It("gives a revocation its own, longer time limit", func(ctx SpecContext) {
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(300 * time.Millisecond)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"result":"revoked"}`)
			}))
			DeferCleanup(slow.Close)
			c, err := signinroute.NewClient(signinroute.ClientConfig{URL: slow.URL, KeyFile: keyFile, Timeout: 100 * time.Millisecond, RevokeTimeout: 5 * time.Second})
			Expect(err).NotTo(HaveOccurred())
			out, err := c.Revoke(ctx, signinroute.RevokeRequest{OrgID: "o", SignInID: "s"})
			Expect(err).NotTo(HaveOccurred())
			Expect(out.Result).To(Equal(signinroute.RevokeConfirmed))
			err = c.Call(ctx, signinroute.PathRedeem, nil, nil)
			var ce *signinroute.CallError
			Expect(errors.As(err, &ce)).To(BeTrue())
			Expect(ce.Status).To(BeZero(), "the other calls keep their limit")
		})

		It("sends nothing to a path that is not a sign-in call", func(ctx SpecContext) {
			var hits int
			other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
			DeferCleanup(other.Close)
			c, err := signinroute.NewClient(signinroute.ClientConfig{URL: other.URL, KeyFile: keyFile})
			Expect(err).NotTo(HaveOccurred())
			for _, p := range []string{"/", "/mcp", "/sign-in/other", "/sign-in/redeem/../revoke", "http://other.example.test/sign-in/redeem"} {
				err = c.Call(ctx, p, nil, nil)
				var ce *signinroute.CallError
				Expect(errors.As(err, &ce)).To(BeTrue(), p)
				Expect(ce.Status).To(BeZero(), p)
				Expect(err.Error()).To(ContainSubstring("is not a sign-in call"), p)
			}
			Expect(hits).To(BeZero(), "the key went nowhere")
		})

		It("never follows a redirect with the key", func(ctx SpecContext) {
			var leaked bool
			other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				leaked = r.Header.Get("Authorization") != ""
			}))
			DeferCleanup(other.Close)
			redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
			}))
			DeferCleanup(redirect.Close)
			c, err := signinroute.NewClient(signinroute.ClientConfig{URL: redirect.URL, KeyFile: keyFile})
			Expect(err).NotTo(HaveOccurred())
			err = c.Call(ctx, signinroute.PathRevoke, nil, nil)
			var ce *signinroute.CallError
			Expect(errors.As(err, &ce)).To(BeTrue())
			Expect(ce.Status).To(Equal(http.StatusTemporaryRedirect))
			Expect(leaked).To(BeFalse())
		})

		It("says that the gateway did not answer, without the key", func(ctx SpecContext) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			closed := "http://" + l.Addr().String()
			Expect(l.Close()).To(Succeed())
			c, err := signinroute.NewClient(signinroute.ClientConfig{URL: closed, KeyFile: keyFile})
			Expect(err).NotTo(HaveOccurred())
			err = c.Call(ctx, signinroute.PathRevoke, nil, nil)
			var ce *signinroute.CallError
			Expect(errors.As(err, &ce)).To(BeTrue())
			Expect(ce.Status).To(BeZero())
			Expect(err.Error()).NotTo(ContainSubstring(key))
		})

		It("refuses to start without a usable key file or URL", func() {
			_, err := signinroute.NewClient(signinroute.ClientConfig{URL: srv.URL, KeyFile: filepath.Join(GinkgoT().TempDir(), "none")})
			Expect(err).To(HaveOccurred())
			short := filepath.Join(GinkgoT().TempDir(), "short")
			Expect(os.WriteFile(short, []byte("koinon_test"), 0o600)).To(Succeed())
			_, err = signinroute.NewClient(signinroute.ClientConfig{URL: srv.URL, KeyFile: short})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).NotTo(ContainSubstring("koinon_test\n"))
			_, err = signinroute.NewClient(signinroute.ClientConfig{URL: "ftp://gateway", KeyFile: keyFile})
			Expect(err).To(HaveOccurred())
			_, err = signinroute.NewClient(signinroute.ClientConfig{URL: srv.URL + "/sign-in", KeyFile: keyFile})
			Expect(err).To(MatchError(ContainSubstring("no path")))
		})
	})
})

// fakeBackend records the calls of the listener.
type fakeBackend struct {
	calls      int
	redeemIn   signinroute.RedeemRequest
	registerIn signinroute.RegisterRequest
	revokeIn   signinroute.RevokeRequest
	revoke     signinroute.RevokeResponse
	deregIn    signinroute.DeregisterRequest
	dereg      signinroute.DeregisterResponse
	redeem     signinroute.RedeemResponse
	register   signinroute.RegisterResponse
	err        error
}

func (f *fakeBackend) Redeem(_ context.Context, in signinroute.RedeemRequest) (signinroute.RedeemResponse, error) {
	f.calls++
	f.redeemIn = in
	return f.redeem, f.err
}

func (f *fakeBackend) Revoke(_ context.Context, in signinroute.RevokeRequest) (signinroute.RevokeResponse, error) {
	f.calls++
	f.revokeIn = in
	return f.revoke, f.err
}

func (f *fakeBackend) Deregister(_ context.Context, in signinroute.DeregisterRequest) (signinroute.DeregisterResponse, error) {
	f.calls++
	f.deregIn = in
	return f.dereg, f.err
}

func (f *fakeBackend) Register(_ context.Context, in signinroute.RegisterRequest) (signinroute.RegisterResponse, error) {
	f.calls++
	f.registerIn = in
	return f.register, f.err
}
