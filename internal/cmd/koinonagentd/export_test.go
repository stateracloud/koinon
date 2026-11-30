// SPDX-License-Identifier: Apache-2.0

package koinonagentd

import (
	"bytes"
	"context"
	"io"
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
		cmd.SetContext(context.Background())
		tool := &homeexport.Tool{} // no checkpoints
		failing := func(ctx context.Context, dst io.Writer) error {
			_, err := tool.Export(ctx, org, agent, none, dst)
			return err
		}
		Expect(exportTo(cmd, failing, filepath.Join(dir, "home.tar"))).To(MatchError(homeexport.ErrNoCheckpoints))
		ents, err := os.ReadDir(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(ents).To(BeEmpty())

		Expect(os.WriteFile(filepath.Join(dir, "home.tar"), []byte("keep"), 0o600)).To(Succeed())
		Expect(exportTo(cmd, failing, filepath.Join(dir, "home.tar"))).To(MatchError(ContainSubstring("exists")))
		b, _ := os.ReadFile(filepath.Join(dir, "home.tar"))
		Expect(string(b)).To(Equal("keep"))
	})

	It("writes a successful export under its name, and leaves no staging file", func() {
		dir := GinkgoT().TempDir()
		out := filepath.Join(dir, "home.tar")
		cmd := NewRootCommand()
		cmd.SetContext(context.Background())
		Expect(exportTo(cmd, func(_ context.Context, dst io.Writer) error {
			_, err := dst.Write([]byte("archive"))
			return err
		}, out)).To(Succeed())
		b, err := os.ReadFile(out)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(Equal("archive"))
		fi, err := os.Stat(out)
		Expect(err).NotTo(HaveOccurred())
		Expect(fi.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		ents, err := os.ReadDir(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(ents).To(HaveLen(1))
	})

	It("does not replace a file that appears at the output during the export, and fails", func() {
		dir := GinkgoT().TempDir()
		out := filepath.Join(dir, "home.tar")
		cmd := NewRootCommand()
		cmd.SetContext(context.Background())
		err := exportTo(cmd, func(_ context.Context, dst io.Writer) error {
			// Another writer makes the file after the check and before the export ends.
			Expect(os.WriteFile(out, []byte("other"), 0o600)).To(Succeed())
			_, err := dst.Write([]byte("archive"))
			return err
		}, out)
		Expect(err).To(MatchError(ContainSubstring("appeared during the export")))
		b, rerr := os.ReadFile(out)
		Expect(rerr).NotTo(HaveOccurred())
		Expect(string(b)).To(Equal("other"))
		ents, rerr := os.ReadDir(dir)
		Expect(rerr).NotTo(HaveOccurred())
		Expect(ents).To(HaveLen(1), "the staging file is removed")
	})
})
