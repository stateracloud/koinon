// SPDX-License-Identifier: Apache-2.0

package execution_test

import (
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/execution"
)

var _ = Describe("UUIDString", func() {
	It("formats a UUID in canonical lower-case form", func() {
		var u pgtype.UUID
		Expect(u.Scan("0198A1B2-C3D4-7E5F-8A9B-0C1D2E3F4A5B")).To(Succeed())
		Expect(execution.UUIDString(u.Bytes)).To(Equal("0198a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"))
		Expect(execution.UUIDString([16]byte{})).To(Equal("00000000-0000-0000-0000-000000000000"))
	})
})

var _ = Describe("TaskSandboxName", func() {
	It("is stable per task, differs per task and agent, and fits OpenShell's name limit", func() {
		org, agent := [16]byte{1}, [16]byte{2}
		a, b := [16]byte{3}, [16]byte{4}
		Expect(execution.TaskSandboxName(org, agent, a)).To(Equal(execution.TaskSandboxName(org, agent, a)))
		Expect(execution.TaskSandboxName(org, agent, a)).NotTo(Equal(execution.TaskSandboxName(org, agent, b)))
		Expect(execution.TaskSandboxName(org, agent, a)).NotTo(Equal(execution.TaskSandboxName(org, [16]byte{9}, a)))
		Expect(execution.TaskSandboxName(org, agent, a)).NotTo(Equal(execution.AgentSandboxName(org, agent)))
		Expect(execution.TaskSandboxName(org, agent, a)).To(HaveLen(execution.MaxSandboxName))
	})
})

var _ = Describe("InstallWorkspaceName", func() {
	It("carries the install owner in the name", func() {
		org := [16]byte{1}
		a, b := execution.OwnerID("koinon_test_not-a-real-mark"), execution.OwnerID("koinon_test_not-a-real-other")
		n := execution.InstallWorkspaceName(a, org)
		Expect(n).To(MatchRegexp(`^kw-[0-9a-f]{8}-[0-9a-f]{16}$`))
		Expect(n).To(HaveLen(28))
		Expect(execution.InstallWorkspaceName(a, org)).To(Equal(n), "stable")
		Expect(execution.InstallWorkspaceName(b, org)).NotTo(Equal(n), "another owner, another name")
		Expect(execution.OwnsWorkspace(a, n)).To(BeTrue())
		Expect(execution.OwnsWorkspace(b, n)).To(BeFalse())
		Expect(execution.OwnsWorkspace("", n)).To(BeFalse())
		Expect(execution.OwnsWorkspace(a, execution.WorkspaceName(org))).To(BeFalse(), "the legacy name is nobody's")
	})
})

var _ = Describe("IsLegacyWorkspaceName", func() {
	It("takes only the form from before the install owner", func() {
		org := [16]byte{1}
		Expect(execution.IsLegacyWorkspaceName(execution.WorkspaceName(org))).To(BeTrue())
		owner := execution.OwnerID("koinon_test_not-a-real-mark")
		for _, n := range []string{execution.InstallWorkspaceName(owner, org), "", "kw-", "kw-0123456789ABCDEF", "kw-0123456789abcde", "kw-0123456789abcdef0", "xx-0123456789abcdef"} {
			Expect(execution.IsLegacyWorkspaceName(n)).To(BeFalse(), n)
		}
	})
})
