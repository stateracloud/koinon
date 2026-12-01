// SPDX-License-Identifier: Apache-2.0

package preflight_test

import (
	"flag"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"

	"github.com/stateracloud/koinon/internal/project"
)

// The modes the preflight and the reconciler read from flags and config files.
var _ = Describe("install modes", func() {
	It("parses the chart's Postgres mode from flags and refuses others", func() {
		pg := project.PostgresCNPG
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.Var(&pg, "postgres-mode", "")
		Expect(fs.Parse([]string{"--postgres-mode=external"})).To(Succeed())
		Expect(pg).To(Equal(project.PostgresExternal))

		Expect(pg.Set("")).To(MatchError(`postgres mode "" is neither cnpg nor external`))
		Expect(pg).To(Equal(project.PostgresExternal), "a refused value changes nothing")
	})

	It("parses them from YAML", func() {
		var v struct {
			Postgres project.PostgresMode `yaml:"postgres"`
		}
		Expect(yaml.Unmarshal([]byte("postgres: cnpg"), &v)).To(Succeed())
		Expect(v.Postgres).To(Equal(project.PostgresCNPG))
		Expect(yaml.Unmarshal([]byte("postgres: istio"), &v)).To(MatchError(ContainSubstring(`postgres mode "istio"`)))
	})
})
