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

// The format gate and its reporters are deleted (ADR 0097, amendment 2026-12-08), so nothing writes or reads
// component_reports (migration 00102), and a later migration drops it. A release that still writes it cannot use
// that schema, so the migration declares it as the oldest reader (ADR 0085, item 8).
var _ = Describe("the component_reports table", func() {
	regclass := func(ctx SpecContext, db *sql.DB) sql.NullString {
		GinkgoHelper()
		var t sql.NullString
		Expect(db.QueryRowContext(ctx, `SELECT to_regclass('component_reports')::text`).Scan(&t)).To(Succeed())
		return t
	}

	It("does not exist after the migrations", func(ctx SpecContext) {
		Expect(regclass(ctx, db).Valid).To(BeFalse(), "component_reports is still in the schema")
	})

	// An upgrade from a release that has the table, with the gateway's grants of the release before slice 5 and a
	// report row: the migration drops the table and its grants, declares itself the oldest reader, and the grants of
	// each later migrate run without an error and keep the guard's columns on mcp_servers.
	It("is dropped on upgrade with its rows and grants, and GrantGateway runs on the schema without it", func(ctx SpecContext) {
		var drop int64
		names, err := fs.Glob(migrations.FS, "*_drop_component_reports.sql")
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(HaveLen(1), "one migration drops component_reports")
		num, _, _ := strings.Cut(names[0], "_")
		drop, err = strconv.ParseInt(num, 10, 64)
		Expect(err).NotTo(HaveOccurred())

		up, err := sql.Open("pgx", pgtest.Run(ctx))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(up.Close)
		provider, err := goose.NewProvider(goose.DialectPostgres, up, migrations.FS)
		Expect(err).NotTo(HaveOccurred())
		_, err = provider.UpTo(ctx, drop-1)
		Expect(err).NotTo(HaveOccurred())

		g := migrations.GatewayRole
		Expect(pgtest.EnsureRole(ctx, up, g)).To(Succeed())
		for _, stmt := range []string{
			`GRANT SELECT, INSERT ON component_reports TO ` + g,
			`GRANT UPDATE (reads, reported_at) ON component_reports TO ` + g,
			`INSERT INTO component_reports (component, instance, reads) VALUES ('koinon-gateway', 'gw-0', '{mcp-envelope-v2}')`,
		} {
			_, err := up.ExecContext(ctx, stmt)
			Expect(err).NotTo(HaveOccurred(), stmt)
		}

		_, err = provider.Up(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(regclass(ctx, up).Valid).To(BeFalse(), "component_reports is still in the schema")
		var minReader int64
		Expect(up.QueryRowContext(ctx, `SELECT min_reader_version FROM schema_compat`).Scan(&minReader)).To(Succeed())
		Expect(minReader).To(Equal(drop), "a release from before the drop still writes the table")

		for range 2 {
			ok, err := migrations.GrantGateway(ctx, up)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
		}
		var col sql.NullBool
		for _, c := range migrations.GatewayMCPServerColumns {
			Expect(up.QueryRowContext(ctx, `SELECT has_column_privilege($1, 'mcp_servers', $2, 'SELECT')`, g, c).Scan(&col)).To(Succeed())
			Expect(col.Bool).To(BeTrue(), c)
		}
		Expect(up.QueryRowContext(ctx, `SELECT has_column_privilege($1, 'mcp_servers', 'credential', 'SELECT')`, g).Scan(&col)).To(Succeed())
		Expect(col.Bool).To(BeFalse())
	})
})
