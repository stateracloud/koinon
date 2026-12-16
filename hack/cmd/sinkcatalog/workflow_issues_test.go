// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"

	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// fakeGH stands in for gh in the issue step of the workflow. It answers from files in its directory (list.json: the
// open issues, comments-<n>.json: the comments of issue n), in the REST form of `gh api` and in the form of
// `gh issue list/view`, and records every call in calls.
const fakeGH = `#!/usr/bin/env bash
set -euo pipefail
d=$(dirname "$0")
echo "$*" >>"$d/calls"
case "$1 $2" in
  "api "*)
    for a in "$@"; do
      case "$a" in
        */issues/*/comments*) n=${a#*/issues/}; n=${n%%/*}; cat "$d/comments-$n.json" 2>/dev/null || echo '[]'; exit 0 ;;
      esac
    done
    cat "$d/list.json" ;;
  "issue create"|"issue comment") ;;
  "issue list") jq -c '[.[] | select(.pull_request == null) | {number, title}]' "$d/list.json" ;;
  "issue view")
    n=$3
    jq -r --argjson n "$n" '.[] | select(.number == $n) | .body' "$d/list.json"
    if [[ -f $d/comments-$n.json ]]; then jq -r '.[].body' "$d/comments-$n.json"; fi ;;
  *) echo "unexpected gh call: $*" >&2; exit 1 ;;
esac
`

// The REST login of the workflow token: the author of the issues and comments the job writes.
const ownLogin = "github-actions[bot]"

var _ = Describe("the issue step of the sink-catalog-watch workflow (#1929): the job uses only its own issues", func() {
	const title = "sink catalog: new release of example-server"
	const marker = "<!-- sink-catalog-watch example-server 1.2.3 -->"
	var bin, temp string

	issue := func(number int, user, t, body string) string {
		return `{"number":` + strconv.Itoa(number) + `,"title":` + jsonString(t) + `,"user":{"login":` + jsonString(user) + `},"body":` + jsonString(body) + `}`
	}
	comment := func(user, body string) string {
		return `{"user":{"login":` + jsonString(user) + `},"body":` + jsonString(body) + `}`
	}
	write := func(name, content string) {
		Expect(os.WriteFile(filepath.Join(bin, name), []byte(content), 0o644)).To(Succeed())
	}
	calls := func() []string {
		raw, err := os.ReadFile(filepath.Join(bin, "calls"))
		Expect(err).NotTo(HaveOccurred())
		return strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	// run runs the run script of the step "open or update the issues" for one report entry, with fake gh on PATH.
	run := func() {
		var wf workflow
		raw, err := os.ReadFile(workflowFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(yaml.Unmarshal(raw, &wf)).To(Succeed())
		var script string
		for _, s := range wf.Jobs["issue"].Steps {
			if strings.Contains(s.Run, "gh issue create") {
				script = s.Run
			}
		}
		Expect(script).NotTo(BeEmpty())
		dir := filepath.Join(temp, "issues")
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "index"), []byte("e1\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "e1.title"), []byte(title+"\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "e1.marker"), []byte(marker+"\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "e1.md"), []byte(marker+"\nreport\n"), 0o644)).To(Succeed())
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "bash", "-c", script)
		cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "RUNNER_TEMP=" + temp, "GH_REPO=stateracloud/koinon", "GH_TOKEN=x", "HOME=" + temp}
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
	}

	BeforeEach(func() {
		testenv.Require(testenv.Binary("bash"), testenv.Binary("jq"))
		bin, temp = GinkgoT().TempDir(), GinkgoT().TempDir()
		write("gh", fakeGH)
		Expect(os.Chmod(filepath.Join(bin, "gh"), 0o755)).To(Succeed())
		write("calls", "")
	})

	It("opens its own issue when the only open issue with that title has another author", func() {
		write("list.json", "["+issue(7, "someone", title, marker)+"]")
		run()
		Expect(calls()).To(ContainElement(HavePrefix("issue create --title " + title)))
		Expect(calls()).NotTo(ContainElement(HavePrefix("issue comment")))
	})

	It("comments on its own issue when the marker is only in a comment of another author", func() {
		write("list.json", "["+issue(7, "someone", title, "")+","+issue(9, ownLogin, title, "first report")+"]")
		write("comments-9.json", "["+comment("someone", marker)+"]")
		run()
		Expect(calls()).To(ContainElement("issue comment 9 --body-file " + filepath.Join(temp, "issues", "e1.md")))
		Expect(calls()).NotTo(ContainElement(HavePrefix("issue create")))
	})

	It("does nothing more when its own issue or its own comment already has the marker", func() {
		write("list.json", "["+issue(9, ownLogin, title, "first report")+"]")
		write("comments-9.json", "["+comment(ownLogin, marker)+"]")
		run()
		Expect(calls()).NotTo(ContainElement(MatchRegexp(`^issue (create|comment)`)))
	})

	It("lists only open issues of its own login, and leaves out pull requests", func() {
		write("list.json", `[{"number":5,"title":`+jsonString(title)+`,"user":{"login":"github-actions[bot]"},"body":"","pull_request":{"url":"x"}}]`)
		run()
		Expect(calls()).To(ContainElement(SatisfyAll(HavePrefix("api "), ContainSubstring("state=open"), ContainSubstring("creator="+ownLogin))))
		Expect(calls()).To(ContainElement(HavePrefix("issue create --title "+title)), "a pull request is not the job's issue")
	})
})

// jsonString is s as a JSON string.
func jsonString(s string) string {
	b, err := json.Marshal(s)
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}
