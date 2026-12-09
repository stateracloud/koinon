// SPDX-License-Identifier: Apache-2.0

//go:build testing

package agentd_test

import (
	"encoding/json"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentd"
	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
)

// The agent's environment in the sandbox (ADR 0129 decision 7): variables and package manager settings in the
// harness's environment, and a replay that is the same for the same spec.
var _ = Describe("the agent environment in the sandbox", func() {
	const egress = "https://gw.koinon.svc:8443"

	// managers leaves out mise's URL rules and the agent's own egress base and header, which every host
	// pattern adds.
	managers := func(vs []string) []string {
		out := []string{}
		for _, v := range vs {
			if !strings.HasPrefix(v, "MISE_URL_REPLACEMENTS=") && !strings.HasPrefix(v, "KOINON_EGRESS_") {
				out = append(out, v)
			}
		}
		return out
	}

	It("points a package manager at the gateway only for a registry the agent may reach", func() {
		Expect(managers(agentd.PackageEnv(egress, []string{"registry.npmjs.org"}))).To(Equal([]string{
			"npm_config_registry=https://gw.koinon.svc:8443/egress/registry.npmjs.org/",
		}))
		Expect(managers(agentd.PackageEnv(egress, []string{"example.org"}))).To(BeEmpty())
		Expect(agentd.PackageEnv(egress, nil)).To(BeEmpty())
	})

	// pip and uv send the userinfo of the index URL as a Basic header, and the egress layer outside the guest
	// replaces the Authorization header with the actor's token (docs/dev/egress-clients.md). Without the
	// userinfo no header is sent and the gateway answers no_token (401). pip also ignores a plain-http index on
	// a host it does not trust, so PIP_TRUSTED_HOST names the gateway host (host only, no port).
	It("gives the pip and uv index URL the public placeholder as its password, and pip the gateway as a trusted host", func() {
		want := "https://__token__:" + actortoken.Placeholder + "@gw.koinon.svc:8443/egress/pypi.org/simple"
		got := managers(agentd.PackageEnv(egress, []string{"pypi.org"}))
		Expect(got).To(ConsistOf("PIP_INDEX_URL="+want, "UV_DEFAULT_INDEX="+want, "PIP_TRUSTED_HOST=gw.koinon.svc"))
	})

	It("sets no index variable when the egress URL cannot carry the token", func() {
		Expect(managers(agentd.PackageEnv("http://bad host:80", []string{"pypi.org"}))).To(BeEmpty())
	})

	It("sends mise's downloads of every host pattern through the gateway, exact hosts first", func() {
		var got string
		for _, v := range agentd.PackageEnv(egress, []string{"*", "github.com", "*.jdx.dev"}) {
			if r, ok := strings.CutPrefix(v, "MISE_URL_REPLACEMENTS="); ok {
				got = r
			}
		}
		Expect(got).To(HavePrefix(`{"regex:^https://(github\\.com)/":`))
		var rules map[string]string
		Expect(json.Unmarshal([]byte(got), &rules)).To(Succeed())
		Expect(rules).To(HaveLen(3))
		apply := func(u string) string {
			// The keys and values in the order mise reads them: the first rule that changes the URL wins.
			for _, k := range []string{`regex:^https://(github\.com)/`, `regex:^https://((?:[A-Za-z0-9-]+\.)+jdx\.dev)/`, `regex:^https://([^/?#]+)/`} {
				re := regexp.MustCompile(strings.TrimPrefix(k, "regex:"))
				if re.MatchString(u) {
					return re.ReplaceAllString(u, strings.ReplaceAll(rules[k], "$1", "${1}"))
				}
			}
			return u
		}
		Expect(apply("https://github.com/jdx/mise/releases/x.tar.gz")).To(Equal(egress + "/egress/github.com/jdx/mise/releases/x.tar.gz"))
		Expect(apply("https://mise-versions.jdx.dev/node")).To(Equal(egress + "/egress/mise-versions.jdx.dev/node"))
		Expect(apply("https://nodejs.org/dist/v22/x.tar.gz")).To(Equal(egress + "/egress/nodejs.org/dist/v22/x.tar.gz"))
	})

	It("tells the agent which setup step failed and how to go on", func() {
		n := agentd.ReplayNotice("mise install --locked", 1, "no route for this host")
		Expect(n).To(ContainSubstring("mise install --locked exited 1: no route for this host"))
		Expect(n).To(ContainSubstring("environment_request"))
	})

	It("covers a registry by a glob and by *", func() {
		Expect(managers(agentd.PackageEnv(egress, []string{"*.golang.org"}))).To(ConsistOf(
			"GOPROXY=https://gw.koinon.svc:8443/egress/proxy.golang.org,off",
			"GOSUMDB=sum.golang.org https://gw.koinon.svc:8443/egress/sum.golang.org"))
		Expect(agentd.PackageEnv(egress, []string{"*"})).To(HaveLen(9))
	})

	It("gives the agent's own HTTP clients the egress base and the public placeholder header, for any host", func() {
		Expect(agentd.PackageEnv(egress, []string{"example.org"})).To(ContainElements(
			"KOINON_EGRESS_URL=https://gw.koinon.svc:8443/egress/",
			"KOINON_EGRESS_HEADER=Koinon-Actor-Token: koinon-actor-placeholder"))
		Expect(agentd.PackageEnv(egress, nil)).To(BeEmpty(), "no host, no egress settings")
	})

	It("sets nothing without an egress URL", func() {
		Expect(agentd.PackageEnv("", []string{"*"})).To(BeEmpty())
	})

	It("puts the variables in front of the launch command, which no shell parses", func() {
		Expect(agentd.WithEnvironment([]string{"opencode", "acp"}, []string{"A=b c", "D=$(x)"})).To(Equal(
			[]string{"/usr/bin/env", "--", "A=b c", "D=$(x)", "opencode", "acp"}))
		Expect(agentd.WithEnvironment([]string{"opencode"}, nil)).To(Equal([]string{"opencode"}))
	})

	It("gives the same hash for the same spec and another for a changed step", func() {
		spec := agentenv.Spec{Env: []agentenv.EnvVarValue{{Name: "LANG_X", Value: "en"}}, Steps: []string{"echo a"}}
		a := agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, nil, spec)
		b := agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, nil, spec)
		Expect(a.Hash).NotTo(BeEmpty())
		Expect(a.Hash).To(Equal(b.Hash))
		spec.Steps = []string{"echo b"}
		Expect(agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, nil, spec).Hash).NotTo(Equal(a.Hash))
	})

	It("lets a variable of the spec come after a package manager default, so it wins", func() {
		g := agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, []string{"pypi.org"},
			agentenv.Spec{Env: []agentenv.EnvVarValue{{Name: "PIP_INDEX_URL", Value: "https://x.example.org/simple"}}})
		Expect(g.Vars[len(g.Vars)-1]).To(Equal("PIP_INDEX_URL=https://x.example.org/simple"))
	})

	It("adds nothing at the off level", func() {
		g := agentd.BuildGuestEnvironment(agentenv.LevelOff, egress, []string{"*"}, agentenv.Spec{Steps: []string{"echo a"}})
		Expect(g).To(Equal(agentd.GuestEnvironment{}))
	})

	It("replays mise when the spec has a tool or mise's hosts, and not for variables alone", func() {
		Expect(agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, nil, agentenv.Spec{Env: []agentenv.EnvVarValue{{Name: "A", Value: "b"}}}).Mise).To(BeFalse())
		Expect(agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, []string{"mise.jdx.dev"}, agentenv.Spec{}).Mise).To(BeTrue())
		Expect(agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, nil, agentenv.Spec{Tools: []agentenv.ToolValue{{Name: "node", Version: "22"}}}).Mise).To(BeTrue())
	})
})
