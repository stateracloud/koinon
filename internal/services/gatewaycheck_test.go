// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/connectors"
	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/codehost/providers"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/proberoute"
	connectionv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/connection/v1alpha1"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// gatewayHost is a self-hosted code host on an internal address: the case that the connection test in
// koinon-api passes while git through koinon-gateway fails (issue #1787).
const (
	gatewayHost  = "git.corp.example.test"
	gatewayPort  = 3000
	gatewayCABun = "koinon-test-not-a-real-ca-bundle"
)

// fakeProber is koinon-gateway's probe route: it records each request and gives one answer or error.
type fakeProber struct {
	mu   sync.Mutex
	got  []proberoute.Request
	resp proberoute.Response
	err  error
}

func (f *fakeProber) Probe(_ context.Context, req proberoute.Request) (proberoute.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, req)
	return f.resp, f.err
}

// passingHost is a code-host provider whose own checks pass, at a self-hosted base URL with a CA bundle.
// baseURL replaces the base URL when it is set.
type passingHost struct {
	codehost.Provider
	baseURL string
}

func (passingHost) ID() string                         { return providers.Gitea }
func (passingHost) Validate(codehost.Connection) error { return nil }
func (passingHost) Checks(context.Context, codehost.Connection, *connectors.Type) []codehost.CheckResult {
	return []codehost.CheckResult{{Check: "gitea.server", Step: "server", OK: true, Message: "reached Gitea from koinon-api"}}
}
func (passingHost) Capabilities() codehost.Capabilities { return codehost.Capabilities{} }
func (h passingHost) Describe([]byte) (codehost.Description, error) {
	base := "https://" + gatewayHost + ":3000"
	if h.baseURL != "" {
		base = h.baseURL
	}
	return codehost.Description{Site: codehost.Site{BaseURL: base, CABundle: gatewayCABun}}, nil
}

// openAll opens every envelope to an empty field map: the fake provider reads no field.
type openAll struct{}

func (openAll) Open(secretstore.Binding, secretstore.Envelope) ([]byte, error) {
	return []byte(`{}`), nil
}

func (openAll) Seal(secretstore.Binding, []byte) (secretstore.Envelope, error) {
	return secretstore.Envelope{}, errors.New("koinon-test: not used")
}

var _ = Describe("the connection test through koinon-gateway (issue #1787)", func() {
	var (
		s      *Server
		row    store.Connection
		prober *fakeProber
	)

	BeforeEach(func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		pool := pgtest.StartTemplate(ctx).NewDB(ctx)
		org, user, _ := pgtest.NewOrg(ctx, pool)
		q := store.New(pool)
		var err error
		row, err = q.CreateConnection(ctx, store.CreateConnectionParams{
			OrgID: org, ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, Connector: providers.Gitea, DisplayName: "corp gitea", Config: []byte(`{}`), CreatedBy: user,
		})
		Expect(err).NotTo(HaveOccurred())
		row.SecretEnvelope = []byte(`{}`)
		prober = &fakeProber{}
		s = &Server{
			pool: pool, q: q, log: slog.New(slog.DiscardHandler), keys: openAll{},
			hosts: codehost.NewRegistry(passingHost{}), gatewayProbe: prober,
			// From koinon-api the host resolves to an internal address.
			resolveHost: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("10.20.0.7")}, nil
			},
		}
	})

	test := func(ctx context.Context) (store.Connection, *connectionv1alpha1.CheckResult) {
		GinkgoHelper()
		tested, results, err := s.testConnection(ctx, row, audit.Actor{})
		Expect(err).NotTo(HaveOccurred())
		Expect(results).To(HaveLen(2), "the provider's check, then the gateway check")
		Expect(results[0].GetCheck()).To(Equal("gitea.server"))
		Expect(results[1].GetCheck()).To(Equal(GatewayCheck))
		return tested, results[1]
	}

	It("asks the gateway to probe the connection's host, port and CA bundle", func(ctx SpecContext) {
		prober.resp = proberoute.Response{Reason: string(egress.ReasonReached), Status: 302}
		tested, r := test(ctx)
		Expect(prober.got).To(Equal([]proberoute.Request{{Host: gatewayHost, Port: gatewayPort, CABundle: gatewayCABun}}))
		Expect(tested.Status).To(Equal(store.ConnectionStatusOk))
		Expect(r.GetOk()).To(BeTrue())
		Expect(r.GetWarning()).To(BeFalse())
		Expect(r.GetMessage()).To(ContainSubstring("reached " + gatewayHost + ":3000 (HTTP 302)"))
	})

	It("fails the connection on a connect timeout to an internal address, and names networkPolicy.gatewayEgressTo as the likely cause", func(ctx SpecContext) {
		prober.resp = proberoute.Response{Reason: string(egress.ReasonUpstreamConnectTimeout), Internal: true}
		tested, r := test(ctx)
		Expect(tested.Status).To(Equal(store.ConnectionStatusFailing))
		Expect(r.GetOk()).To(BeFalse())
		Expect(r.GetMessage()).To(And(ContainSubstring("networkPolicy.gatewayEgressTo"), ContainSubstring("likely")))
	})

	It("fails the connection on a URL policy refusal, and names egress.allowedInternalHosts", func(ctx SpecContext) {
		prober.resp = proberoute.Response{Reason: string(egress.ReasonUpstreamPolicy), Internal: true}
		tested, r := test(ctx)
		Expect(tested.Status).To(Equal(store.ConnectionStatusFailing))
		Expect(r.GetOk()).To(BeFalse())
		Expect(r.GetMessage()).To(ContainSubstring("egress.allowedInternalHosts"))
		Expect(r.GetMessage()).NotTo(ContainSubstring("networkPolicy.gatewayEgressTo"))
	})

	It("fails the connection on a refused connection to an internal address, and names both the host and networkPolicy.gatewayEgressTo", func(ctx SpecContext) {
		prober.resp = proberoute.Response{Reason: string(egress.ReasonUpstreamRefused), Internal: true}
		tested, r := test(ctx)
		Expect(tested.Status).To(Equal(store.ConnectionStatusFailing))
		Expect(r.GetMessage()).To(And(ContainSubstring("refused"), ContainSubstring("listens on port 3000"), ContainSubstring("networkPolicy.gatewayEgressTo")))
	})

	It("fails the connection on a TLS failure, and names the connection's CA bundle", func(ctx SpecContext) {
		prober.resp = proberoute.Response{Reason: string(egress.ReasonUpstreamTLS)}
		tested, r := test(ctx)
		Expect(tested.Status).To(Equal(store.ConnectionStatusFailing))
		Expect(r.GetMessage()).To(ContainSubstring("CA bundle"))
	})

	It("fails the connection on a name that does not resolve, with the absolute-name wording", func(ctx SpecContext) {
		prober.resp = proberoute.Response{Reason: string(egress.ReasonUpstreamDNS)}
		tested, r := test(ctx)
		Expect(tested.Status).To(Equal(store.ConnectionStatusFailing))
		Expect(r.GetMessage()).To(ContainSubstring("does not resolve as an absolute name"))
	})

	It("warns and keeps the connection ok on a DNS lookup that did not answer", func(ctx SpecContext) {
		prober.resp = proberoute.Response{Reason: string(egress.ReasonUpstreamDNSTemporary)}
		tested, r := test(ctx)
		Expect(tested.Status).To(Equal(store.ConnectionStatusOk))
		Expect(r.GetOk()).To(BeTrue())
		Expect(r.GetWarning()).To(BeTrue())
	})

	It("warns, and keeps the connection ok, when the gateway is unreachable; for an internal host it names both settings", func(ctx SpecContext) {
		prober.err = &proberoute.UnavailableError{Why: "koinon-gateway did not answer", Err: errors.New("koinon-test: dial refused")}
		tested, r := test(ctx)
		Expect(tested.Status).To(Equal(store.ConnectionStatusOk), "an unreachable gateway is not a failure of the connection")
		Expect(r.GetOk()).To(BeTrue())
		Expect(r.GetWarning()).To(BeTrue())
		Expect(r.GetMessage()).To(And(
			ContainSubstring("koinon-gateway did not answer"), ContainSubstring("resolves to a loopback, link-local, private, shared or metadata address"),
			ContainSubstring("egress.allowedInternalHosts"), ContainSubstring("networkPolicy.gatewayEgressTo")))
		Expect(r.GetMessage()).NotTo(ContainSubstring("koinon-test: dial refused"), "the cause goes to the log, not to the person")
		Expect(r.GetMessage()).NotTo(ContainSubstring("10.20.0.7"), "the warning names the class of the address, as the URL policy does, never the address")

		By("a host that resolves to a public address names no setting")
		s.resolveHost = func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("1.2.3.4")}, nil
		}
		_, r = test(ctx)
		Expect(r.GetWarning()).To(BeTrue())
		Expect(r.GetMessage()).NotTo(ContainSubstring("networkPolicy.gatewayEgressTo"))
	})

	It("fails the connection whose base URL is an IP address, as agents' egress routes take host names only", func(ctx SpecContext) {
		s.hosts = codehost.NewRegistry(passingHost{baseURL: "https://10.20.0.7:3000"})
		tested, r := test(ctx)
		Expect(prober.got).To(BeEmpty(), "the gateway is not asked: it refuses an IP address on every egress route")
		Expect(tested.Status).To(Equal(store.ConnectionStatusFailing))
		Expect(r.GetOk()).To(BeFalse())
		Expect(r.GetWarning()).To(BeFalse())
		Expect(r.GetMessage()).To(And(ContainSubstring("host name"), ContainSubstring("IP address")))
		Expect(r.GetMessage()).NotTo(ContainSubstring("bad_request"))
	})

	It("only warns about a base URL with an IP address when koinon-api has no probe URL: agents may not use the gateway", func(ctx SpecContext) {
		s.hosts = codehost.NewRegistry(passingHost{baseURL: "https://10.20.0.7:3000"})
		s.gatewayProbe = nil
		tested, r := test(ctx)
		Expect(tested.Status).To(Equal(store.ConnectionStatusOk))
		Expect(r.GetOk()).To(BeTrue())
		Expect(r.GetWarning()).To(BeTrue())
		Expect(r.GetMessage()).To(ContainSubstring("no probe URL"))
	})

	It("warns, and keeps the connection ok, when koinon-api has no probe URL", func(ctx SpecContext) {
		s.gatewayProbe = nil
		tested, r := test(ctx)
		Expect(tested.Status).To(Equal(store.ConnectionStatusOk))
		Expect(r.GetWarning()).To(BeTrue())
		Expect(r.GetMessage()).To(And(ContainSubstring("egress.allowedInternalHosts"), ContainSubstring("networkPolicy.gatewayEgressTo")))
	})

	It("keeps the warning in the stored result of the last test", func(ctx SpecContext) {
		prober.err = &proberoute.UnavailableError{Status: 503, Why: "koinon-gateway answered 503 (draining)"}
		tested, _ := test(ctx)
		last := s.connectionProto(tested).GetLastTest()
		Expect(last).To(HaveLen(2))
		Expect(last[1].GetWarning()).To(BeTrue())
		Expect(last[1].GetMessage()).To(ContainSubstring("503 (draining)"))
	})
})
