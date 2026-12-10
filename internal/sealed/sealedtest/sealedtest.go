// SPDX-License-Identifier: Apache-2.0

// Package sealedtest holds the specs that every owner of a sealed column runs against its declaration
// (ADR 0131). It is for test code.
package sealedtest

import (
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/sealed"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// UUID parses a UUID text for the binding functions of the owners, which take pgtype.UUID.
func UUID(s string) pgtype.UUID {
	var u pgtype.UUID
	if err := u.Scan(s); err != nil || !u.Valid {
		panic(fmt.Sprintf("sealedtest: %q is not a UUID", s))
	}
	return u
}

// ColumnContract registers six specs for the declaration col, against the migrated schema:
//
//  1. the column exists and has type jsonb;
//  2. its row key, its agent column and org_id (unless it is a platform or an Install column) exist;
//  3. its Lost mark is valid SQL for the table (a GatewayOnly column has none);
//  4. its binding is the one the owner's writer binds (binding is that writer's function, with the org and
//     the row as text; nil skips the check for a column with no such function);
//  5. its Secrets function does not panic on input that is empty or not JSON;
//  6. a [sealed.Set] of it accepts it, and counts and walks the empty table without an error.
func ColumnContract(col sealed.Column, binding func(org, row string) secretstore.Binding) {
	ginkgo.Describe("sealed column "+col.String(), ginkgo.Ordered, func() {
		var pool *pgxpool.Pool
		ginkgo.BeforeAll(func(ctx ginkgo.SpecContext) { pool = pgtest.Start(ctx) })

		ginkgo.It("is a jsonb column of its table", func(ctx ginkgo.SpecContext) {
			var typ string
			gomega.Expect(pool.QueryRow(ctx, `SELECT data_type FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2`,
				col.Table, col.Column).Scan(&typ)).To(gomega.Succeed(), "the table has no such column")
			gomega.Expect(typ).To(gomega.Equal("jsonb"))
		})

		ginkgo.It("has the columns that name its rows", func(ctx ginkgo.SpecContext) {
			names := []string{col.RowKey()}
			if !col.Platform && !col.Install {
				names = append(names, "org_id")
			}
			if col.Agent != "" {
				names = append(names, col.Agent)
			}
			if col.Platform {
				names = []string{"singleton"}
			}
			for _, n := range names {
				var one int
				gomega.Expect(pool.QueryRow(ctx, `SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2`,
					col.Table, n).Scan(&one)).To(gomega.Succeed(), "%s has no column %s", col.Table, n)
			}
		})

		ginkgo.It("has a Lost mark that is valid SQL", func(ctx ginkgo.SpecContext) {
			if col.GatewayOnly {
				ginkgo.Skip("keys forget never reads a column sealed to the gateway key")
			}
			err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET %s WHERE false`, col.Table, col.LostSet()))
				return err
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(col.Lost.Summary).NotTo(gomega.BeEmpty())
		})

		ginkgo.It("binds what the owner's writer binds", func() {
			if binding == nil {
				ginkgo.Skip("the owner has no binding function for this column")
			}
			org, row := "7a1c2f3e-0b5d-4c6a-8e9f-1a2b3c4d5e6f", "0d9e8c7b-6a5f-4e3d-9c2b-1a0f9e8d7c6b"
			switch {
			case col.Platform:
				org, row = sealed.PlatformName, sealed.PlatformName
			case col.Install:
				org = sealed.PlatformName
			}
			gomega.Expect(col.Binding(org, row)).To(gomega.Equal(binding(org, row)))
			gomega.Expect(col.Binding(org, row).Table).To(gomega.Equal(col.Table))
			gomega.Expect(col.Binding(org, row).Column).To(gomega.Equal(col.Column))
		})

		ginkgo.It("reads a value that is empty or not JSON without a panic", func() {
			if col.Secrets == nil {
				ginkgo.Skip("the column holds no credential (it has no Secrets)")
			}
			for _, in := range [][]byte{nil, []byte(""), []byte("not json"), []byte("[1,2]"), []byte("null")} {
				gomega.Expect(func() { _ = col.Secrets(in) }).NotTo(gomega.Panic())
			}
		})

		ginkgo.It("is accepted by a Set that counts and walks the table", func(ctx ginkgo.SpecContext) {
			set, err := sealed.NewSet(col)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			usage, err := set.Usage(ctx, pool)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(usage).NotTo(gomega.BeNil())
			_, err = set.Any(ctx, pool)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			rep := set.Read(ctx, pool, func(secretstore.Binding, []byte) error { return nil })
			gomega.Expect(rep.Failures).To(gomega.BeEmpty())
		})
	})
}
