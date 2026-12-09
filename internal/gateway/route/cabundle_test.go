// SPDX-License-Identifier: Apache-2.0

package route_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/route"
)

// The CA bundle of a connection on a route (issue #1786): only an exact-host allow route of an org takes
// one. A host pattern such as "*" must never widen the roots of the gateway for every host.
var _ = Describe("the CA bundle of a route", func() {
	const bundle = "-----BEGIN CERTIFICATE-----\nkoinon-test-not-a-real-cert\n-----END CERTIFICATE-----\n"

	exact := func() route.Route {
		return route.Route{
			Name: "org/acme/agent/alice/forge-0-0", Class: route.ClassForge, Org: "acme", Agent: "alice",
			Host: "git.corp.example.test", Methods: []string{"GET"}, Paths: []string{"/**"}, AnyQuery: true,
			Credential: "org/acme/agent/alice/codehost", CABundle: bundle,
		}
	}

	It("is taken on an exact-host allow route of an org, and kept by the table", func() {
		t, err := route.Compile([]route.Route{exact()})
		Expect(err).NotTo(HaveOccurred())
		Expect(t.Routes()[0].CABundle).To(Equal(bundle))
	})

	DescribeTable("Compile refuses it on any other route, and the whole set with it",
		func(edit func(r *route.Route), msg string) {
			r := exact()
			edit(&r)
			_, err := route.Compile([]route.Route{r})
			Expect(err).To(MatchError(ContainSubstring(msg)))
			Expect(err.Error()).NotTo(ContainSubstring("koinon-test-not-a-real-cert"), "the error never quotes the bundle")
		},
		Entry("a host pattern route", func(r *route.Route) {
			r.Host, r.HostPattern, r.Credential = "", "*.corp.example.test", ""
		}, "a host pattern route carries no CA bundle"),
		Entry("the pattern \"*\"", func(r *route.Route) {
			r.Host, r.HostPattern, r.Credential = "", "*", ""
		}, "a host pattern route carries no CA bundle"),
		Entry("a platform route (no org)", func(r *route.Route) {
			r.Name, r.Org, r.Agent, r.Credential = "forge", "", "", ""
		}, "a platform route (no org) carries no CA bundle"),
		Entry("a deny route", func(r *route.Route) {
			r.Deny, r.Credential, r.AnyQuery = true, "", false
		}, "a deny route has no credential"),
	)

	It("is refused on a block route", func() {
		_, err := route.Compile([]route.Route{{
			Name: "org/acme/agent/alice/block-0", Class: route.ClassRegistry, Org: "acme", Agent: "alice",
			Host: "git.corp.example.test", Block: true, CABundle: bundle,
		}})
		Expect(err).To(MatchError(ContainSubstring("a block route names a host only")))
	})
})
