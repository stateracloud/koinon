// SPDX-License-Identifier: Apache-2.0

package koinonreconciler

import (
	"io"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Issue #1563: the provisioner writes its editors and viewers into every org atespace, and the clean-up of a legacy
// atespace takes only ServiceAccounts as the proof of an install, so it refuses a person at start.
var _ = Describe("koinon-reconciler provision members", func() {
	const (
		rec = "user:system:serviceaccount:koinon:koinon-reconciler"
		agd = "user:system:serviceaccount:koinon:koinon-agentd"
	)
	run := func(editor, viewer string) error {
		cmd := newProvisionCommand()
		cmd.SetArgs([]string{
			"--substrate-control-address=ateapi.invalid:443", "--substrate-token-file=/dev/null",
			"--caller=system:serviceaccount:koinon:koinon-reconciler", "--install-mark=koinon_test_not-a-real-mark",
			"--editor=" + editor, "--viewer=" + viewer,
		})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		// A bad member fails in PreRunE, before RunE dials anything.
		return cmd.Execute()
	}

	It("refuses an --editor or a --viewer that is not a ServiceAccount, before it starts", func() {
		Expect(run("user:alice", agd)).To(MatchError(ContainSubstring(`--editor "user:alice" is not a ServiceAccount`)))
		Expect(run(rec, "user:bob")).To(MatchError(ContainSubstring(`--viewer "user:bob" is not a ServiceAccount`)))
		Expect(run(rec, "system:serviceaccount:koinon:koinon-agentd")).To(MatchError(ContainSubstring("--viewer")),
			"a username without the user: prefix is no policy member")
	})

	It("takes the members the chart passes", func() {
		Expect(provisionConfig{editors: []string{rec}, viewers: []string{agd}}.validateMembers()).To(Succeed())
	})
})
