// SPDX-License-Identifier: Apache-2.0

package catalog_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/catalog"
)

var _ = Describe("URLPolicy for the gateway's egress routes (#1086)", func() {
	// The operator allowed the whole cluster range, so only the name rules keep Koinon's Services out.
	var looked []string
	pol := func() catalog.URLPolicy {
		looked = nil
		return catalog.URLPolicy{
			Namespace: "koinon", AllowedHosts: []string{"10.96.0.0/12"},
			Resolver: func(_ context.Context, h string) ([]netip.Addr, error) {
				looked = append(looked, h)
				return []netip.Addr{netip.MustParseAddr("10.96.0.10")}, nil
			},
		}
	}

	DescribeTable("refuses by name, before any lookup",
		func(ctx SpecContext, addr string) {
			p := pol()
			_, err := p.GatewayDialContext(&net.Dialer{Timeout: 1})(ctx, "tcp", addr)
			var inv *catalog.InvalidError
			Expect(errors.As(err, &inv)).To(BeTrue(), "%v", err)
			Expect(looked).To(BeEmpty())
		},
		Entry("a Service in Koinon's namespace, short", "koinon-api.koinon:443"),
		Entry("a Service in Koinon's namespace, .svc", "koinon-api.koinon.svc:443"),
		Entry("a Service in Koinon's namespace, in full", "koinon-api.koinon.svc.cluster.local:443"),
		Entry("the same with a trailing dot and upper case", "Koinon-API.Koinon.svc.cluster.local.:443"),
		Entry("a Service in Koinon's namespace, another cluster domain", "koinon-api.koinon.svc.corp.k8s:443"),
		Entry("a single label", "koinon-api:443"),
		Entry("a .svc short name", "gitea.dev.svc:443"),
		Entry("localhost", "localhost:443"),
		Entry("a name under localhost", "x.localhost:443"),
		Entry("a numeric host that resolvers read in different ways", "0x7f.1:443"),
	)

	It("does not refuse a public host when the namespace is a top-level domain", func(ctx SpecContext) {
		p := pol()
		p.Namespace = "dev"
		_, err := p.GatewayDialContext(&net.Dialer{Timeout: 1})(ctx, "tcp", "registry.example.dev:443")
		Expect(err).NotTo(MatchError(ContainSubstring("own namespace")))
		Expect(looked).To(Equal([]string{"registry.example.dev."}))
		_, err = p.GatewayDialContext(&net.Dialer{Timeout: 1})(ctx, "tcp", "koinon-api.dev.svc.cluster.local:443")
		Expect(err).To(MatchError(ContainSubstring("own namespace")))
	})

	It("looks a name up once, as an absolute name, so no search domain expands it", func(ctx SpecContext) {
		p := pol()
		_, _ = p.GatewayDialContext(&net.Dialer{Timeout: 1})(ctx, "tcp", "git.corp.example:443")
		Expect(looked).To(Equal([]string{"git.corp.example."}))
	})

	It("still applies the address rules to a name outside the allowed hosts", func(ctx SpecContext) {
		p := catalog.URLPolicy{Namespace: "koinon", Resolver: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		}}
		_, err := p.GatewayDialContext(&net.Dialer{Timeout: 1})(ctx, "tcp", "git.example.com:443")
		Expect(err).To(MatchError(ContainSubstring("egress policy denies")))
	})

	Context("keeps the class of a failed dial and the address class (issue #1785)", func() {
		// The resolver answers per absolute name. No spec sends a packet: a connect seam fails the dial before
		// connect(2), as a timeout or a refusal would.
		answers := map[string][]netip.Addr{
			"denied.example.test.":   {netip.MustParseAddr("169.254.169.254")},
			"internal.example.test.": {netip.MustParseAddr("10.0.0.5")},
			"public.example.test.":   {netip.MustParseAddr("8.8.8.8")},
		}
		lookupErrs := map[string]error{
			"nxdomain.example.test.": &net.DNSError{Err: "no such host", Name: "nxdomain.example.test", IsNotFound: true},
			"servfail.example.test.": &net.DNSError{Err: "server misbehaving", Name: "servfail.example.test", IsTemporary: true},
			// REFUSED, NOTIMP or FORMERR: the Go resolver sets no flag (errServerMisbehaving).
			"refused.example.test.": &net.DNSError{Err: "server misbehaving", Name: "refused.example.test"},
			// The caller canceled the dial during the lookup: the Go resolver wraps the context error.
			"canceled.example.test.": &net.DNSError{Err: "operation was canceled", Name: "canceled.example.test", UnwrapErr: context.Canceled},
		}
		policy := catalog.URLPolicy{
			Namespace: "koinon", AllowedHosts: []string{"10.0.0.0/24"},
			Resolver: func(_ context.Context, h string) ([]netip.Addr, error) {
				if err := lookupErrs[h]; err != nil {
					return nil, err
				}
				return answers[h], nil
			},
		}
		// seam fails every connect with err, after the dialer made the socket and before it connects.
		seam := func(err error) *net.Dialer {
			return &net.Dialer{ControlContext: func(context.Context, string, string, syscall.RawConn) error { return err }}
		}
		dialErr := func(ctx context.Context, d *net.Dialer, addr string) *catalog.DialError {
			_, err := policy.GatewayDialContext(d)(ctx, "tcp", addr)
			var de *catalog.DialError
			ExpectWithOffset(1, errors.As(err, &de)).To(BeTrue(), "a *catalog.DialError in %T: %v", err, err)
			return de
		}

		It("refuses an address by policy as an internal address, and the error stays an *InvalidError", func(ctx SpecContext) {
			de := dialErr(ctx, seam(nil), "denied.example.test:443")
			Expect(de.Failure).To(Equal(catalog.DialPolicy))
			Expect(de.Internal).To(BeTrue())
			Expect(de.Addr).To(Equal(netip.MustParseAddr("169.254.169.254")))
			var inv *catalog.InvalidError
			Expect(errors.As(de, &inv)).To(BeTrue())
			Expect(de).To(MatchError(ContainSubstring("egress policy denies")))
		})

		It("refuses a name by policy before any address", func(ctx SpecContext) {
			de := dialErr(ctx, seam(nil), "koinon-api.koinon.svc:443")
			Expect(de.Failure).To(Equal(catalog.DialPolicy))
			Expect(de.Addr.IsValid()).To(BeFalse())
		})

		It("tells a name that does not exist from a lookup that did not answer", func(ctx SpecContext) {
			de := dialErr(ctx, seam(nil), "nxdomain.example.test:443")
			Expect(de.Failure).To(Equal(catalog.DialLookup))
			Expect(catalog.IsTemporary(de)).To(BeFalse())

			de = dialErr(ctx, seam(nil), "servfail.example.test:443")
			Expect(de.Failure).To(Equal(catalog.DialLookupTemporary))
			Expect(catalog.IsTemporary(de)).To(BeTrue())
		})

		It("gives a server failure that is no answer about the name the temporary class", func(ctx SpecContext) {
			de := dialErr(ctx, seam(nil), "refused.example.test:443")
			Expect(de.Failure).To(Equal(catalog.DialLookupTemporary))
			var dnsErr *net.DNSError
			Expect(errors.As(de, &dnsErr)).To(BeTrue(), "the lookup error stays in the chain: %v", de)
		})

		It("keeps a cancel during the lookup as a cancel, not as a verdict on the name", func(ctx SpecContext) {
			de := dialErr(ctx, seam(nil), "canceled.example.test:443")
			Expect(de.Failure).To(Equal(catalog.DialCanceled))
			Expect(errors.Is(de, context.Canceled)).To(BeTrue(), "%v", de)
			var inv *catalog.InvalidError
			Expect(errors.As(de, &inv)).To(BeFalse(), "a cancel refuses no URL: %v", de)
		})

		It("passes the timeout of a dial on, so net/http reports it (url.Error.Timeout)", func(ctx SpecContext) {
			client := &http.Client{Transport: &http.Transport{DialContext: policy.GatewayDialContext(seam(os.ErrDeadlineExceeded))}}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://internal.example.test/", nil)
			Expect(err).NotTo(HaveOccurred())
			resp, err := client.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			var urlErr *url.Error
			Expect(errors.As(err, &urlErr)).To(BeTrue(), "%v", err)
			Expect(urlErr.Timeout()).To(BeTrue(), "%v", err)
		})

		DescribeTable("keeps the connect error and the class of the address it dialled",
			func(ctx SpecContext, addr string, cause error, ip string, internal bool) {
				de := dialErr(ctx, seam(cause), addr)
				Expect(de.Failure).To(Equal(catalog.DialConnect))
				Expect(de.Addr).To(Equal(netip.MustParseAddr(ip)))
				Expect(de.Internal).To(Equal(internal))
				Expect(errors.Is(de, cause)).To(BeTrue(), "the net.Dialer error stays in the chain: %v", de)
			},
			Entry("a timeout to an allowed internal address", "internal.example.test:443", os.ErrDeadlineExceeded, "10.0.0.5", true),
			Entry("a refusal from a public address", "public.example.test:443", syscall.ECONNREFUSED, "8.8.8.8", false),
		)
	})
})
