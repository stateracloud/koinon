// SPDX-License-Identifier: Apache-2.0

package adminapi_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type reconciliationList struct {
	Days      int `json:"days"`
	Providers []struct {
		ProviderID string `json:"providerId"`
		Name       string `json:"name"`
		Type       string `json:"type"`
		Days       []struct {
			Day         string  `json:"day"`
			Status      string  `json:"status"`
			LedgerUsd   string  `json:"ledgerUsd"`
			Entries     int64   `json:"entries"`
			ProviderUsd *string `json:"providerUsd"`
			DiffUsd     *string `json:"diffUsd"`
			Error       *string `json:"error"`
			Attempts    int     `json:"attempts"`
		} `json:"days"`
	} `json:"providers"`
}

// The daily cost reconciliation, as an operator reads it (issue #683).
var _ = Describe("GET /admin/v1/cost-reconciliations", func() {
	It("shows each provider's reconciled days with the outcome, to a platform admin only", func(ctx SpecContext) {
		e := newEnv(ctx)
		var provA, provB string
		Expect(pool.QueryRow(ctx, `INSERT INTO providers (org_id, name, type, url) VALUES ($1, 'recon-a', 'openai', 'http://fakemodel.example.com/v1') RETURNING id::text`, e.org).Scan(&provA)).To(Succeed())
		Expect(pool.QueryRow(ctx, `INSERT INTO providers (org_id, name, type, url) VALUES ($1, 'recon-b', 'anthropic', 'http://fakemodel.example.com/v1') RETURNING id::text`, e.org).Scan(&provB)).To(Succeed())
		const insert = `INSERT INTO provider_cost_reconciliations (org_id, provider_id, day, provider_type, ledger_usd, entries, provider_usd, diff_usd, status, error)
			VALUES ($1, $2::uuid, current_date - $3::int, $4, $5::numeric, $6, $7::numeric, $8::numeric, $9, $10)`
		for _, row := range [][]any{
			{provA, 1, "openai", "1.50", 12, "1.52", "-0.02", "ok", nil},
			{provA, 2, "openai", "3.00", 30, "2.00", "1.00", "out_of_tolerance", nil},
			{provB, 1, "anthropic", "0", 0, nil, nil, "error", "the cost API refused the key"},
			{provA, 20, "openai", "9.00", 90, "9.00", "0", "ok", nil}, // older than the default span
		} {
			_, err := pool.Exec(ctx, insert, append([]any{e.org}, row...)...)
			Expect(err).NotTo(HaveOccurred())
		}

		By("a token whose root user is no platform admin gets 403")
		st, raw := e.call(ctx, e.token, http.MethodGet, "/cost-reconciliations", nil)
		Expect(st).To(Equal(http.StatusForbidden), string(raw))

		By("a platform admin reads the last week by provider name, newest day first")
		_, err := pool.Exec(ctx, `INSERT INTO platform_admins (user_id) VALUES ($1)`, e.user)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) {
			_, _ = pool.Exec(ctx, `DELETE FROM platform_admins WHERE user_id = $1`, e.user)
		})
		st, raw = e.call(ctx, e.token, http.MethodGet, "/cost-reconciliations", nil)
		Expect(st).To(Equal(http.StatusOK), string(raw))
		got := decode[reconciliationList](raw)
		Expect(got.Days).To(Equal(7))
		Expect(got.Providers).To(HaveLen(2))
		a, b := got.Providers[0], got.Providers[1]
		Expect(a.Name).To(Equal("recon-a"))
		Expect(a.ProviderID).To(Equal(provA))
		Expect(a.Days).To(HaveLen(2), "the day 20 days back is outside the span")
		Expect(a.Days[0].Status).To(Equal("ok"))
		Expect(a.Days[0].Entries).To(Equal(int64(12)))
		Expect(*a.Days[0].ProviderUsd).To(Equal("1.52"))
		Expect(*a.Days[0].DiffUsd).To(Equal("-0.02"))
		Expect(a.Days[1].Status).To(Equal("out_of_tolerance"))
		Expect(b.Name).To(Equal("recon-b"))
		Expect(b.Days).To(HaveLen(1))
		Expect(b.Days[0].Status).To(Equal("error"))
		Expect(b.Days[0].ProviderUsd).To(BeNil(), "no provider figure on an error day")
		Expect(b.Days[0].DiffUsd).To(BeNil())
		Expect(*b.Days[0].Error).To(Equal("the cost API refused the key"))

		By("days widens the span")
		st, raw = e.call(ctx, e.token, http.MethodGet, "/cost-reconciliations?days=31", nil)
		Expect(st).To(Equal(http.StatusOK), string(raw))
		Expect(decode[reconciliationList](raw).Providers[0].Days).To(HaveLen(3))

		By("a span outside 1 to 31 is a bad request")
		st, _ = e.call(ctx, e.token, http.MethodGet, "/cost-reconciliations?days=0", nil)
		Expect(st).To(Equal(http.StatusBadRequest))
		st, _ = e.call(ctx, e.token, http.MethodGet, "/cost-reconciliations?days=32", nil)
		Expect(st).To(Equal(http.StatusBadRequest))

		By("and loses the access the moment the admin is removed")
		_, err = pool.Exec(ctx, `DELETE FROM platform_admins WHERE user_id = $1`, e.user)
		Expect(err).NotTo(HaveOccurred())
		st, _ = e.call(ctx, e.token, http.MethodGet, "/cost-reconciliations", nil)
		Expect(st).To(Equal(http.StatusForbidden))
	})
})
