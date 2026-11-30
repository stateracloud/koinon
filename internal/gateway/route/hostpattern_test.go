// SPDX-License-Identifier: Apache-2.0

package route_test

import (
	"crypto/ed25519"
	"crypto/rand"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

// Host patterns of one agent (ADR 0129): a glob is a match rule inside the gateway, never carries a
// credential, and never beats an exact route.
var _ = Describe("host pattern routes", func() {
	var (
		minter *actortoken.Minter
		ver    *actortoken.Verifier
		alice  = actortoken.Actor{Org: "acme", Agent: "alice", Run: "r1"}
		bob    = actortoken.Actor{Org: "acme", Agent: "bob", Run: "r2"}
	)
	BeforeEach(func() {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		minter, err = actortoken.NewMinter("koinon-test", "k1", priv)
		Expect(err).NotTo(HaveOccurred())
		ver, err = actortoken.NewVerifier("koinon-test", map[string]ed25519.PublicKey{"k1": pub})
		Expect(err).NotTo(HaveOccurred())
	})

	pattern := func(name, p string) route.Route {
		return route.Route{
			Name: "org/acme/agent/alice/" + name, Class: route.ClassRegistry, Org: "acme", Agent: "alice",
			HostPattern: p, Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/"}, AnyQuery: true,
		}
	}
	gate := func(routes ...route.Route) *route.Gate {
		t, err := route.Compile(routes)
		Expect(err).NotTo(HaveOccurred())
		return route.NewGate(ver, t)
	}
	check := func(g *route.Gate, a actortoken.Actor, authority, method, path string) route.Decision {
		tok, err := minter.Mint(a, 0)
		Expect(err).NotTo(HaveOccurred())
		return g.Check(route.Request{Scheme: "https", Token: tok, Authority: authority, Method: method, Path: path})
	}

	DescribeTable("a suffix glob matches one or more labels, never the bare domain",
		func(authority string, allowed bool) {
			d := check(gate(pattern("p", "*.pythonhosted.org")), alice, authority, "GET", "/packages/x.whl")
			Expect(d.Allowed).To(Equal(allowed), string(d.Reason))
			if allowed {
				Expect(d.Route.Host).To(Equal(authority[:len(authority)-len(":443")]), "the decision names the host to dial")
			}
		},
		Entry("one label", "files.pythonhosted.org:443", true),
		Entry("two labels", "a.b.pythonhosted.org:443", true),
		Entry("the bare domain", "pythonhosted.org:443", false),
		Entry("a host that only ends the same", "evilpythonhosted.org:443", false),
		Entry("another domain", "files.pythonhosted.org.evil.test:443", false),
	)

	It("lets * reach any named host, with GET and HEAD only", func() {
		g := gate(pattern("all", "*"))
		Expect(check(g, alice, "news.example.org:443", "GET", "/a").Allowed).To(BeTrue())
		Expect(check(g, alice, "news.example.org:443", "HEAD", "/a").Allowed).To(BeTrue())
		d := check(g, alice, "news.example.org:443", "POST", "/a")
		Expect(d.Allowed).To(BeFalse())
		Expect(d.Reason).To(Equal(route.ReasonMethod))
	})

	It("never lets a pattern reach an IP literal or a name without a dot", func() {
		g := gate(pattern("all", "*"))
		for _, a := range []string{"169.254.169.254:443", "10.0.0.1:443", "[::1]:443", "localhost:443"} {
			Expect(check(g, alice, a, "GET", "/").Allowed).To(BeFalse(), a)
		}
	})

	It("serves the pattern to its agent only, and only on port 443", func() {
		g := gate(pattern("all", "*"))
		Expect(check(g, bob, "news.example.org:443", "GET", "/").Reason).To(Equal(route.ReasonOrgMismatch))
		Expect(check(g, alice, "news.example.org:8443", "GET", "/").Allowed).To(BeFalse())
	})

	It("lets an exact route win over a pattern, so its credential is attached", func() {
		exact := route.Route{
			Name: "org/acme/agent/alice/forge-0", Class: route.ClassForge, Org: "acme", Agent: "alice", Host: "git.example.com",
			Methods: []string{"GET"}, PathPrefixes: []string{"/"}, Credential: "org/acme/agent/alice/codehost",
		}
		// The org route is less specific in scope than the agent pattern, and still wins on the host.
		orgExact := exact
		orgExact.Name, orgExact.Agent = "org/acme/forge-0", ""
		d := check(gate(pattern("all", "*"), orgExact), alice, "git.example.com:443", "GET", "/x")
		Expect(d.Allowed).To(BeTrue(), string(d.Reason))
		Expect(d.Route.Name).To(Equal("org/acme/forge-0"))
		Expect(d.Route.Credential).To(Equal("org/acme/agent/alice/codehost"))
	})

	// The residual of ADR 0129 decision 3: the refusal of an exact route is final.
	It("never lets a pattern reach a request that an exact route of the same host refuses", func() {
		narrow := route.Route{
			Name: "org/acme/registry-0", Class: route.ClassRegistry, Org: "acme", Host: "pypi.org",
			Methods: []string{"GET"}, PathPrefixes: []string{"/simple/"}, AnyQuery: true,
		}
		g := gate(pattern("all", "*"), narrow)
		Expect(check(g, alice, "pypi.org:443", "GET", "/simple/requests/").Allowed).To(BeTrue())
		for _, c := range []struct{ method, path string }{{"GET", "/pypi/requests/json"}, {"HEAD", "/simple/requests/"}} {
			d := check(g, alice, "pypi.org:443", c.method, c.path)
			Expect(d.Allowed).To(BeFalse(), c.method+" "+c.path)
		}
		// Another host stays open to the pattern, and so does the same host for an agent the exact route
		// does not serve.
		Expect(check(g, alice, "example.net:443", "GET", "/").Allowed).To(BeTrue())
		other := narrow
		other.Org = "other"
		g = gate(pattern("all", "*"), other)
		Expect(check(g, alice, "pypi.org:443", "GET", "/pypi/requests/json").Allowed).To(BeTrue())
	})

	It("lets an agent's exact route settle the host as well", func() {
		exact := pattern("exact", "x")
		exact.HostPattern, exact.Host, exact.PathPrefixes = "", "docs.example.org", []string{"/public/"}
		g := gate(pattern("all", "*"), exact)
		Expect(check(g, alice, "docs.example.org:443", "GET", "/private/").Allowed).To(BeFalse())
	})

	It("lets a longer pattern win over a shorter one", func() {
		d := check(gate(pattern("a", "*"), pattern("b", "*.example.org")), alice, "x.example.org:443", "GET", "/")
		Expect(d.Route.Name).To(Equal("org/acme/agent/alice/b"))
	})

	It("lets a deny route win over a pattern", func() {
		deny := route.Route{
			Name: "org/acme/agent/alice/deny-0", Class: route.ClassRegistry, Org: "acme", Agent: "alice", Host: "bad.example.org",
			Methods: []string{"GET"}, Paths: []string{"/**"}, Deny: true,
		}
		d := check(gate(pattern("all", "*"), deny), alice, "bad.example.org:443", "GET", "/x")
		Expect(d.Allowed).To(BeFalse())
		Expect(d.Reason).To(Equal(route.ReasonDenied))
	})

	DescribeTable("Compile refuses a bad pattern route, and the whole set with it",
		func(edit func(r *route.Route)) {
			r := pattern("p", "*.example.org")
			edit(&r)
			_, err := route.Compile([]route.Route{r})
			Expect(err).To(HaveOccurred())
		},
		Entry("a credential", func(r *route.Route) { r.Credential = "org/acme/agent/alice/codehost" }),
		Entry("no agent", func(r *route.Route) { r.Agent = "" }),
		Entry("no org", func(r *route.Route) { r.Org, r.Agent = "", "" }),
		Entry("a host as well", func(r *route.Route) { r.Host = "a.example.org" }),
		Entry("a deny route", func(r *route.Route) { r.Deny, r.PathPrefixes, r.Paths = true, nil, []string{"/**"} }),
		Entry("a port", func(r *route.Route) { r.Port = 8443 }),
		Entry("a bare tld glob", func(r *route.Route) { r.HostPattern = "*.com" }),
		Entry("a glob inside a label", func(r *route.Route) { r.HostPattern = "a*.example.org" }),
		Entry("a double star", func(r *route.Route) { r.HostPattern = "**" }),
		Entry("a middle glob", func(r *route.Route) { r.HostPattern = "a.*.example.org" }),
		Entry("an IP glob", func(r *route.Route) { r.HostPattern = "*.10.0.0.1" }),
		Entry("upper case", func(r *route.Route) { r.HostPattern = "*.Example.org" }),
	)
})
