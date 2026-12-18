// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The seam is runnerLint(root, stdout, stderr): a fixture tree in, the exit code and the two streams out.
// The cases are those of the bash test of the script this tool replaced (#1692); docs/dev/ci.md maps the old names.
var _ = Describe("runner-lint", func() {
	const wf = ".github/workflows/x.yml"
	lintFile := func(rel, content string) result {
		root := GinkgoT().TempDir()
		write(root, rel, content+"\n")
		return capture(func(o, e *bytes.Buffer) int { return runnerLint(root, o, e) })
	}

	DescribeTable("the runner and trigger rules",
		func(rel, content string, wantRC int, wantLine string) {
			r := lintFile(rel, content)
			Expect(r.rc).To(Equal(wantRC), r.all())
			if wantLine != "" {
				Expect(r.all()).To(ContainSubstring(wantLine))
			}
		},
		Entry("ubuntu-latest passes", wf, "    runs-on: ubuntu-latest", 0, ""),
		Entry("a matrix expression passes", wf, "    runs-on: ${{ matrix.os }}", 0, ""),
		Entry("github.event_name is not a run-time label", wf, "    runs-on: ${{ github.event_name == 'push' && 'ubuntu-latest' || 'ubuntu-24.04' }}", 0, ""),
		Entry("self-hosted as a scalar fails", wf, "    runs-on: self-hosted", 1, "x.yml:1: self-hosted or Blacksmith runner:     runs-on: self-hosted"),
		Entry("self-hosted in a flow list fails", wf, "    runs-on: [self-hosted, linux]", 1, "self-hosted or Blacksmith runner"),
		Entry("self-hosted in a block list fails", wf, "    runs-on:\n      - linux\n      - self-hosted", 1, "x.yml:3:"),
		Entry("self-hosted in capitals fails", wf, "    runs-on: Self-Hosted", 1, ""),
		Entry("a blacksmith label fails", wf, "    runs-on: blacksmith-4vcpu-ubuntu-2404", 1, ""),
		Entry("a blacksmith label in a matrix fails", wf, "        os: [blacksmith-2vcpu-ubuntu-2204]", 1, ""),
		Entry("runs-on from vars fails", wf, "    runs-on: ${{ vars.RUNNER }}", 1, "runs-on label chosen at run time"),
		Entry("runs-on from inputs fails", wf, "    runs-on: ${{ inputs.runner }}", 1, ""),
		Entry("runs-on from the event fails", wf, "    runs-on: ${{ github.event.inputs.r }}", 1, ""),
		Entry("runs-on from needs fails", wf, "    runs-on: ${{ needs.a.outputs.r }}", 1, ""),
		Entry("runs-on from head_ref fails", wf, "    runs-on: ${{ github.head_ref }}", 1, ""),
		Entry("runs-on from ref_name fails", wf, "    runs-on: ${{ github.ref_name }}", 1, ""),
		Entry("runs-on from actor fails", wf, "    runs-on: ${{ github.actor }}", 1, ""),
		Entry("runs-on from triggering_actor fails", wf, "    runs-on: ${{ github.triggering_actor }}", 1, ""),
		Entry("block form labels from vars fail", wf, "    runs-on:\n      labels: ${{ vars.X }}", 1, "x.yml:2:"),
		Entry("block form group from inputs fails", wf, "    runs-on:\n      group: ${{ inputs.g }}\n      labels: ubuntu-latest", 1, ""),
		Entry("block form plain labels pass; a later vars is out of the block", wf, "    runs-on:\n      labels: ubuntu-latest\n    env:\n      A: ${{ vars.X }}", 0, ""),
		Entry("a comment that names self-hosted passes", wf, "    # never self-hosted here\n    runs-on: ubuntu-latest", 0, ""),
		Entry("a trailing comment passes", wf, "    runs-on: ubuntu-latest # not self-hosted", 0, ""),
		Entry("a word that only contains the label passes", wf, "    name: notself-hosted-ish", 0, ""),
		Entry("the yaml extension is read", ".github/workflows/y.yaml", "    runs-on: self-hosted", 1, ".github/workflows/y.yaml:1:"),
		Entry("the actionlint config is read", ".github/actionlint.yaml", "self-hosted-runner:\n  labels: [my-box]", 1, ".github/actionlint.yaml:1:"),
		Entry("pull_request_target as a map key fails", wf, "on:\n  pull_request_target:\n    types: [closed]", 1, "x.yml:2: pull_request_target trigger (#463):"),
		Entry("pull_request_target in a flow list fails", wf, "on: [push, pull_request_target]", 1, ""),
		Entry("pull_request_target in an if fails", wf, "jobs:\n  a:\n    if: github.event_name == 'pull_request_target'", 1, ""),
		Entry("plain pull_request passes", wf, "on:\n  pull_request:\n    types: [opened]", 0, ""),
		Entry("pull_request_target in comments passes", wf, "# no pull_request_target here\non:\n  push: {}  # not pull_request_target", 0, ""),
		Entry("a longer trigger name passes", wf, "on:\n  pull_request_targets_x: {}", 0, ""),
		Entry("no workflow at all passes", "README.md", "x", 0, "runner-lint: 0 files,"),
	)

	DescribeTable("the timeout rule applies to every workflow file",
		func(rel, content string, wantRC int, wantLine string) {
			r := lintFile(rel, content)
			Expect(r.rc).To(Equal(wantRC), r.all())
			Expect(r.all()).To(ContainSubstring(wantLine))
		},
		Entry("a timeout on every job passes", ".github/workflows/ci.yml",
			"jobs:\n  a:\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n  b:\n    runs-on: ubuntu-latest\n    timeout-minutes: 9", 0, "a timeout on every workflow job"),
		Entry("a job without a timeout fails and is named", ".github/workflows/ci.yml",
			"jobs:\n  a:\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n  b:\n    runs-on: ubuntu-latest\n    steps: []", 1, ".github/workflows/ci.yml:5: job b has no timeout-minutes"),
		Entry("the last job without one fails", ".github/workflows/release.yml",
			"jobs:\n  a:\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n  b:\n    runs-on: ubuntu-latest", 1, "release.yml:5: job b has no timeout-minutes"),
		Entry("any other workflow needs one too", ".github/workflows/dco.yml",
			"jobs:\n  a:\n    runs-on: ubuntu-latest", 1, "dco.yml:2: job a has no timeout-minutes"),
		Entry("a commented timeout is none", ".github/workflows/ci.yml",
			"jobs:\n  a:\n    runs-on: ubuntu-latest\n    # timeout-minutes: 5", 1, "job a has no timeout-minutes"),
		Entry("a reusable-workflow job needs none", ".github/workflows/ci.yml",
			"jobs:\n  a:\n    uses: ./.github/workflows/x.yml", 0, "runner-lint: 1 files,"),
	)

	It("prints the findings on stdout, the reason on stderr, and counts every file read", func() {
		root := GinkgoT().TempDir()
		write(root, ".github/workflows/a.yml", "jobs:\n  a:\n    runs-on: self-hosted\n    timeout-minutes: 1\n")
		write(root, ".github/workflows/b.yaml", "jobs:\n  b:\n    runs-on: ubuntu-latest\n    timeout-minutes: 1\n")
		r := capture(func(o, e *bytes.Buffer) int { return runnerLint(root, o, e) })
		Expect(r.rc).To(Equal(1))
		Expect(r.stdout).To(Equal(".github/workflows/a.yml:3: self-hosted or Blacksmith runner:     runs-on: self-hosted\n"))
		Expect(r.stderr).To(Equal("runner-lint: Koinon CI uses GitHub-hosted runners only and no pull_request_target (ADR 0047, ADR 0082, docs/dev/ci.md#workflow-security-review)\n"))

		write(root, ".github/workflows/a.yml", "jobs:\n  a:\n    runs-on: ubuntu-latest\n    timeout-minutes: 1\n")
		write(root, ".github/actionlint.yml", "x: 1\n")
		r = capture(func(o, e *bytes.Buffer) int { return runnerLint(root, o, e) })
		Expect(r.rc).To(Equal(0))
		Expect(r.stdout).To(Equal("runner-lint: 3 files, no self-hosted or Blacksmith runner, no pull_request_target, a timeout on every workflow job\n"))
		Expect(strings.TrimSpace(r.stderr)).To(BeEmpty())
	})

	It("passes on the repository's own tree", func() {
		root, err := findRoot()
		Expect(err).NotTo(HaveOccurred())
		r := capture(func(o, e *bytes.Buffer) int { return runnerLint(root, o, e) })
		Expect(r.rc).To(Equal(0), fmt.Sprint(r.all()))
	})
})
