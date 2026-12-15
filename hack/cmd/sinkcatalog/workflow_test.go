// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"
)

// workflowFile is the scheduled check of the sink catalog (#1929).
const workflowFile = "../../../.github/workflows/sink-catalog-watch.yml"

type wfStep struct {
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]any    `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

type wfJob struct {
	Needs       any               `yaml:"needs"`
	Permissions map[string]string `yaml:"permissions"`
	Timeout     int               `yaml:"timeout-minutes"`
	Concurrency map[string]any    `yaml:"concurrency"`
	Env         map[string]string `yaml:"env"`
	Steps       []wfStep          `yaml:"steps"`
}

type workflow struct {
	On          map[string]any    `yaml:"on"`
	Permissions map[string]string `yaml:"permissions"`
	Env         map[string]string `yaml:"env"`
	Jobs        map[string]wfJob  `yaml:"jobs"`
}

var shaPinRE = regexp.MustCompile(`^[a-z0-9-]+/[a-z0-9-]+@[0-9a-f]{40}$`)

var _ = Describe("the sink-catalog-watch workflow (#1929)", func() {
	var wf workflow
	BeforeEach(func() {
		raw, err := os.ReadFile(workflowFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(yaml.Unmarshal(raw, &wf)).To(Succeed())
	})

	It("runs on a schedule and by hand only, with no token permission at the top", func() {
		Expect(wf.On).To(HaveLen(2))
		Expect(wf.On).To(HaveKey("schedule"))
		Expect(wf.On).To(HaveKey("workflow_dispatch"))
		Expect(wf.Permissions).To(BeEmpty())
		Expect(wf.Env).To(BeEmpty())
		Expect(wf.Jobs).To(HaveLen(2))
		Expect(wf.Jobs).To(HaveKey("record"))
		Expect(wf.Jobs).To(HaveKey("issue"))
	})

	It("runs upstream code only in a job with no token permission, no secret and no cache", func() {
		j := wf.Jobs["record"]
		Expect(j.Permissions).NotTo(BeNil(), "permissions: {} at job level")
		Expect(j.Permissions).To(BeEmpty())
		Expect(j.Timeout).To(BeNumerically(">", 0))
		Expect(j.Concurrency).To(HaveKeyWithValue("group", "sink-catalog-watch-record"))
		Expect(j.Env).To(BeEmpty())
		for _, s := range j.Steps {
			Expect(s.Env).To(BeEmpty(), "no token or secret reaches a step of this job")
			Expect(s.Uses).NotTo(ContainSubstring("actions/cache"), "no cache a later job could read")
			if strings.HasPrefix(s.Uses, "actions/setup-go@") {
				Expect(s.With).To(HaveKeyWithValue("cache", false))
			}
		}
	})

	It("writes issues only from a job that runs no upstream code and reads the report with the Go command", func() {
		j := wf.Jobs["issue"]
		Expect(j.Needs).To(Equal("record"))
		Expect(j.Permissions).To(Equal(map[string]string{"contents": "read", "issues": "write"}))
		Expect(j.Timeout).To(BeNumerically(">", 0))
		Expect(j.Concurrency).To(HaveKeyWithValue("group", "sink-catalog-watch-issue"))
		var runs []string
		for _, s := range j.Steps {
			if strings.HasPrefix(s.Uses, "actions/download-artifact@") {
				Expect(s.With).To(HaveKeyWithValue("path", "${{ runner.temp }}/artifact"), "a fresh directory outside the checkout")
			}
			if strings.HasPrefix(s.Uses, "actions/setup-go@") {
				Expect(s.With).To(HaveKeyWithValue("cache", false))
			}
			runs = append(runs, s.Run)
		}
		all := strings.Join(runs, "\n")
		Expect(strings.Count(all, "artifact")).To(Equal(1), "the artifact is read once")
		Expect(all).To(ContainSubstring(`"$RUNNER_TEMP/sinkcatalog" issues -in "$RUNNER_TEMP/artifact/report.txt"`))
		Expect(all).NotTo(MatchRegexp(`(npx|pipx|uvx|sinkcatalog" (watch|record))`), "no upstream code runs here")
	})

	It("pins every action by commit SHA, keeps no credential in a checkout and has no expression in a run script", func() {
		for name, j := range wf.Jobs {
			for _, s := range j.Steps {
				if s.Uses != "" {
					Expect(strings.Fields(s.Uses)[0]).To(MatchRegexp(shaPinRE.String()), "%s: %s", name, s.Uses)
				}
				if strings.HasPrefix(s.Uses, "actions/checkout@") {
					Expect(s.With).To(HaveKeyWithValue("persist-credentials", false), name)
				}
				Expect(s.Run).NotTo(ContainSubstring("${{"), "%s: values reach a script through env", name)
			}
		}
	})
})
