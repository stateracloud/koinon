// SPDX-License-Identifier: Apache-2.0

//go:build testing

package agentd_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentd"
	"github.com/stateracloud/koinon/internal/agentenv"
)

// The agent's environment in the sandbox (ADR 0129 decision 7): variables and package manager settings in the
// harness's environment, and a replay that is the same for the same spec.
var _ = Describe("the agent environment in the sandbox", func() {
	const egress = "https://gw.koinon.svc:8443"

	It("points a package manager at the gateway only for a registry the agent may reach", func() {
		Expect(agentd.PackageEnv(egress, []string{"registry.npmjs.org"})).To(Equal([]string{
			"npm_config_registry=https://gw.koinon.svc:8443/egress/registry.npmjs.org/",
		}))
		Expect(agentd.PackageEnv(egress, []string{"example.org"})).To(BeEmpty())
		Expect(agentd.PackageEnv(egress, nil)).To(BeEmpty())
	})

	It("covers a registry by a glob and by *", func() {
		Expect(agentd.PackageEnv(egress, []string{"*.golang.org"})).To(ConsistOf(
			"GOPROXY=https://gw.koinon.svc:8443/egress/proxy.golang.org,off",
			"GOSUMDB=sum.golang.org https://gw.koinon.svc:8443/egress/sum.golang.org"))
		Expect(agentd.PackageEnv(egress, []string{"*"})).To(HaveLen(5))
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
