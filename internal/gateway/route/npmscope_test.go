// SPDX-License-Identifier: Apache-2.0

package route_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/testing/fakeactor"
)

// npm, pnpm and yarn ask the npm registry for the metadata of a scoped package with one escaped slash:
// "/@scope%2fname" (pnpm writes "%2F"). The tarball path has a literal slash.
var _ = Describe("the scoped package names of the npm registry (issue #1996)", func() {
	var (
		minter *fakeactor.Minter
		gate   *route.Gate
		acme   = actortoken.Actor{Org: "acme", Agent: "builder"}
		npm    = route.Route{
			Name: "registry", Class: route.ClassRegistry, Host: route.NPMRegistryHost,
			Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/"},
		}
		mirror = route.Route{
			Name: "mirror", Class: route.ClassRegistry, Host: "npm.example.com",
			Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/"},
		}
		forge = route.Route{
			Name: "acme-forge", Class: route.ClassForge, Org: "acme", Host: "git.example.com",
			Methods: []string{"GET"}, PathPrefixes: []string{"/"},
		}
	)

	check := func(routes []route.Route, authority, path string) route.Decision {
		ver := fakeactor.NewTable()
		minter = ver.Minter()
		table, err := route.Compile(routes)
		Expect(err).NotTo(HaveOccurred())
		gate = route.NewGate(ver, table)
		tok, err := minter.Mint(acme, 0)
		Expect(err).NotTo(HaveOccurred())
		return gate.Check(route.Request{Scheme: "https", Token: tok, Authority: authority, Method: "GET", Path: path})
	}

	DescribeTable("allows the metadata path of a scoped package on the npm registry route",
		func(path string) {
			d := check([]route.Route{npm, forge}, route.NPMRegistryHost, path)
			Expect(d.Allowed).To(BeTrue(), string(d.Reason))
			Expect(d.Route.Name).To(Equal("registry"))
		},
		Entry("npm and yarn", "/@acme%2fleft-pad"),
		Entry("pnpm", "/@acme%2Fleft-pad"),
		Entry("names with a dot, a dash, an underscore and digits", "/@acme-9%2fleft.pad_2"),
	)

	It("matches the route paths on the package name, so a path of the scope covers both forms", func() {
		scoped := route.Route{
			Name: "registry", Class: route.ClassRegistry, Host: route.NPMRegistryHost,
			Methods: []string{"GET"}, PathPrefixes: []string{"/@acme"},
		}
		Expect(check([]route.Route{scoped}, route.NPMRegistryHost, "/@acme%2fleft-pad").Allowed).To(BeTrue())
		Expect(check([]route.Route{scoped}, route.NPMRegistryHost, "/@acme/left-pad/-/left-pad-1.0.0.tgz").Allowed).To(BeTrue())
		d := check([]route.Route{scoped}, route.NPMRegistryHost, "/@other%2fleft-pad")
		Expect(d.Reason).To(Equal(route.ReasonPath))
	})

	It("reads only %2f and %2F as the slash of a scoped name", func() {
		scoped := route.Route{
			Name: "registry", Class: route.ClassRegistry, Host: route.NPMRegistryHost,
			Methods: []string{"GET"}, PathPrefixes: []string{"/@acme"},
		}
		d := check([]route.Route{scoped}, route.NPMRegistryHost, "/@acme%252fleft-pad")
		Expect(d.Reason).To(Equal(route.ReasonPath))
	})

	It("applies a deny route of the package name to the escaped form", func() {
		deny := route.Route{
			Name: "no-acme", Class: route.ClassRegistry, Host: route.NPMRegistryHost,
			Methods: []string{"GET"}, Paths: []string{"/@acme/**"}, Deny: true,
		}
		d := check([]route.Route{npm, deny}, route.NPMRegistryHost, "/@ACME%2Fleft-pad")
		Expect(d.Reason).To(Equal(route.ReasonBadRequest), "the name is lower case")
		d = check([]route.Route{npm, deny}, route.NPMRegistryHost, "/@acme%2fleft-pad")
		Expect(d.Reason).To(Equal(route.ReasonDenied))
	})

	It("serves an agent's host pattern route on the npm registry host and keeps a block route of the host", func() {
		pattern := route.Route{
			Name: "env-0", Class: route.ClassRegistry, Org: "acme", Agent: "builder", HostPattern: "*",
			Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/"}, AnyQuery: true,
		}
		d := check([]route.Route{pattern}, route.NPMRegistryHost, "/@acme%2fleft-pad")
		Expect(d.Allowed).To(BeTrue(), string(d.Reason))
		Expect(d.Route.Host).To(Equal(route.NPMRegistryHost))
		block := route.Route{Name: "env-block-0", Class: route.ClassRegistry, Org: "acme", Agent: "builder", Host: route.NPMRegistryHost, Block: true}
		d = check([]route.Route{pattern, block}, route.NPMRegistryHost, "/@acme%2fleft-pad")
		Expect(d.Reason).To(Equal(route.ReasonDenied))
	})

	DescribeTable("refuses every other escaped slash",
		func(routes []route.Route, authority, path string) {
			d := check(routes, authority, path)
			Expect(d.Allowed).To(BeFalse())
			Expect(d.Reason).To(Equal(route.ReasonBadRequest))
		},
		Entry("on a forge route", []route.Route{forge}, "git.example.com", "/@acme%2fleft-pad"),
		Entry("on another registry route", []route.Route{mirror}, "npm.example.com", "/@acme%2fleft-pad"),
		Entry("on the npm registry host at another port", []route.Route{npm, func() route.Route {
			r := npm
			r.Name, r.Port = "registry-8443", 8443
			return r
		}()}, route.NPMRegistryHost+":8443", "/@acme%2fleft-pad"),
		Entry("after the name", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2fleft-pad/1.0.0"),
		Entry("below the name", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2fleft-pad%2f1.0.0"),
		Entry("without a scope", []route.Route{npm}, route.NPMRegistryHost, "/acme%2fleft-pad"),
		Entry("in a later segment", []route.Route{npm}, route.NPMRegistryHost, "/-/package/@acme%2fleft-pad/dist-tags"),
		Entry("with dot segments", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2f..%2f..%2fx"),
		Entry("with a dot name", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2f.."),
		Entry("with a dot scope", []route.Route{npm}, route.NPMRegistryHost, "/@..%2fleft-pad"),
		Entry("with an empty name", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2f"),
		Entry("with an empty scope", []route.Route{npm}, route.NPMRegistryHost, "/@%2fleft-pad"),
		Entry("with an escaped dot", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2f%2e%2e"),
		Entry("with an escaped at sign", []route.Route{npm}, route.NPMRegistryHost, "/%40acme%2fleft-pad"),
		Entry("with a backslash", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2fleft\\pad"),
		Entry("with an escaped backslash", []route.Route{npm}, route.NPMRegistryHost, "/@acme%5cleft-pad"),
		Entry("with a NUL", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2fleft%00pad"),
		Entry("with a parameter", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2fleft-pad;x"),
		Entry("with two escaped slashes", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2fleft%2fpad"),
		Entry("with mixed escapes", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2Fleft%2fpad"),
		Entry("with a trailing slash", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2fleft-pad/"),
		Entry("with a name that starts with an underscore", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2f_left-pad"),
		Entry("with a scope that starts with an underscore", []route.Route{npm}, route.NPMRegistryHost, "/@_acme%2fleft-pad"),
		Entry("with a name that starts with a dot", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2f.left-pad"),
		Entry("with an upper case name", []route.Route{npm}, route.NPMRegistryHost, "/@acme%2fLeft-pad"),
	)

	DescribeTable("still refuses a non-canonical path on the npm registry route",
		func(path string) {
			d := check([]route.Route{npm}, route.NPMRegistryHost, path)
			Expect(d.Reason).To(Equal(route.ReasonBadRequest))
		},
		Entry("a dot segment", "/@acme/left-pad/../x"),
		Entry("an encoded dot segment", "/@acme/%2e%2e/x"),
		Entry("a backslash", "/@acme\\left-pad"),
		Entry("a double slash", "/@acme//left-pad"),
	)
})
