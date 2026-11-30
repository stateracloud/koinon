// SPDX-License-Identifier: Apache-2.0

package koinonagentd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/homeexport"
)

const (
	someOrg   = "0198a000-0000-7000-8000-000000000001"
	someAgent = "0198a000-0000-7000-8000-000000000002"
)

var _ = Describe("koinon-agentd home export", func() {
	run := func(args ...string) error {
		GinkgoHelper()
		cmd := NewRootCommand()
		cmd.SetArgs(append([]string{"home", "export"}, args...))
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		return cmd.ExecuteContext(context.Background())
	}

	BeforeEach(func() {
		GinkgoT().Setenv("KOINON_DATABASE_URL", db)
		GinkgoT().Setenv("KOINON_CHECKPOINTS", "false")
	})

	It("is a subcommand: the root still takes no argument", func() {
		cmd := NewRootCommand()
		got, _, err := cmd.Find([]string{"home", "export"})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Name()).To(Equal("export"))
	})

	It("needs an org, an agent and an output", func() {
		Expect(run("-o", "-")).To(MatchError(ContainSubstring("required flag")))
		Expect(run("--org", "nope", "--agent", someAgent, "-o", "-")).To(MatchError("--org must be a UUID"))
		Expect(run("--org", someOrg, "--agent", someAgent, "--checkpoint", "x", "-o", "-")).To(MatchError("--checkpoint must be a UUID"))
		Expect(run("--org", someOrg, "--agent", someAgent)).To(MatchError(ContainSubstring("-o/--output is required")))
	})

	It("says so when the install has no checkpoints, before it opens anything", func() {
		Expect(run("--org", someOrg, "--agent", someAgent, "-o", "-")).To(MatchError(homeexport.ErrNoCheckpoints))
	})

	It("asks for koinon-api's settings when checkpoints are on", func() {
		GinkgoT().Setenv("KOINON_CHECKPOINTS", "true")
		Expect(run("--org", someOrg, "--agent", someAgent, "-o", "-")).To(MatchError(ContainSubstring("--saved-work-url")))
	})

	It("leaves no file when the export fails, and never overwrites one", func() {
		dir := GinkgoT().TempDir()
		var org, agent, none pgtype.UUID
		Expect(org.Scan(someOrg)).To(Succeed())
		Expect(agent.Scan(someAgent)).To(Succeed())
		cmd := NewRootCommand()
		failing := &homeexport.Tool{} // no checkpoints
		Expect(exportTo(cmd, failing, org, agent, none, filepath.Join(dir, "home.tar"))).To(MatchError(homeexport.ErrNoCheckpoints))
		ents, err := os.ReadDir(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(ents).To(BeEmpty())

		Expect(os.WriteFile(filepath.Join(dir, "home.tar"), []byte("keep"), 0o600)).To(Succeed())
		Expect(exportTo(cmd, failing, org, agent, none, filepath.Join(dir, "home.tar"))).To(MatchError(ContainSubstring("exists")))
		b, _ := os.ReadFile(filepath.Join(dir, "home.tar"))
		Expect(string(b)).To(Equal("keep"))
	})
})
