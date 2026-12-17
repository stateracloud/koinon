// SPDX-License-Identifier: Apache-2.0

package passportroute_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/gateway/passportroute"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
	"github.com/stateracloud/koinon/internal/passportmint"
	"github.com/stateracloud/koinon/internal/tokenreview"
)

// minter stands in for the token service, whose checks the specs of package passportmint cover. These specs
// cover the call: the pod binding, the request it passes on and how each outcome reaches the gateway.
type minter struct {
	got passportmint.MintRequest
	m   passportmint.Minted
	err error
}

func (f *minter) Mint(_ context.Context, r passportmint.MintRequest) (passportmint.Minted, error) {
	f.got = r
	return f.m, f.err
}

type bearer struct{ base http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer koinon_test_not-a-real-token")
	return b.base.RoundTrip(r)
}

var _ = Describe("GatewayPassportService", func() {
	const (
		podUID = "pod-uid-1"
		copyID = podUID + "-0123456789abcdef"
		org    = "0b9f1a2c-1111-4c2d-8e3f-0000000000b1"
		agent  = "0b9f1a2c-1111-4c2d-8e3f-0000000000a1"
		run    = "0b9f1a2c-1111-4c2d-8e3f-0000000000c1"
		aud    = "https://mcp.example.com/mcp"
		scope  = "0b9f1a2c-1111-4c2d-8e3f-0000000000d1"
	)
	var (
		f       *minter
		client  gatewayv1alpha1connect.GatewayPassportServiceClient
		metrics *passportroute.Metrics
	)
	// serve starts the route behind auth and returns a client for it.
	serve := func(auth func(http.Handler) http.Handler) gatewayv1alpha1connect.GatewayPassportServiceClient {
		GinkgoHelper()
		metrics = passportroute.NewMetrics(nil)
		s, err := passportroute.NewServer(passportroute.ServerConfig{Mint: f, Auth: auth, Metrics: metrics})
		Expect(err).NotTo(HaveOccurred())
		srv := httptest.NewServer(s.Mount()(http.NotFoundHandler()))
		DeferCleanup(srv.Close)
		hc := &http.Client{Transport: bearer{http.DefaultTransport}}
		return gatewayv1alpha1connect.NewGatewayPassportServiceClient(connect.NewClient(connecthttp.NewTransport(hc, srv.URL)))
	}
	BeforeEach(func() {
		f = &minter{}
		// The authentication wrapper of the test sets the identity that podauth.Middleware would set.
		client = serve(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer koinon_test_not-a-real-token" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r.WithContext(podauth.WithIdentity(r.Context(), tokenreview.Identity{PodUID: podUID})))
			})
		})
	})
	request := func() *gwv1.MintRequest {
		return &gwv1.MintRequest{CopyId: copyID, OrgId: org, AgentId: agent, RunId: run, Audience: aud, Scope: "tools/call", ApprovalScopeId: scope, Tool: "create_issue", ApprovalId: "ap-1", ArgsSha256: "ab12"}
	}

	It("returns the payload of the token service and passes the request on as it came", func(ctx SpecContext) {
		f.m = passportmint.Minted{Payload: []byte(`{"jti":"x"}`)}
		res, err := client.Mint(ctx, request())
		Expect(err).NotTo(HaveOccurred())
		Expect(res.GetPayload()).To(Equal([]byte(`{"jti":"x"}`)))
		Expect(res.GetRefusal()).To(Equal(gwv1.MintRefusal_MINT_REFUSAL_UNSPECIFIED))
		Expect(f.got).To(Equal(passportmint.MintRequest{Org: org, Agent: agent, Run: run, Audience: aud, Scope: "tools/call", ApprovalScope: scope, Tool: "create_issue", Approval: "ap-1", ArgsSHA256: "ab12"}))
		Expect(testutil.ToFloat64(metrics.Calls.WithLabelValues("ok"))).To(BeNumerically("==", 1))
	})

	DescribeTable("gives each refusal of the token service as its code, with no payload",
		func(ctx SpecContext, reason string, code gwv1.MintRefusal) {
			f.m = passportmint.Minted{Payload: []byte(`{"never":"sent"}`)}
			f.err = passportmint.Refused(reason)
			res, err := client.Mint(ctx, request())
			Expect(err).NotTo(HaveOccurred())
			Expect(res.GetRefusal()).To(Equal(code))
			Expect(res.GetPayload()).To(BeEmpty())
			Expect(testutil.ToFloat64(metrics.Calls.WithLabelValues("refused"))).To(BeNumerically("==", 1))
			Expect(testutil.ToFloat64(metrics.Refusals.WithLabelValues(reason))).To(BeNumerically("==", 1))
		},
		Entry("agent_archived", passportmint.AgentArchived, gwv1.MintRefusal_MINT_REFUSAL_AGENT_ARCHIVED),
		Entry("agent_paused", passportmint.AgentPaused, gwv1.MintRefusal_MINT_REFUSAL_AGENT_PAUSED),
		Entry("over_budget", passportmint.OverBudget, gwv1.MintRefusal_MINT_REFUSAL_OVER_BUDGET),
		Entry("run_ended", passportmint.RunEnded, gwv1.MintRefusal_MINT_REFUSAL_RUN_ENDED),
		Entry("scope_revoked", passportmint.ScopeRevoked, gwv1.MintRefusal_MINT_REFUSAL_SCOPE_REVOKED),
		Entry("audience_refused", passportmint.AudienceRefused, gwv1.MintRefusal_MINT_REFUSAL_AUDIENCE_REFUSED),
		Entry("approval_refused", passportmint.ApprovalRefused, gwv1.MintRefusal_MINT_REFUSAL_APPROVAL_REFUSED),
	)

	DescribeTable("answers invalid argument for a request the token service cannot take",
		func(ctx SpecContext, err error) {
			f.err = err
			_, got := client.Mint(ctx, request())
			Expect(connect.CodeOf(got)).To(Equal(connect.CodeInvalidArgument))
			Expect(testutil.ToFloat64(metrics.Calls.WithLabelValues("rejected"))).To(BeNumerically("==", 1))
		},
		Entry("no actor of the records", passportmint.ErrInvalidRequest),
		Entry("a scope over 1 KiB", passportmint.ErrScopeTooLong),
	)

	It("answers internal for a refusal that has no code, and gives no payload", func(ctx SpecContext) {
		f.m = passportmint.Minted{Payload: []byte(`{"never":"sent"}`)}
		f.err = passportmint.Refused("not_a_reason")
		_, err := client.Mint(ctx, request())
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
	})

	It("refuses an invalid copy_id before it asks the token service", func(ctx SpecContext) {
		r := request()
		r.CopyId = "bad\x01id"
		_, err := client.Mint(ctx, r)
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		Expect(f.got).To(BeZero())
	})

	It("answers internal for any other failure, and names nothing of it", func(ctx SpecContext) {
		f.err = errors.New("read the run: koinon_test_detail")
		_, err := client.Mint(ctx, request())
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
		Expect(err.Error()).NotTo(ContainSubstring("koinon_test_detail"))
	})

	It("refuses a copy_id of another pod before it asks the token service", func(ctx SpecContext) {
		r := request()
		r.CopyId = "pod-uid-2-0123456789abcdef"
		_, err := client.Mint(ctx, r)
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		Expect(f.got).To(BeZero())
	})

	It("refuses a call that carries no pod identity", func(ctx SpecContext) {
		// A wrapper that lets the call through without an identity: the route itself refuses it.
		c := serve(func(next http.Handler) http.Handler { return next })
		_, err := c.Mint(ctx, request())
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated))
		Expect(f.got).To(BeZero())
	})

	It("sends every call through the authentication wrapper", func(ctx SpecContext) {
		c := serve(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
		})
		_, err := c.Mint(ctx, request())
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied), "the wrapper's own answer, not the route's")
		Expect(f.got).To(BeZero())
	})

	It("is never served open", func() {
		_, err := passportroute.NewServer(passportroute.ServerConfig{Mint: f})
		Expect(err).To(HaveOccurred())
	})
})
