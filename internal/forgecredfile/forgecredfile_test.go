// SPDX-License-Identifier: Apache-2.0

package forgecredfile_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/secretstore"
)

func TestForgecredfile(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Forgecredfile Suite")
}

func uuid(s string) pgtype.UUID {
	var u pgtype.UUID
	Expect(u.Scan(s)).To(Succeed())
	return u
}

var _ = Describe("forge credential IDs", func() {
	org := "0b9f1a2c-1111-4c2d-8e3f-000000000001"
	agent := "0b9f1a2c-2222-4c2d-8e3f-000000000002"

	It("round-trips the agent ID", func() {
		id := forgecredfile.ID(uuid(agent))
		Expect(id).To(Equal("forge-" + agent))
		got, ok := forgecredfile.ParseID(id)
		Expect(ok).To(BeTrue())
		Expect(got).To(Equal(agent))
	})

	DescribeTable("refuses other IDs",
		func(id string) {
			_, ok := forgecredfile.ParseID(id)
			Expect(ok).To(BeFalse())
		},
		Entry("an MCP ID", "mcp-"+agent),
		Entry("no agent", "forge-"),
		Entry("not a UUID", "forge-zzzzzzzz-2222-4c2d-8e3f-000000000002"),
		Entry("a UUID in capitals", "forge-0B9F1A2C-2222-4C2D-8E3F-000000000002"),
		Entry("a path", "../forge-"+agent),
		Entry("a suffix", "forge-"+agent+"-1"),
	)

	It("names an envelope by the hash of its bytes", func() {
		a := forgecredfile.Hash([]byte("a"))
		Expect(a).To(MatchRegexp(`^sha256:[0-9a-f]{64}$`))
		Expect(forgecredfile.Hash([]byte("b"))).NotTo(Equal(a))
		Expect(forgecredfile.Hash([]byte("a"))).To(Equal(a))
	})

	It("binds the token to its org and agent", func() {
		Expect(forgecredfile.Binding(org, agent)).To(Equal(secretstore.Binding{
			OrgID: org, Table: "agents", RowID: agent, Column: "forge_token",
		}))
	})
})
