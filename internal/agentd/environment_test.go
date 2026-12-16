// SPDX-License-Identifier: Apache-2.0

//go:build testing

package agentd_test

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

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
	// start0 is the start of the run in the specs where its time does not matter.
	start0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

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

	// ADR 0113 decision 8: an advisory minimum age of three days (ADR 0079) in each manager's native setting, for
	// each registry the agent may reach. pip and npm take a fixed cut-off, three days before the run starts;
	// uv takes the relative window P3D, which its lock file keeps as the same span from run to run.
	It("sets the minimum-age setting of a package manager only for a registry the agent may reach", func() {
		start := time.Date(2026, 12, 14, 10, 30, 15, 500, time.UTC)
		Expect(agentd.MinimumAgeEnv(egress, []string{"pypi.org"}, start)).To(ConsistOf(
			"PIP_UPLOADED_PRIOR_TO=2026-12-11T10:30:15Z", "UV_EXCLUDE_NEWER=P3D"))
		Expect(agentd.MinimumAgeEnv(egress, []string{"registry.npmjs.org"}, start)).To(ConsistOf(
			"npm_config_before=2026-12-11T10:30:15Z"))
		Expect(agentd.MinimumAgeEnv(egress, []string{"*"}, start)).To(ConsistOf(
			"PIP_UPLOADED_PRIOR_TO=2026-12-11T10:30:15Z", "UV_EXCLUDE_NEWER=P3D", "npm_config_before=2026-12-11T10:30:15Z"))
		Expect(agentd.MinimumAgeEnv(egress, []string{"example.org", "files.pythonhosted.org"}, start)).To(BeEmpty())
		Expect(agentd.MinimumAgeEnv(egress, nil, start)).To(BeEmpty())
		Expect(agentd.MinimumAgeEnv("", []string{"*"}, start)).To(BeEmpty(), "no egress URL, no registry")
	})

	It("puts the minimum age in the harness environment, before the spec's variables and outside the replay hash", func() {
		spec := agentenv.Spec{Env: []agentenv.EnvVarValue{{Name: "UV_EXCLUDE_NEWER", Value: "false"}}}
		a := agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, []string{"pypi.org"}, spec, time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC))
		b := agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, []string{"pypi.org"}, spec, time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
		Expect(a.Vars).To(ContainElements("PIP_UPLOADED_PRIOR_TO=2026-12-11T00:00:00Z", "UV_EXCLUDE_NEWER=P3D"))
		Expect(a.Vars[len(a.Vars)-1]).To(Equal("UV_EXCLUDE_NEWER=false"), "a variable of the spec comes last, so it wins")
		Expect(a.Hash).To(Equal(b.Hash), "a later start does not replay the setup again")
	})

	// pip and uv send the userinfo of the index URL as a Basic header, and the egress layer outside the guest
	// replaces the Authorization header with the actor's token (docs/dev/egress-clients.md). Without the
	// userinfo no header is sent and the gateway answers no_token (401). pip also ignores a plain-http index on
	// a host it does not trust, so PIP_TRUSTED_HOST names the gateway host (host only, no port).
	//
	// uv gets UV_INDEX_URL, the variable of --index-url, and not UV_DEFAULT_INDEX (issue #1932): uv uses the first
	// default index of its list, and UV_DEFAULT_INDEX comes before --index-url there, so the variable would win over
	// the flag. A flag replaces its own variable, and --default-index comes before it (uvindex_test.go runs uv).
	It("gives the pip and uv index URL the public placeholder as its password, and pip the gateway as a trusted host", func() {
		want := "https://__token__:" + actortoken.Placeholder + "@gw.koinon.svc:8443/egress/pypi.org/simple"
		got := managers(agentd.PackageEnv(egress, []string{"pypi.org"}))
		Expect(got).To(ConsistOf("PIP_INDEX_URL="+want, "UV_INDEX_URL="+want, "PIP_TRUSTED_HOST=gw.koinon.svc"))
	})

	It("sets no uv default index, so a --index-url flag of the agent wins (issue #1932)", func() {
		g := agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, []string{"*"}, agentenv.Spec{}, start0)
		Expect(g.Vars).NotTo(ContainElement(HavePrefix("UV_DEFAULT_INDEX=")))
		Expect(g.Vars).To(ContainElement(HavePrefix("UV_INDEX_URL=")))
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
		a := agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, nil, spec, start0)
		b := agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, nil, spec, start0)
		Expect(a.Hash).NotTo(BeEmpty())
		Expect(a.Hash).To(Equal(b.Hash))
		spec.Steps = []string{"echo b"}
		Expect(agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, nil, spec, start0).Hash).NotTo(Equal(a.Hash))
	})

	It("lets a variable of the spec come after a package manager default, so it wins", func() {
		g := agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, []string{"pypi.org"},
			agentenv.Spec{Env: []agentenv.EnvVarValue{{Name: "PIP_INDEX_URL", Value: "https://x.example.org/simple"}}}, start0)
		Expect(g.Vars[len(g.Vars)-1]).To(Equal("PIP_INDEX_URL=https://x.example.org/simple"))
	})

	It("adds nothing at the off level", func() {
		g := agentd.BuildGuestEnvironment(agentenv.LevelOff, egress, []string{"*"}, agentenv.Spec{Steps: []string{"echo a"}}, start0)
		Expect(g).To(Equal(agentd.GuestEnvironment{}))
	})

	It("replays mise when the spec has a tool or mise's hosts, and not for variables alone", func() {
		Expect(agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, nil, agentenv.Spec{Env: []agentenv.EnvVarValue{{Name: "A", Value: "b"}}}, start0).Mise).To(BeFalse())
		Expect(agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, []string{"mise.jdx.dev"}, agentenv.Spec{}, start0).Mise).To(BeTrue())
		Expect(agentd.BuildGuestEnvironment(agentenv.LevelDefault, egress, nil, agentenv.Spec{Tools: []agentenv.ToolValue{{Name: "node", Version: "22"}}}, start0).Mise).To(BeTrue())
	})
})
