// SPDX-License-Identifier: Apache-2.0

package installid_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/installid"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// roleSeq makes role names unique: roles belong to the whole server, and specs share one under
// KOINON_PGTEST_DSN.
var roleSeq atomic.Int64

var _ = Describe("the install ID", func() {
	open := func(ctx SpecContext, dsn string) *pgxpool.Pool {
		GinkgoHelper()
		pool, err := pgxpool.New(ctx, dsn)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
		return pool
	}

	It("is a UUID a migration writes once, different for every database it migrates", func(ctx SpecContext) {
		a, b := open(ctx, pgtest.Run(ctx)), open(ctx, pgtest.Run(ctx))
		for _, p := range []*pgxpool.Pool{a, b} {
			_, err := installid.Read(ctx, p)
			Expect(err).To(MatchError(installid.ErrNotMigrated))
			pgtest.Migrate(ctx, p.Config().ConnString())
		}
		idA, err := installid.Read(ctx, a)
		Expect(err).NotTo(HaveOccurred())
		Expect(secretstore.ValidInstallID(idA)).To(BeTrue(), idA)
		Expect(installid.Read(ctx, a)).To(Equal(idA), "it does not change")
		Expect(installid.Read(ctx, b)).NotTo(Equal(idA), "another database is another install")

		By("migrating again changes nothing")
		pgtest.Migrate(ctx, a.Config().ConnString())
		Expect(installid.Read(ctx, a)).To(Equal(idA))
	})

	It("cannot be changed, deleted or truncated, nor a second one added", func(ctx SpecContext) {
		pool := pgtest.Start(ctx)
		id, err := installid.Read(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		for _, stmt := range []string{
			`UPDATE install_identity SET install_id = gen_random_uuid()`,
			`DELETE FROM install_identity`,
			`TRUNCATE install_identity`,
			`INSERT INTO install_identity (singleton, install_id) VALUES (true, gen_random_uuid())`,
			`INSERT INTO install_identity (singleton, install_id) VALUES (false, gen_random_uuid())`,
		} {
			_, err := pool.Exec(ctx, stmt)
			Expect(err).To(HaveOccurred(), stmt)
		}
		Expect(installid.Read(ctx, pool)).To(Equal(id))
	})

	It("is read by a source once and kept; a read before the migration is not kept", func(ctx SpecContext) {
		dsn := pgtest.Run(ctx)
		pool := open(ctx, dsn)
		src := installid.Source(pool)
		_, err := src(ctx)
		Expect(err).To(MatchError(installid.ErrNotMigrated))

		pgtest.Migrate(ctx, dsn)
		id, err := src(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(installid.Read(ctx, pool)).To(Equal(id))

		pool.Close()
		Expect(src(ctx)).To(Equal(id), "kept: the database is not asked again")
	})

	Describe("the bound-only marker (old issue 615)", func() {
		It("is not set after the migrations, is set once, and keeps its first setting", func(ctx SpecContext) {
			pool := pgtest.Start(ctx)
			b, err := installid.ReadBoundOnly(ctx, pool)
			Expect(err).NotTo(HaveOccurred())
			Expect(b.Set).To(BeFalse())

			set, err := installid.SetBoundOnly(ctx, pool, secretstore.BoundOnlyFirstInstall)
			Expect(err).NotTo(HaveOccurred())
			Expect(set.Set).To(BeTrue())
			Expect(set.How).To(Equal(secretstore.BoundOnlyFirstInstall))
			Expect(set.At).NotTo(BeZero())

			By("setting it again changes nothing: the app has no way to change or clear it")
			again, err := installid.Marker{DB: pool}.SetBoundOnly(ctx, secretstore.BoundOnlyRewrap)
			Expect(err).NotTo(HaveOccurred())
			Expect(again).To(Equal(set))
		})

		It("cannot be cleared or changed in the database", func(ctx SpecContext) {
			pool := pgtest.Start(ctx)
			set, err := installid.SetBoundOnly(ctx, pool, secretstore.BoundOnlyRewrap)
			Expect(err).NotTo(HaveOccurred())
			for _, stmt := range []string{
				`DELETE FROM kek_bound_only`,
				`TRUNCATE kek_bound_only`,
				`UPDATE kek_bound_only SET set_by = 'first-install'`,
				`UPDATE kek_bound_only SET set_at = now() - interval '1 day'`,
				`INSERT INTO kek_bound_only (singleton, set_by) VALUES (false, 'rewrap-unbound')`,
				`INSERT INTO kek_bound_only (set_by) VALUES ('cleared')`,
			} {
				_, err := pool.Exec(ctx, stmt)
				Expect(err).To(HaveOccurred(), stmt)
			}
			Expect(installid.ReadBoundOnly(ctx, pool)).To(Equal(set))
		})

		It("is read by a source on every call until it is set, then kept", func(ctx SpecContext) {
			dsn := pgtest.Run(ctx)
			pool := open(ctx, dsn)
			src := installid.BoundOnlySource(pool)
			_, err := src(ctx)
			Expect(err).To(MatchError(installid.ErrNotMigrated), "fail closed before the migration")

			pgtest.Migrate(ctx, dsn)
			b, err := src(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(b.Set).To(BeFalse())

			By("a process that read it unset sees it set on its next load")
			set, err := installid.SetBoundOnly(ctx, pool, secretstore.BoundOnlyRewrap)
			Expect(err).NotTo(HaveOccurred())
			Expect(src(ctx)).To(Equal(set))

			pool.Close()
			Expect(src(ctx)).To(Equal(set), "kept: it is never cleared")
		})
	})

	It("is waited for while the database is not migrated, as the key-admin Job does on a new install", func(ctx SpecContext) {
		dsn := pgtest.Run(ctx)
		pool := open(ctx, dsn)
		type result struct {
			id  string
			err error
		}
		got := make(chan result, 1)
		go func() {
			defer GinkgoRecover()
			id, err := installid.Wait(ctx, pool, 20*time.Millisecond)
			got <- result{id, err}
		}()
		Consistently(got).WithTimeout(200 * time.Millisecond).ShouldNot(Receive())
		pgtest.Migrate(ctx, dsn)
		var r result
		Eventually(got).WithTimeout(30 * time.Second).Should(Receive(&r))
		Expect(r.err).NotTo(HaveOccurred())
		Expect(installid.Read(ctx, pool)).To(Equal(r.id))

		By("it gives up when its context ends")
		unmigrated := open(ctx, pgtest.Run(ctx))
		_, err := installid.Read(ctx, unmigrated)
		Expect(err).To(MatchError(installid.ErrNotMigrated))
		short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		// The deadline may end the wait between reads or in one: either way the error says so.
		id, err := installid.Wait(short, unmigrated, 20*time.Millisecond)
		Expect(err).To(MatchError(context.DeadlineExceeded))
		Expect(id).To(BeEmpty())
	})

	Describe("waiting as a login role", func() {
		const password = "koinon_test_not-a-real-password"
		// asRole makes a login role without grants on a migrated database and returns a pool for it.
		asRole := func(ctx SpecContext) (admin, role *pgxpool.Pool, name string) {
			GinkgoHelper()
			admin = pgtest.Start(ctx)
			name = fmt.Sprintf("installid_waiter_%d_%d", os.Getpid(), roleSeq.Add(1))
			_, err := admin.Exec(ctx, `CREATE ROLE `+name+` LOGIN PASSWORD '`+password+`'`)
			Expect(err).NotTo(HaveOccurred())
			// Registered after pgtest.Start, so it runs while the admin pool is still open.
			DeferCleanup(func(ctx SpecContext) {
				_, _ = admin.Exec(ctx, `DROP OWNED BY `+name)
				_, _ = admin.Exec(ctx, `DROP ROLE IF EXISTS `+name)
			})
			cfg, err := pgxpool.ParseConfig(admin.Config().ConnString())
			Expect(err).NotTo(HaveOccurred())
			cfg.ConnConfig.User, cfg.ConnConfig.Password = name, password
			role, err = pgxpool.NewWithConfig(ctx, cfg)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(role.Close)
			return admin, role, name
		}

		It("waits for the grants while the tables exist, then returns the install ID", func(ctx SpecContext) {
			admin, role, name := asRole(ctx)
			want, err := installid.Read(ctx, admin)
			Expect(err).NotTo(HaveOccurred())

			type result struct {
				id  string
				err error
			}
			got := make(chan result, 1)
			go func() {
				defer GinkgoRecover()
				id, err := installid.Wait(ctx, role, 20*time.Millisecond)
				got <- result{id, err}
			}()
			Consistently(got).WithTimeout(300 * time.Millisecond).ShouldNot(Receive())

			By("granting the role the two tables")
			_, err = admin.Exec(ctx, `GRANT SELECT ON install_identity, kek_bound_only TO `+name)
			Expect(err).NotTo(HaveOccurred())
			var r result
			Eventually(got).WithTimeout(30 * time.Second).Should(Receive(&r))
			Expect(r.err).NotTo(HaveOccurred())
			Expect(r.id).To(Equal(want))
		})

		It("gives up with the privilege error when its context ends first", func(ctx SpecContext) {
			_, role, _ := asRole(ctx)
			// The context ends when the role is refused, not on a timer: no timing decides the spec.
			short, cancel := context.WithCancel(ctx)
			defer cancel()
			id, err := installid.Wait(short, cancelOnRefusal{DBTX: role, cancel: cancel}, 20*time.Millisecond)
			Expect(err).To(MatchError(context.Canceled))
			var pgErr *pgconn.PgError
			Expect(errors.As(err, &pgErr)).To(BeTrue(), "the last read's error is wrapped: %v", err)
			Expect(pgErr.Code).To(Equal("42501"))
			Expect(id).To(BeEmpty())
		})

		It("keeps the privilege error when its context ends inside a later read", func(ctx SpecContext) {
			short, cancel := context.WithCancel(ctx)
			defer cancel()
			db := &refuseThenBlock{cancel: cancel}
			id, err := installid.Wait(short, db, 20*time.Millisecond)
			Expect(err).To(MatchError(context.Canceled))
			var pgErr *pgconn.PgError
			Expect(errors.As(err, &pgErr)).To(BeTrue(), "the earlier refusal is wrapped: %v", err)
			Expect(pgErr.Code).To(Equal("42501"))
			Expect(id).To(BeEmpty())
		})

		It("returns at once on a server error that is neither a missing table nor a missing privilege", func(ctx SpecContext) {
			start := time.Now()
			id, err := installid.Wait(ctx, failingDB{&pgconn.PgError{Code: "57P01"}}, time.Minute)
			var pgErr *pgconn.PgError
			Expect(errors.As(err, &pgErr)).To(BeTrue(), "%v", err)
			Expect(pgErr.Code).To(Equal("57P01"))
			Expect(id).To(BeEmpty())
			Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second))
		})

		It("returns at once on any other error", func(ctx SpecContext) {
			_, role, _ := asRole(ctx)
			role.Close() // a closed pool fails with a non-retryable error
			start := time.Now()
			id, err := installid.Wait(ctx, role, time.Minute)
			Expect(err).To(HaveOccurred())
			Expect(err).NotTo(MatchError(installid.ErrNotMigrated))
			Expect(id).To(BeEmpty())
			Expect(time.Since(start)).To(BeNumerically("<", 10*time.Second))
		})
	})
})

// failingDB is a store.DBTX whose every query fails with err.
type failingDB struct{ err error }

var _ store.DBTX = failingDB{}

func (f failingDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, f.err
}

func (f failingDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, f.err }

func (f failingDB) QueryRow(context.Context, string, ...any) pgx.Row { return errRow(f) }

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// cancelOnRefusal ends the context of the wait as soon as a read of db fails with a privilege error.
type cancelOnRefusal struct {
	store.DBTX
	cancel context.CancelFunc
}

func (c cancelOnRefusal) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return refusalRow{Row: c.DBTX.QueryRow(ctx, sql, args...), cancel: c.cancel}
}

type refusalRow struct {
	pgx.Row
	cancel context.CancelFunc
}

func (r refusalRow) Scan(dest ...any) error {
	err := r.Row.Scan(dest...)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42501" {
		r.cancel()
	}
	return err
}

// refuseThenBlock refuses the first read with a privilege error. The next read ends the context and
// fails with its error, like a query that the deadline cuts.
type refuseThenBlock struct {
	cancel context.CancelFunc
	calls  atomic.Int32
}

var _ store.DBTX = (*refuseThenBlock)(nil)

func (b *refuseThenBlock) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, b.fail(context.Background())
}

func (b *refuseThenBlock) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return nil, b.fail(ctx)
}

func (b *refuseThenBlock) QueryRow(ctx context.Context, _ string, _ ...any) pgx.Row {
	return errRow{b.fail(ctx)}
}

func (b *refuseThenBlock) fail(ctx context.Context) error {
	if b.calls.Add(1) == 1 {
		return &pgconn.PgError{Code: "42501"}
	}
	b.cancel()
	return ctx.Err()
}
