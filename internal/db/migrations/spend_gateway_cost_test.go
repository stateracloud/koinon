// SPDX-License-Identifier: Apache-2.0

package migrations_test

import (
	"database/sql"
	"io/fs"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pressly/goose/v3"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// 00131 drops the gateway cost (#1668). An entry that the previous gateway driver flagged only for a
// gateway difference is no longer flagged; an entry with another flag reason stays flagged.
var _ = Describe("the gateway cost drop of the spend ledger", func() {
	It("removes the gateway_diff reason and unflags the entries that had no other reason", func(ctx SpecContext) {
		names, err := fs.Glob(migrations.FS, "*_spend_entries_drop_gateway_cost.sql")
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(HaveLen(1))
		version, err := strconv.ParseInt(strings.SplitN(names[0], "_", 2)[0], 10, 64)
		Expect(err).NotTo(HaveOccurred())

		old, err := sql.Open("pgx", pgtest.Run(ctx))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(old.Close)
		provider, err := goose.NewProvider(goose.DialectPostgres, old, migrations.FS)
		Expect(err).NotTo(HaveOccurred())
		_, err = provider.UpTo(ctx, version-1)
		Expect(err).NotTo(HaveOccurred())

		var org string
		Expect(old.QueryRowContext(ctx, `INSERT INTO orgs (slug, display_name, kind, deleted_at) VALUES ('ledger', 'Ledger', 'personal', now()) RETURNING id`).Scan(&org)).To(Succeed())
		const diff = `"gateway_diff": {"cost_usd": "0.20", "gateway_cost_usd": "0.30"}`
		rows := map[string]string{
			// Flagged for the gateway difference only, at ingest and after a settlement that found nothing.
			"only":         `{"price_ref": "default@1#a", ` + diff + `}`,
			"only-settled": `{"price_ref": "default@1#a", ` + diff + `, "settled": {"source": "openrouter", "cost_usd": "0.20"}}`,
			// A second reason keeps the flag.
			"usage-missing":  `{"price_ref": "default@1#a", "usage_missing": true, ` + diff + `}`,
			"usage-partial":  `{"price_ref": "default@1#a", "usage_partial": true, ` + diff + `}`,
			"price-error":    `{"price_error": "bad rate", ` + diff + `}`,
			"provider-diff":  `{"price_ref": "default@1#a", ` + diff + `, "settled": {"provider_diff": {"koinon_cost_usd": "0.20", "provider_cost_usd": "0.40"}}}`,
			"settled-error":  `{"price_ref": "default@1#a", ` + diff + `, "settled": {"price_error": "bad rate"}}`,
			"no-gateway-key": `{"price_ref": "default@1#a", "usage_missing": true}`,
		}
		for id, estimate := range rows {
			_, err := old.ExecContext(ctx, `INSERT INTO spend_entries (org_id, principal, request_id, key_id, model, input_tokens, output_tokens,
				cost_usd, gateway_cost_usd, priced, estimated, estimate, cost_flagged, occurred_at)
				VALUES ($1, 'system', $2, 'k', 'm', 1, 1, 0.20, 0.30, true, false, $3::jsonb, true, now())`, org, id, estimate)
			Expect(err).NotTo(HaveOccurred(), id)
		}
		// An entry that is not flagged stays unflagged, whatever reasons its estimate holds.
		_, err = old.ExecContext(ctx, `INSERT INTO spend_entries (org_id, principal, request_id, key_id, model, input_tokens, output_tokens,
			cost_usd, gateway_cost_usd, priced, estimated, estimate, cost_flagged, occurred_at)
			VALUES ($1, 'system', 'unflagged', 'k', 'm', 1, 1, 0.20, 0.30, true, false, $2::jsonb, false, now())`,
			org, `{"price_ref": "default@1#a", "usage_missing": true, `+diff+`}`)
		Expect(err).NotTo(HaveOccurred())

		_, err = provider.UpTo(ctx, version)
		Expect(err).NotTo(HaveOccurred())

		got := map[string]bool{}
		r, err := old.QueryContext(ctx, `SELECT request_id, cost_flagged, jsonb_exists(estimate, 'gateway_diff') FROM spend_entries WHERE org_id = $1`, org)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = r.Close() }()
		for r.Next() {
			var id string
			var flagged, hasDiff bool
			Expect(r.Scan(&id, &flagged, &hasDiff)).To(Succeed())
			Expect(hasDiff).To(BeFalse(), "%s keeps no gateway_diff reason", id)
			got[id] = flagged
		}
		Expect(r.Err()).NotTo(HaveOccurred())
		Expect(got).To(Equal(map[string]bool{
			"only": false, "only-settled": false,
			"usage-missing": true, "usage-partial": true, "price-error": true, "provider-diff": true, "settled-error": true,
			"no-gateway-key": true, "unflagged": false,
		}))
	})
})
