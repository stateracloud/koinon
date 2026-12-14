// SPDX-License-Identifier: Apache-2.0

package orgsettings_test

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/orgsettings"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// #1894: the fetch hosts that a person declares for an agent are checked with the validator of the
// org's fetch-trusted list, and an org can forbid them.
var _ = Describe("NormalizeAgentFetchHosts", func() {
	It("stores each entry as the org list does, sorted and without repeats", func() {
		got, err := orgsettings.NormalizeAgentFetchHosts([]string{" Docs.Partner.Example. ", "*.api.partner.example", "docs.partner.example", "bücher.example"})
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal([]string{"*.api.partner.example", "docs.partner.example", "xn--bcher-kva.example"}))
	})

	It("returns an empty list for no entries", func() {
		got, err := orgsettings.NormalizeAgentFetchHosts(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())
	})

	DescribeTable("refuses an entry the org list refuses, and names it",
		func(entry string) {
			_, err := orgsettings.NormalizeAgentFetchHosts([]string{"docs.partner.example", entry})
			var invalid *orgsettings.InvalidError
			Expect(err).To(BeAssignableToTypeOf(invalid))
			Expect(err.Error()).To(HavePrefix("fetch host 2 "))
		},
		Entry("an IP address", "10.0.0.1"),
		Entry("a port", "docs.partner.example:8443"),
		Entry("a URL", "https://docs.partner.example/"),
		Entry("a single label", "intranet"),
		Entry("a wildcard over a public suffix", "*.co.uk"),
		Entry("a wildcard inside the name", "docs.*.example"),
		Entry("an empty entry", " "),
	)

	It("holds at most 32 hosts", func() {
		Expect(orgsettings.MaxAgentFetchHosts).To(Equal(32))
		hosts := make([]string, orgsettings.MaxAgentFetchHosts)
		for i := range hosts {
			hosts[i] = fmt.Sprintf("h%d.partner.example", i)
		}
		_, err := orgsettings.NormalizeAgentFetchHosts(hosts)
		Expect(err).NotTo(HaveOccurred())
		_, err = orgsettings.NormalizeAgentFetchHosts(append(hosts, "one-more.partner.example"))
		Expect(err).To(MatchError(ContainSubstring("at most 32")))
	})
})

var _ = Describe("FetchHostList.TrustsHost", func() {
	It("matches as the org list matches: exact entries exactly, *. entries on subdomains only", func() {
		l := orgsettings.FetchHostList{"*.api.partner.example", "docs.partner.example"}
		Expect(l.TrustsHost("docs.partner.example")).To(BeTrue())
		Expect(l.TrustsHost("DOCS.partner.example.")).To(BeTrue())
		Expect(l.TrustsHost("eu.api.partner.example")).To(BeTrue())
		Expect(l.TrustsHost("api.partner.example")).To(BeFalse())
		Expect(l.TrustsHost("sub.docs.partner.example")).To(BeFalse())
		Expect(l.TrustsHost("docs.partner.example.evil.net")).To(BeFalse())
		Expect(orgsettings.FetchHostList(nil).TrustsHost("docs.partner.example")).To(BeFalse())
	})

	It("matches by suffix only for a *. entry, so a stored entry in another form trusts no host", func() {
		l := orgsettings.FetchHostList{"*", "*com", "*."}
		Expect(l.TrustsHost("docs.partner.example")).To(BeFalse())
		Expect(l.TrustsHost("evilcom")).To(BeFalse())
		Expect(l.TrustsHost("partner.com")).To(BeFalse())
	})
})

var _ = Describe("the org setting that forbids per-agent fetch hosts (#1894)", func() {
	var svc *orgsettings.Service
	BeforeEach(func() { svc = orgsettings.NewService(pool) })

	It("is off by default, turns on and off, shows in the leak-guard settings and is audited only when it changes", func(ctx SpecContext) {
		org, _, _ := pgtest.NewOrg(ctx, pool)
		on, err := svc.ForbidAgentFetchHosts(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(on).To(BeFalse())
		lg, err := svc.LeakGuard(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(lg.ForbidAgentFetchHosts).To(BeFalse())

		Expect(svc.SetApproverNotRequester(ctx, org, audit.System("koinon-test:spec"), true)).To(Succeed())
		Expect(svc.SetForbidAgentFetchHosts(ctx, org, audit.System("koinon-test:spec"), false)).To(Succeed(), "unchanged: no audit entry")
		Expect(svc.SetForbidAgentFetchHosts(ctx, org, audit.System("koinon-test:spec"), true)).To(Succeed())
		Expect(svc.SetForbidAgentFetchHosts(ctx, org, audit.System("koinon-test:spec"), true)).To(Succeed(), "unchanged: no audit entry")
		on, err = svc.ForbidAgentFetchHosts(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(on).To(BeTrue())
		lg, err = svc.LeakGuard(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(lg.ForbidAgentFetchHosts).To(BeTrue())
		approver, _ := svc.ApproverNotRequester(ctx, org)
		Expect(approver).To(BeTrue(), "the other settings stay")

		Expect(svc.SetForbidAgentFetchHosts(ctx, org, audit.System("koinon-test:spec"), false)).To(Succeed())
		on, _ = svc.ForbidAgentFetchHosts(ctx, org)
		Expect(on).To(BeFalse())

		rows, err := pool.Query(ctx, `SELECT summary->'before'->>'on', summary->'after'->>'on', target_kind FROM audit_events
			WHERE org_id = $1 AND action = 'org.forbid_agent_fetch_hosts.set' ORDER BY chain_seq`, org)
		Expect(err).NotTo(HaveOccurred())
		var changes [][3]string
		for rows.Next() {
			var b, a, k string
			Expect(rows.Scan(&b, &a, &k)).To(Succeed())
			changes = append(changes, [3]string{b, a, k})
		}
		Expect(rows.Err()).NotTo(HaveOccurred())
		Expect(changes).To(Equal([][3]string{{"false", "true", "org"}, {"true", "false", "org"}}))
	})
})
