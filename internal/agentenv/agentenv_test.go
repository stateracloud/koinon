// SPDX-License-Identifier: Apache-2.0

package agentenv_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

var _ = Describe("the request policy", func() {
	ceiling := agentenv.Ceiling{
		Patterns:            []string{"*.corp.example.org", "docs.example.net"},
		UnrestrictedEnabled: true,
		Blocked:             []string{"*.exfil.example.org", "paste.example.com"},
	}
	net := func(ps ...string) agentenv.Request {
		return agentenv.Request{Kind: agentenv.KindNetwork, Patterns: ps}
	}

	It("treats the unrestricted level as custom when the platform did not enable it", func() {
		d := agentenv.Decide(net("example.com"), agentenv.LevelUnrestricted, agentenv.Ceiling{})
		Expect(d.Outcome).To(Equal(agentenv.Ask))
		Expect(d.Reason).To(Equal(agentenv.ReasonOutsideCeiling))
	})

	DescribeTable("decides a network request from the level and the ceiling",
		func(level agentenv.Level, req agentenv.Request, outcome agentenv.Outcome, reason agentenv.Reason) {
			d := agentenv.Decide(req, level, ceiling)
			Expect(d.Outcome).To(Equal(outcome), string(d.Reason)+" "+d.Detail)
			Expect(d.Reason).To(Equal(reason))
		},
		Entry("a preset host at the default level is auto", agentenv.LevelDefault, net("pypi.org"), agentenv.Auto, agentenv.ReasonInLevel),
		Entry("a host outside the list at the default level asks", agentenv.LevelDefault, net("docs.example.net"), agentenv.Ask, agentenv.ReasonOutsideCeiling),
		Entry("a ceiling host at the custom level is auto", agentenv.LevelCustom, net("docs.example.net"), agentenv.Auto, agentenv.ReasonInLevel),
		Entry("a glob under a ceiling glob is auto", agentenv.LevelCustom, net("*.eu.corp.example.org"), agentenv.Auto, agentenv.ReasonInLevel),
		Entry("a host outside the ceiling at the custom level asks", agentenv.LevelCustom, net("example.com"), agentenv.Ask, agentenv.ReasonOutsideCeiling),
		Entry("any named host at the unrestricted level is auto", agentenv.LevelUnrestricted, net("example.com", "*.example.io"), agentenv.Auto, agentenv.ReasonInLevel),
		Entry("* always asks, also unrestricted", agentenv.LevelUnrestricted, net("*"), agentenv.Ask, agentenv.ReasonAllHosts),
		Entry("* always asks at the custom level", agentenv.LevelCustom, net("*"), agentenv.Ask, agentenv.ReasonAllHosts),
		Entry("the off level denies", agentenv.LevelOff, net("pypi.org"), agentenv.Deny, agentenv.ReasonLevelOff),
		Entry("a blocked host is denied at every level", agentenv.LevelUnrestricted, net("paste.example.com"), agentenv.Deny, agentenv.ReasonBlocked),
		Entry("a glob under a blocked glob is denied", agentenv.LevelUnrestricted, net("*.a.exfil.example.org"), agentenv.Deny, agentenv.ReasonBlocked),
		Entry("an IP literal is denied", agentenv.LevelUnrestricted, net("169.254.169.254"), agentenv.Deny, agentenv.ReasonPrivateHost),
		Entry("a cluster name is denied", agentenv.LevelUnrestricted, net("kubernetes.default.svc"), agentenv.Deny, agentenv.ReasonPrivateHost),
		Entry("a name without a dot is denied", agentenv.LevelUnrestricted, net("localhost"), agentenv.Deny, agentenv.ReasonPrivateHost),
		Entry("a glob over a private zone is denied", agentenv.LevelUnrestricted, net("*.cluster.local"), agentenv.Deny, agentenv.ReasonPrivateHost),
		Entry("a bare tld glob is denied", agentenv.LevelUnrestricted, net("*.com"), agentenv.Deny, agentenv.ReasonPrivateHost),
		Entry("a glob inside a label is denied", agentenv.LevelUnrestricted, net("a*.example.org"), agentenv.Deny, agentenv.ReasonBadRequest),
		Entry("a path is denied", agentenv.LevelUnrestricted, net("example.org/x"), agentenv.Deny, agentenv.ReasonBadRequest),
		Entry("no pattern is denied", agentenv.LevelDefault, net(), agentenv.Deny, agentenv.ReasonBadRequest),
		Entry("a write method asks", agentenv.LevelDefault,
			agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"pypi.org"}, Methods: []string{"POST"}}, agentenv.Ask, agentenv.ReasonWriteMethod),
		Entry("GET and HEAD stay auto", agentenv.LevelDefault,
			agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"pypi.org"}, Methods: []string{"GET", "HEAD"}}, agentenv.Auto, agentenv.ReasonInLevel),
	)

	It("denies * when the platform did not enable the unrestricted level", func() {
		d := agentenv.Decide(net("*"), agentenv.LevelUnrestricted, agentenv.Ceiling{})
		Expect(d.Outcome).To(Equal(agentenv.Deny))
		Expect(d.Reason).To(Equal(agentenv.ReasonNotEnabled))
	})

	It("ignores a * in the ceiling: * always asks a human", func() {
		d := agentenv.Decide(net("example.com"), agentenv.LevelCustom, agentenv.Ceiling{Patterns: []string{"*"}})
		Expect(d.Outcome).To(Equal(agentenv.Ask))
	})

	It("is a pure function", func() {
		a := agentenv.Decide(net("pypi.org", "example.com"), agentenv.LevelDefault, ceiling)
		b := agentenv.Decide(net("pypi.org", "example.com"), agentenv.LevelDefault, ceiling)
		Expect(a).To(Equal(b))
	})

	It("lets a deny win over an ask in one request", func() {
		d := agentenv.Decide(net("example.com", "10.0.0.1"), agentenv.LevelDefault, ceiling)
		Expect(d.Outcome).To(Equal(agentenv.Deny))
	})

	DescribeTable("decides the other kinds",
		func(req agentenv.Request, level agentenv.Level, outcome agentenv.Outcome, reason agentenv.Reason) {
			d := agentenv.Decide(req, level, ceiling)
			Expect(d.Outcome).To(Equal(outcome), d.Detail)
			Expect(d.Reason).To(Equal(reason))
		},
		Entry("a preset is auto", agentenv.Request{Kind: agentenv.KindRegistry, Preset: "pypi"}, agentenv.LevelDefault, agentenv.Auto, agentenv.ReasonInLevel),
		Entry("an unknown preset is denied", agentenv.Request{Kind: agentenv.KindRegistry, Preset: "evil"}, agentenv.LevelDefault, agentenv.Deny, agentenv.ReasonUnknownPreset),
		Entry("a preset at the off level is denied", agentenv.Request{Kind: agentenv.KindRegistry, Preset: "pypi"}, agentenv.LevelOff, agentenv.Deny, agentenv.ReasonLevelOff),
		Entry("a tool is auto", agentenv.Request{Kind: agentenv.KindTool, Name: "python", Value: "3.13.1"}, agentenv.LevelDefault, agentenv.Auto, agentenv.ReasonInLevel),
		Entry("a tool with a bad name is denied", agentenv.Request{Kind: agentenv.KindTool, Name: "py thon;rm"}, agentenv.LevelDefault, agentenv.Deny, agentenv.ReasonBadRequest),
		Entry("a plain env var is auto", agentenv.Request{Kind: agentenv.KindEnvVar, Name: "PIP_INDEX_STRATEGY", Value: "first-index"}, agentenv.LevelDefault, agentenv.Auto, agentenv.ReasonInLevel),
		Entry("a secret-like name is denied", agentenv.Request{Kind: agentenv.KindEnvVar, Name: "GITHUB_TOKEN", Value: "x"}, agentenv.LevelDefault, agentenv.Deny, agentenv.ReasonSecretLooking),
		Entry("a credential-shaped value is denied", agentenv.Request{Kind: agentenv.KindEnvVar, Name: "X", Value: "ghp_abcdefghijklmnopqrstuvwxyz0123"}, agentenv.LevelDefault, agentenv.Deny, agentenv.ReasonSecretLooking),
		Entry("a proxy variable is reserved", agentenv.Request{Kind: agentenv.KindEnvVar, Name: "https_proxy", Value: "http://x"}, agentenv.LevelDefault, agentenv.Deny, agentenv.ReasonReservedEnvName),
		Entry("PATH is reserved", agentenv.Request{Kind: agentenv.KindEnvVar, Name: "PATH", Value: "/x"}, agentenv.LevelDefault, agentenv.Deny, agentenv.ReasonReservedEnvName),
		Entry("a setup step is auto", agentenv.Request{Kind: agentenv.KindSetupStep, Command: "mise install --locked"}, agentenv.LevelDefault, agentenv.Auto, agentenv.ReasonInLevel),
		Entry("a setup step with a credential is denied", agentenv.Request{Kind: agentenv.KindSetupStep, Command: "git clone https://u:hunter2@example.org/r.git"}, agentenv.LevelDefault, agentenv.Deny, agentenv.ReasonSecretLooking),
		Entry("an empty setup step is denied", agentenv.Request{Kind: agentenv.KindSetupStep, Command: "  "}, agentenv.LevelDefault, agentenv.Deny, agentenv.ReasonBadRequest),
		Entry("an unknown kind is denied", agentenv.Request{Kind: "credential_route"}, agentenv.LevelUnrestricted, agentenv.Deny, agentenv.ReasonBadRequest),
	)

	It("never puts a refused secret value into the detail", func() {
		d := agentenv.Decide(agentenv.Request{Kind: agentenv.KindEnvVar, Name: "API_TOKEN", Value: "koinon_test_not-a-real-token"}, agentenv.LevelDefault, ceiling)
		Expect(d.Detail).NotTo(ContainSubstring("not-a-real-token"))
	})

	It("keeps every preset narrow: exact hosts that pass the route rules", func() {
		for name, hosts := range agentenv.Presets {
			for _, h := range hosts {
				Expect(agentenv.Decide(net(h), agentenv.LevelDefault, agentenv.Ceiling{}).Outcome).To(Equal(agentenv.Auto), name+" "+h)
			}
		}
	})
})

var _ = Describe("the routes of a spec", func() {
	ref := gateway.AgentRef{Org: "acme", Name: "researcher"}

	It("makes one agent route per pattern, read-only, with no credential", func() {
		rs, err := agentenv.Routes(ref, []agentenv.Pattern{{Host: "*"}, {Host: "pypi.org"}, {Host: "*.example.org", Methods: []string{"POST"}}}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(rs).To(HaveLen(3))
		Expect(rs[0].HostPattern).To(Equal("*"))
		Expect(rs[1].Host).To(Equal("pypi.org"))
		Expect(rs[0].Methods).To(Equal([]string{"GET", "HEAD"}))
		Expect(rs[2].Methods).To(Equal([]string{"GET", "HEAD", "POST"}))
		for _, r := range rs {
			Expect(r.Credential).To(BeEmpty())
			Expect(r.Org).To(Equal("acme"))
			Expect(r.Agent).To(Equal("researcher"))
			Expect(r.Name).To(HavePrefix(agentenv.RoutePrefix(ref)))
		}
		_, err = route.Compile(rs)
		Expect(err).NotTo(HaveOccurred())
	})

	It("fails closed on a row that the policy never saw", func() {
		for _, h := range []string{"10.0.0.1", "*.com", "a*.example.org", "localhost", ""} {
			rs, err := agentenv.Routes(ref, []agentenv.Pattern{{Host: "pypi.org"}, {Host: h}}, nil)
			Expect(err).To(HaveOccurred(), h)
			Expect(rs).To(BeNil())
		}
	})

	It("refuses an incomplete agent ref", func() {
		_, err := agentenv.Routes(gateway.AgentRef{}, nil, nil)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("CeilingFromConfig", func() {
	It("reads lists of exact hosts and suffix globs, sorted and without duplicates", func() {
		c, err := agentenv.CeilingFromConfig([]string{"*.Example.org", "docs.example.net", "docs.example.net", " "}, []string{"paste.example.com"}, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Patterns).To(Equal([]string{"*.example.org", "docs.example.net"}))
		Expect(c.Blocked).To(Equal([]string{"paste.example.com"}))
		Expect(c.UnrestrictedEnabled).To(BeTrue())
	})
	It("accepts an empty config: no extra host, the presets still count", func() {
		c, err := agentenv.CeilingFromConfig(nil, nil, false, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Patterns).To(BeEmpty())
	})
	DescribeTable("refuses a bad entry, so a typo never widens the ceiling",
		func(allowed, blocked []string) {
			_, err := agentenv.CeilingFromConfig(allowed, blocked, false, false)
			Expect(err).To(HaveOccurred())
		},
		Entry("star in the allowed list", []string{"*"}, nil),
		Entry("a path", []string{"example.org/x"}, nil),
		Entry("an IP literal", []string{"10.0.0.1"}, nil),
		Entry("a bare TLD glob", []string{"*.com"}, nil),
		Entry("a bad blocked entry", nil, []string{"exa mple.org"}),
		Entry("a public suffix glob in the allowed list", []string{"*.github.io"}, nil),
	)
})

var _ = Describe("wide patterns", func() {
	blocked := agentenv.Ceiling{Patterns: []string{"*.example.com"}, UnrestrictedEnabled: true, Blocked: []string{"bad.example.com", "*.exfil.example.org"}}
	net := func(ps ...string) agentenv.Request { return agentenv.Request{Kind: agentenv.KindNetwork, Patterns: ps} }

	DescribeTable("a pattern wider than a block list entry asks a human at every level that has patterns, and the off level denies",
		func(p string, level agentenv.Level, outcome agentenv.Outcome, reason agentenv.Reason) {
			d := agentenv.Decide(net(p), level, blocked)
			Expect(d.Outcome).To(Equal(outcome), string(d.Reason))
			Expect(d.Reason).To(Equal(reason))
		},
		Entry("*.example.com vs bad.example.com, default", "*.example.com", agentenv.LevelDefault, agentenv.Ask, agentenv.ReasonCoversBlocked),
		Entry("*.example.com vs bad.example.com, custom (inside the ceiling)", "*.example.com", agentenv.LevelCustom, agentenv.Ask, agentenv.ReasonCoversBlocked),
		Entry("*.example.com vs bad.example.com, unrestricted", "*.example.com", agentenv.LevelUnrestricted, agentenv.Ask, agentenv.ReasonCoversBlocked),
		Entry("*.example.com vs bad.example.com, off", "*.example.com", agentenv.LevelOff, agentenv.Deny, agentenv.ReasonLevelOff),
		Entry("a glob over a blocked glob", "*.example.org", agentenv.LevelUnrestricted, agentenv.Ask, agentenv.ReasonCoversBlocked),
		Entry("* vs a blocked host, default", "*", agentenv.LevelDefault, agentenv.Ask, agentenv.ReasonAllHosts),
		Entry("* vs a blocked host, custom", "*", agentenv.LevelCustom, agentenv.Ask, agentenv.ReasonAllHosts),
		Entry("* vs a blocked host, unrestricted", "*", agentenv.LevelUnrestricted, agentenv.Ask, agentenv.ReasonAllHosts),
		Entry("* vs a blocked host, off", "*", agentenv.LevelOff, agentenv.Deny, agentenv.ReasonLevelOff),
		Entry("a sibling glob is not wider", "*.good.example.com", agentenv.LevelUnrestricted, agentenv.Auto, agentenv.ReasonInLevel),
		Entry("the blocked host itself is denied", "bad.example.com", agentenv.LevelUnrestricted, agentenv.Deny, agentenv.ReasonBlocked),
	)

	DescribeTable("a glob over a public suffix asks like *, also at the unrestricted level",
		func(p string) {
			Expect(agentenv.PublicSuffixGlob(p)).To(BeTrue())
			for _, level := range []agentenv.Level{agentenv.LevelDefault, agentenv.LevelCustom, agentenv.LevelUnrestricted} {
				d := agentenv.Decide(net(p), level, agentenv.Ceiling{UnrestrictedEnabled: true, Patterns: []string{p}})
				Expect(d.Outcome).To(Equal(agentenv.Ask), string(level))
				Expect(d.Reason).To(Equal(agentenv.ReasonPublicSuffix), string(level))
			}
			Expect(agentenv.Decide(net(p), agentenv.LevelOff, agentenv.Ceiling{}).Outcome).To(Equal(agentenv.Deny))
		},
		Entry("an ICANN suffix", "*.co.uk"),
		Entry("a private suffix", "*.github.io"),
		Entry("a cloud parent", "*.amazonaws.com"),
		Entry("a region under a cloud parent", "*.us-east-1.amazonaws.com"),
		Entry("a wildcard rule of the list", "*.compute.amazonaws.com"),
		Entry("a hosting suffix", "*.githubusercontent.com"),
	)

	DescribeTable("a glob inside one owner's names is not a public suffix glob",
		func(p string) { Expect(agentenv.PublicSuffixGlob(p)).To(BeFalse()) },
		Entry("a registrable domain", "*.example.com"),
		Entry("one tenant of a private suffix", "*.acme.github.io"),
		Entry("one bucket", "*.my-bucket.s3.amazonaws.com"),
		Entry("an exact host", "pypi.org"),
		Entry("star", "*"),
	)

	It("denies env_var and setup_step at the off level", func() {
		for _, req := range []agentenv.Request{
			{Kind: agentenv.KindEnvVar, Name: "PIP_INDEX_STRATEGY", Value: "first-index"},
			{Kind: agentenv.KindSetupStep, Command: "make deps"},
		} {
			d := agentenv.Decide(req, agentenv.LevelOff, agentenv.Ceiling{})
			Expect(d.Outcome).To(Equal(agentenv.Deny), string(req.Kind))
			Expect(d.Reason).To(Equal(agentenv.ReasonLevelOff))
		}
	})

	It("gives an agent with a glob a block route per block list entry, and none without a glob", func() {
		ref := gateway.AgentRef{Org: "acme", Name: "researcher"}
		rs, err := agentenv.Routes(ref, []agentenv.Pattern{{Host: "*"}}, blocked.Blocked)
		Expect(err).NotTo(HaveOccurred())
		Expect(rs).To(HaveLen(3))
		Expect(rs[1].Block).To(BeTrue())
		Expect(rs[1].Host).To(Equal("bad.example.com"))
		Expect(rs[2].HostPattern).To(Equal("*.exfil.example.org"))
		rs, err = agentenv.Routes(ref, []agentenv.Pattern{{Host: "pypi.org"}}, blocked.Blocked)
		Expect(err).NotTo(HaveOccurred())
		Expect(rs).To(HaveLen(1))
	})
})

var _ = Describe("an install with no egress listener", func() {
	off := agentenv.Ceiling{UnrestrictedEnabled: true, NoEgressListener: true}

	// A network or registry entry opens a host only through the egress listener (ADR 0120). Without it the
	// entry would read "applied" and open nothing, so the policy refuses at every level, with a reason that
	// names the cause.
	DescribeTable("refuses what needs the listener, and names the cause",
		func(req agentenv.Request, level agentenv.Level) {
			d := agentenv.Decide(req, level, off)
			Expect(d.Outcome).To(Equal(agentenv.Deny))
			Expect(d.Reason).To(Equal(agentenv.ReasonNoEgressListener))
			Expect(d.Detail).To(ContainSubstring("no egress listener"))
		},
		Entry("a registry preset on the default level", agentenv.Request{Kind: agentenv.KindRegistry, Preset: "pypi"}, agentenv.LevelDefault),
		Entry("a preset host on the default level", agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"pypi.org"}}, agentenv.LevelDefault),
		Entry("a host a human could approve", agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"example.com"}}, agentenv.LevelCustom),
		Entry("* on the unrestricted level", agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"*"}}, agentenv.LevelUnrestricted),
	)

	It("still decides the kinds that open no host", func() {
		d := agentenv.Decide(agentenv.Request{Kind: agentenv.KindTool, Name: "python", Value: "3.13.1"}, agentenv.LevelDefault, off)
		Expect(d.Outcome).To(Equal(agentenv.Auto))
	})

	It("keeps the off level reason for an agent that has no network", func() {
		d := agentenv.Decide(agentenv.Request{Kind: agentenv.KindRegistry, Preset: "pypi"}, agentenv.LevelOff, off)
		Expect(d.Reason).To(Equal(agentenv.ReasonLevelOff))
	})

	It("reads the setting from the platform config", func() {
		c, err := agentenv.CeilingFromConfig(nil, nil, false, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.NoEgressListener).To(BeTrue())
		c, err = agentenv.CeilingFromConfig(nil, nil, false, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.NoEgressListener).To(BeFalse(), "a listener is assumed unless the chart says it is off")
	})
})
