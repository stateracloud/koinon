// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"
)

type wfStep struct {
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]any    `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

type wfJob struct {
	Name            string            `yaml:"name"`
	Needs           any               `yaml:"needs"`
	If              string            `yaml:"if"`
	ContinueOnError any               `yaml:"continue-on-error"`
	Permissions     map[string]string `yaml:"permissions"`
	Concurrency     map[string]any    `yaml:"concurrency"`
	Env             map[string]string `yaml:"env"`
	Steps           []wfStep          `yaml:"steps"`
}

type workflow struct {
	Jobs map[string]wfJob `yaml:"jobs"`
}

var pinnedRe = regexp.MustCompile(`^[^@]+@[0-9a-f]{40}$`)

// The wiring of the stories issue (#1926) in e2e-kind.yml: the job runs on every nightly run of main, never
// changes the run result that `releasegate bisect` reads, holds the least rights, and the bisect no longer
// starts for a red story pass.
var _ = Describe("e2e-kind.yml: the stories issue", func() {
	var wf workflow
	BeforeEach(func() {
		root, err := findRoot()
		Expect(err).NotTo(HaveOccurred())
		b, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "e2e-kind.yml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(yaml.Unmarshal(b, &wf)).To(Succeed())
	})

	It("has a stories issue job after the quickstart, on every scheduled run of main", func() {
		j, ok := wf.Jobs["stories-issue"]
		Expect(ok).To(BeTrue(), "the job stories-issue")
		Expect(j.Needs).To(Equal("quickstart"))
		Expect(j.If).To(HavePrefix("always()"))
		Expect(j.If).To(ContainSubstring("github.event_name == 'schedule' && github.ref == 'refs/heads/main'"))
		Expect(j.ContinueOnError).To(BeTrue(), "a gh error must not turn the run red")
		Expect(j.Permissions).To(Equal(map[string]string{"contents": "read", "issues": "write"}))
		// One run at a time: two nights must not both read the open issue and both count from it.
		Expect(j.Concurrency).To(Equal(map[string]any{"group": "stories-issue-${{ github.event_name }}", "cancel-in-progress": false}))
	})

	It("gives the token only to the step that writes the issue", func() {
		j := wf.Jobs["stories-issue"]
		Expect(j.Env).NotTo(HaveKey("GH_TOKEN"))
		for _, s := range j.Steps {
			if s.Run != "" {
				Expect(s.Env).To(HaveKeyWithValue("GH_TOKEN", "${{ github.token }}"))
			} else {
				Expect(s.Env).NotTo(HaveKey("GH_TOKEN"))
			}
		}
	})

	It("checks out without credentials, pins every action and puts no expression into a script", func() {
		j := wf.Jobs["stories-issue"]
		Expect(j.Steps).NotTo(BeEmpty())
		Expect(j.Steps[0].Uses).To(HavePrefix("actions/checkout@"))
		Expect(j.Steps[0].With).To(HaveKeyWithValue("persist-credentials", false))
		runs := 0
		for _, s := range j.Steps {
			if s.Uses != "" {
				Expect(s.Uses).To(MatchRegexp(pinnedRe.String()))
			}
			if s.Run != "" {
				runs++
				Expect(s.Run).NotTo(ContainSubstring("${{"), "values go through env")
				Expect(s.Run).To(ContainSubstring("go tool releasegate stories-issue"))
			}
		}
		Expect(runs).To(Equal(1))
	})

	It("does not bisect a red story pass", func() {
		j := wf.Jobs["bisect"]
		Expect(j.If).To(ContainSubstring("needs.quickstart.result == 'failure'"))
		Expect(j.If).NotTo(ContainSubstring("stories"))
		for _, s := range j.Steps {
			Expect(s.Env).NotTo(HaveKey("STORIES_RED"))
		}
	})

	It("gives the job the markers and the report of the quickstart job, and decides nothing in the workflow", func() {
		var upload string
		for _, s := range wf.Jobs["quickstart"].Steps {
			if s.With["name"] == "stories-result" {
				upload, _ = s.With["path"].(string)
			}
			Expect(s.Run).NotTo(ContainSubstring("verdict="), "the verdict is the command's (it has the tests)")
		}
		for _, f := range []string{"/e2e/stories-red", "/e2e/stories-green", "/e2e/stories-junit.xml"} {
			Expect(upload).To(ContainSubstring(f), "the stories-result artifact")
		}
		var download, out string
		for _, s := range wf.Jobs["stories-issue"].Steps {
			if strings.HasPrefix(s.Uses, "actions/download-artifact@") {
				download, _ = s.With["name"].(string)
			}
			if s.Run != "" {
				out = s.Env["STORIES_OUT"]
			}
		}
		Expect(download).To(Equal("stories-result"))
		Expect(out).To(Equal("${{ runner.temp }}/stories"))
	})
})
