// SPDX-License-Identifier: Apache-2.0

package agentd_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentd"
	"github.com/stateracloud/koinon/internal/codehost"
)

// The script that writes npm's configuration into the sandbox's home (issue #1086) replaces its own file at
// every run and never replaces the agent's own .npmrc.
var _ = Describe("the npm configuration script", func() {
	run := func(home, content string) {
		GinkgoHelper()
		c := exec.Command("sh", "-c", agentd.WriteNPMScript, "sh", home, filepath.Join(home, ".npmrc"))
		c.Stdin = strings.NewReader(content)
		out, err := c.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
	}

	It("writes the file, replaces its own file and keeps the agent's file", func() {
		home := GinkgoT().TempDir()
		path := filepath.Join(home, ".npmrc")
		first := string(codehost.EgressNPMConfig("http://gw:8082", "registry.npmjs.org"))
		run(home, first)
		got, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal(first))
		info, err := os.Stat(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))

		second := string(codehost.EgressNPMConfig("http://gw2:8082", "registry.npmjs.org"))
		run(home, second)
		got, _ = os.ReadFile(path)
		Expect(string(got)).To(Equal(second), "its own file is replaced")

		mine := "registry=https://npm.example.test/\n"
		Expect(os.WriteFile(path, []byte(mine), 0o600)).To(Succeed())
		run(home, first)
		got, _ = os.ReadFile(path)
		Expect(string(got)).To(Equal(mine), "the agent's file is kept")
		entries, _ := os.ReadDir(home)
		Expect(entries).To(HaveLen(1), "no temporary file is left")
	})
})
