// SPDX-License-Identifier: Apache-2.0

package sealed_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/sealed"
	"github.com/stateracloud/koinon/internal/secretstore"
)

var (
	org1 = "00000000-0000-0000-0000-0000000000a1"
	org2 = "00000000-0000-0000-0000-0000000000a2"
	row1 = "00000000-0000-0000-0000-000000000001"
	row2 = "00000000-0000-0000-0000-000000000002"
	row3 = "00000000-0000-0000-0000-000000000003"

	items = sealed.Column{Table: "sealed_items", Column: "envelope", Lost: sealed.Lost{Mark: "lost_at = now()", Summary: "items"}}
	// others is keyed by a text slot and names its agent; its lost rows are named after both.
	others = sealed.Column{
		Table: "sealed_others", Column: "envelope", Key: "slot", Agent: "agent",
		Lost:     sealed.Lost{Mark: "state = 'lost'", Summary: "others"},
		LostName: func(row, agent string) string { return agent + "/" + row },
	}
	platform = sealed.Column{Table: "sealed_platform", Column: "envelope", Platform: true, Lost: sealed.Lost{Mark: "lost_at = now()", Summary: "platform"}}
	// gatewayOnly names a table that does not exist: a verb that read it would fail.
	gatewayOnly = sealed.Column{Table: "sealed_gateway_only", Column: "envelope", GatewayOnly: true}
	// install is a GatewayOnly column of an install-wide table, named by its kid (the passport signing keys).
	install = sealed.Column{Table: "sealed_install", Column: "envelope", Key: "kid", GatewayOnly: true, Install: true}
)

func env(kek string) string { return fmt.Sprintf(`{"fmt":1,"kek_id":%q}`, kek) }

func putItem(ctx context.Context, org, id, envelope string) {
	GinkgoHelper()
	var e any
	if envelope != "" {
		e = envelope
	}
	_, err := pool.Exec(ctx, `INSERT INTO sealed_items (org_id, id, envelope) VALUES ($1, $2, $3)`, org, id, e)
	Expect(err).NotTo(HaveOccurred())
}

func stored(ctx context.Context, org, id string) (s *string) {
	GinkgoHelper()
	Expect(pool.QueryRow(ctx, `SELECT envelope::text FROM sealed_items WHERE org_id = $1 AND id = $2`, org, id).Scan(&s)).To(Succeed())
	return s
}

func newSet(cols ...sealed.Column) *sealed.Set {
	GinkgoHelper()
	s, err := sealed.NewSet(cols...)
	Expect(err).NotTo(HaveOccurred())
	return s
}

var _ = Describe("NewSet", func() {
	It("refuses an empty list", func() {
		_, err := sealed.NewSet()
		Expect(err).To(MatchError(ContainSubstring("at least one")))
	})
	It("refuses a name that is not a plain identifier", func() {
		bad := items
		bad.Table = "sealed_items; DROP TABLE x"
		_, err := sealed.NewSet(bad)
		Expect(err).To(MatchError(ContainSubstring("not a plain SQL identifier")))
		bad = items
		bad.Key = "id, 1"
		_, err = sealed.NewSet(bad)
		Expect(err).To(HaveOccurred())
	})
	It("refuses a column listed twice", func() {
		_, err := sealed.NewSet(items, others, items)
		Expect(err).To(MatchError(ContainSubstring("listed twice")))
	})
	It("refuses a column with no Lost rule", func() {
		bad := items
		bad.Lost = sealed.Lost{Summary: "items"}
		_, err := sealed.NewSet(bad)
		Expect(err).To(MatchError(ContainSubstring("no Lost mark")))
		bad.Lost = sealed.Lost{Mark: "lost_at = now()"}
		_, err = sealed.NewSet(bad)
		Expect(err).To(MatchError(ContainSubstring("no Lost mark")))
	})
	It("refuses a platform column with a Key or an Agent", func() {
		bad := platform
		bad.Key = "id"
		_, err := sealed.NewSet(bad)
		Expect(err).To(MatchError(ContainSubstring("platform column")))
	})
	It("refuses a GatewayOnly column with a Lost rule, Secrets or Platform", func() {
		for _, bad := range []sealed.Column{
			{Table: "gw_items", Column: "envelope", GatewayOnly: true, Lost: sealed.Lost{Mark: "lost_at = now()", Summary: "gw"}},
			{Table: "gw_items", Column: "envelope", GatewayOnly: true, Secrets: sealed.WholeSecret},
			{Table: "gw_items", Column: "envelope", GatewayOnly: true, Platform: true},
		} {
			_, err := sealed.NewSet(bad)
			Expect(err).To(MatchError(ContainSubstring("GatewayOnly")))
		}
		Expect(sealed.NewSet(gatewayOnly)).NotTo(BeNil(), "it needs no Lost rule")
	})
	It("refuses an Install column that is not GatewayOnly, or that has an Agent", func() {
		for _, bad := range []sealed.Column{
			{Table: "inst_items", Column: "envelope", Key: "kid", Install: true, Lost: sealed.Lost{Mark: "lost_at = now()", Summary: "inst"}},
			{Table: "inst_items", Column: "envelope", Key: "kid", GatewayOnly: true, Install: true, Agent: "agent_id"},
		} {
			_, err := sealed.NewSet(bad)
			Expect(err).To(MatchError(ContainSubstring("Install")))
		}
		Expect(sealed.NewSet(install)).NotTo(BeNil())
	})
	It("keeps its own copy of the list", func() {
		in := []sealed.Column{items, others}
		s := newSet(in...)
		in[0].Table = "changed"
		out := s.Columns()
		out[1].Table = "changed"
		Expect(s.Columns()[0].Table).To(Equal("sealed_items"))
		Expect(s.Columns()[1].Table).To(Equal("sealed_others"))
	})
})

var _ = Describe("Column", func() {
	It("binds the table, the column and the row, and the platform as itself", func() {
		Expect(items.Binding(org1, row1)).To(Equal(secretstore.Binding{OrgID: org1, Table: "sealed_items", RowID: row1, Column: "envelope"}))
		Expect(platform.Binding("x", "y")).To(Equal(secretstore.Binding{OrgID: "platform", Table: "sealed_platform", RowID: "platform", Column: "envelope"}))
		Expect(items.RowKey()).To(Equal("id"))
		Expect(others.RowKey()).To(Equal("slot"))
	})
	It("binds a column of the install to the org platform and to its row", func() {
		Expect(install.Binding(org1, "kid-1")).To(Equal(secretstore.Binding{OrgID: "platform", Table: "sealed_install", RowID: "kid-1", Column: "envelope"}))
	})
})

var _ = Describe("Usage and Any", func() {
	It("counts the KEK envelopes per KEK and skips v2 values and NULLs", func(ctx SpecContext) {
		putItem(ctx, org1, row1, env("kek-a"))
		putItem(ctx, org1, row2, env("kek-a"))
		putItem(ctx, org2, row1, env("kek-b"))
		putItem(ctx, org2, row2, `{"fmt":2}`)
		putItem(ctx, org2, row3, "")
		got, err := newSet(items).Usage(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(map[string]int{"kek-a": 2, "kek-b": 1}))
	})
	It("tells whether any value needs a KEK", func(ctx SpecContext) {
		s := newSet(items, platform)
		Expect(s.Any(ctx, pool)).To(BeFalse())
		putItem(ctx, org1, row1, `{"fmt":2}`)
		Expect(s.Any(ctx, pool)).To(BeFalse(), "a v2 value needs no KEK")
		_, err := pool.Exec(ctx, `INSERT INTO sealed_platform (envelope) VALUES ($1)`, env("kek-a"))
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Any(ctx, pool)).To(BeTrue(), "the platform column counts")
	})
})

// A GatewayOnly column holds no KEK value, and koinon-api, which runs the verbs, cannot read it (ADR 0096 A1.4).
var _ = Describe("a GatewayOnly column", func() {
	It("is listed but read by no verb", func(ctx SpecContext) {
		putItem(ctx, org1, row1, env("kek-a"))
		s := newSet(items, gatewayOnly)
		Expect(s.Columns()).To(HaveLen(2))
		usage, err := s.Usage(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		Expect(usage).To(Equal(map[string]int{"kek-a": 1}))
		Expect(s.Any(ctx, pool)).To(BeTrue())
		Expect(s.Read(ctx, pool, func(secretstore.Binding, []byte) error { return nil })).To(Equal(sealed.Report{Seen: 1}))
		Expect(s.Rewrite(ctx, pool, func(secretstore.Binding, []byte) ([]byte, error) { return nil, nil })).To(Equal(sealed.Report{Seen: 1}))
		orgs, err := s.Orgs(ctx, pool, "kek-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(orgs).To(HaveLen(1))
		err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			lost, err := s.Forget(ctx, tx, orgs[0], "kek-a")
			Expect(lost).To(HaveLen(1))
			return err
		})
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("Read", func() {
	It("walks the columns in Set order and the rows by org and key", func(ctx SpecContext) {
		putItem(ctx, org2, row1, env("kek-a"))
		putItem(ctx, org1, row2, env("kek-a"))
		putItem(ctx, org1, row1, env("kek-a"))
		_, err := pool.Exec(ctx, `INSERT INTO sealed_others (org_id, slot, envelope) VALUES ($1, 'b', $2), ($1, 'a', $2)`, org1, env("kek-a"))
		Expect(err).NotTo(HaveOccurred())
		var seen []string
		rep := newSet(others, items).Read(ctx, pool, func(b secretstore.Binding, _ []byte) error {
			seen = append(seen, b.Table+"/"+b.OrgID+"/"+b.RowID)
			return nil
		})
		Expect(rep.Failures).To(BeEmpty())
		Expect(rep.Seen).To(Equal(5))
		Expect(seen).To(Equal([]string{
			"sealed_others/" + org1 + "/a", "sealed_others/" + org1 + "/b",
			"sealed_items/" + org1 + "/" + row1, "sealed_items/" + org1 + "/" + row2, "sealed_items/" + org2 + "/" + row1,
		}))
	})
	It("skips v2 values and reads the platform row under its own name", func(ctx SpecContext) {
		putItem(ctx, org1, row1, `{"fmt":2}`)
		_, err := pool.Exec(ctx, `INSERT INTO sealed_platform (envelope) VALUES ($1)`, env("kek-a"))
		Expect(err).NotTo(HaveOccurred())
		var got []secretstore.Binding
		rep := newSet(items, platform).Read(ctx, pool, func(b secretstore.Binding, raw []byte) error {
			got = append(got, b)
			Expect(string(raw)).To(ContainSubstring("kek-a"))
			return nil
		})
		Expect(rep.Failures).To(BeEmpty())
		Expect(got).To(Equal([]secretstore.Binding{{OrgID: "platform", Table: "sealed_platform", RowID: "platform", Column: "envelope"}}))
	})
	It("skips a row that was deleted or cleared during the walk", func(ctx SpecContext) {
		putItem(ctx, org1, row1, env("kek-a"))
		putItem(ctx, org1, row2, env("kek-a"))
		putItem(ctx, org1, row3, env("kek-a"))
		var seen []string
		rep := newSet(items).Read(ctx, pool, func(b secretstore.Binding, _ []byte) error {
			seen = append(seen, b.RowID)
			if b.RowID == row1 {
				_, err := pool.Exec(ctx, `DELETE FROM sealed_items WHERE id = $1`, row2)
				Expect(err).NotTo(HaveOccurred())
				_, err = pool.Exec(ctx, `UPDATE sealed_items SET envelope = NULL WHERE id = $1`, row3)
				Expect(err).NotTo(HaveOccurred())
			}
			return nil
		})
		Expect(rep.Failures).To(BeEmpty())
		Expect(seen).To(Equal([]string{row1}))
	})
	It("records a failed row and goes on", func(ctx SpecContext) {
		putItem(ctx, org1, row1, env("kek-a"))
		putItem(ctx, org1, row2, env("kek-a"))
		boom := errors.New("boom")
		rep := newSet(items).Read(ctx, pool, func(b secretstore.Binding, _ []byte) error {
			if b.RowID == row1 {
				return boom
			}
			return nil
		})
		Expect(rep.Seen).To(Equal(1))
		Expect(rep.Failures).To(HaveLen(1))
		Expect(rep.Failures[0].Row.ID).To(Equal(row1))
		Expect(rep.Failures[0].Err).To(MatchError(boom))
	})
	It("records a column it cannot list and stops there", func(ctx SpecContext) {
		missing := sealed.Column{Table: "sealed_missing", Column: "envelope", Lost: items.Lost}
		putItem(ctx, org1, row1, env("kek-a"))
		rep := newSet(missing, items).Read(ctx, pool, func(secretstore.Binding, []byte) error { return nil })
		Expect(rep.Failures).To(HaveLen(1))
		Expect(rep.Failures[0].Row.Column.Table).To(Equal("sealed_missing"))
		Expect(rep.Failures[0].Row.ID).To(BeEmpty())
		Expect(rep.Seen).To(BeZero())
	})
})

var _ = Describe("Rewrite", func() {
	It("writes the new bytes, and leaves a row alone when the function returns nil", func(ctx SpecContext) {
		putItem(ctx, org1, row1, env("kek-a"))
		putItem(ctx, org1, row2, env("kek-a"))
		rep := newSet(items).Rewrite(ctx, pool, func(b secretstore.Binding, _ []byte) ([]byte, error) {
			if b.RowID == row2 {
				return nil, nil
			}
			return []byte(env("kek-b")), nil
		})
		Expect(rep.Failures).To(BeEmpty())
		Expect(rep.Seen).To(Equal(2))
		Expect(rep.Changed).To(Equal(1))
		Expect(*stored(ctx, org1, row1)).To(MatchJSON(env("kek-b")))
		Expect(*stored(ctx, org1, row2)).To(MatchJSON(env("kek-a")))
	})
	It("holds the row lock while the function runs", func(ctx SpecContext) {
		putItem(ctx, org1, row1, env("kek-a"))
		var lockErr error
		rep := newSet(items).Rewrite(ctx, pool, func(secretstore.Binding, []byte) ([]byte, error) {
			// A second connection tries to lock the same row without waiting: it must be refused.
			conn, err := pool.Acquire(ctx)
			Expect(err).NotTo(HaveOccurred())
			defer conn.Release()
			_, lockErr = conn.Exec(ctx, `SELECT 1 FROM sealed_items WHERE id = $1 FOR UPDATE NOWAIT`, row1)
			return nil, nil
		})
		Expect(rep.Failures).To(BeEmpty())
		var pgErr *pgconn.PgError
		Expect(errors.As(lockErr, &pgErr)).To(BeTrue(), "got %v", lockErr)
		Expect(pgErr.Code).To(Equal("55P03"))
	})
	It("makes a second writer wait until the row is written", func(ctx SpecContext) {
		putItem(ctx, org1, row1, env("kek-a"))
		started := make(chan struct{})
		release := make(chan struct{})
		done := make(chan time.Duration, 1)
		go func() {
			defer GinkgoRecover()
			<-started
			t0 := time.Now()
			_, err := pool.Exec(ctx, `UPDATE sealed_items SET lost_at = now() WHERE id = $1`, row1)
			Expect(err).NotTo(HaveOccurred())
			done <- time.Since(t0)
		}()
		go func() { time.Sleep(300 * time.Millisecond); close(release) }()
		newSet(items).Rewrite(ctx, pool, func(secretstore.Binding, []byte) ([]byte, error) {
			close(started)
			<-release
			return []byte(env("kek-b")), nil
		})
		Expect(<-done).To(BeNumerically(">=", 250*time.Millisecond))
	})
	It("skips a row that was deleted or cleared during the walk", func(ctx SpecContext) {
		putItem(ctx, org1, row1, env("kek-a"))
		putItem(ctx, org1, row2, env("kek-a"))
		putItem(ctx, org1, row3, env("kek-a"))
		var seen []string
		rep := newSet(items).Rewrite(ctx, pool, func(b secretstore.Binding, _ []byte) ([]byte, error) {
			seen = append(seen, b.RowID)
			if b.RowID == row1 {
				_, err := pool.Exec(ctx, `DELETE FROM sealed_items WHERE id = $1`, row2)
				Expect(err).NotTo(HaveOccurred())
				_, err = pool.Exec(ctx, `UPDATE sealed_items SET envelope = NULL WHERE id = $1`, row3)
				Expect(err).NotTo(HaveOccurred())
			}
			return []byte(env("kek-b")), nil
		})
		Expect(rep.Failures).To(BeEmpty())
		Expect(seen).To(Equal([]string{row1}))
		Expect(rep.Changed).To(Equal(1))
		Expect(stored(ctx, org1, row3)).To(BeNil(), "a cleared row stays cleared")
	})
	It("records a failed row, rolls it back and goes on", func(ctx SpecContext) {
		putItem(ctx, org1, row1, env("kek-a"))
		putItem(ctx, org1, row2, env("kek-a"))
		boom := errors.New("boom")
		rep := newSet(items).Rewrite(ctx, pool, func(b secretstore.Binding, _ []byte) ([]byte, error) {
			if b.RowID == row1 {
				return nil, boom
			}
			return []byte(env("kek-b")), nil
		})
		Expect(rep.Failures).To(HaveLen(1))
		Expect(rep.Failures[0].Err).To(MatchError(boom))
		Expect(rep.Changed).To(Equal(1))
		Expect(*stored(ctx, org1, row1)).To(MatchJSON(env("kek-a")))
		Expect(*stored(ctx, org1, row2)).To(MatchJSON(env("kek-b")))
	})
	It("never hands a v2 value to the function", func(ctx SpecContext) {
		putItem(ctx, org1, row1, `{"fmt":2}`)
		called := false
		rep := newSet(items).Rewrite(ctx, pool, func(secretstore.Binding, []byte) ([]byte, error) { called = true; return nil, nil })
		Expect(called).To(BeFalse())
		Expect(rep.Seen).To(BeZero())
	})
	It("rewrites the platform row under its own binding", func(ctx SpecContext) {
		_, err := pool.Exec(ctx, `INSERT INTO sealed_platform (envelope) VALUES ($1)`, env("kek-a"))
		Expect(err).NotTo(HaveOccurred())
		var b secretstore.Binding
		rep := newSet(platform).Rewrite(ctx, pool, func(in secretstore.Binding, _ []byte) ([]byte, error) {
			b = in
			return []byte(env("kek-b")), nil
		})
		Expect(rep.Failures).To(BeEmpty())
		Expect(rep.Changed).To(Equal(1))
		Expect(b.OrgID).To(Equal("platform"))
		var got string
		Expect(pool.QueryRow(ctx, `SELECT envelope::text FROM sealed_platform`).Scan(&got)).To(Succeed())
		Expect(got).To(MatchJSON(env("kek-b")))
	})
})

var _ = Describe("Orgs and Forget", func() {
	uuid := func(s string) pgtype.UUID {
		var u pgtype.UUID
		Expect(u.Scan(s)).To(Succeed())
		return u
	}
	BeforeEach(func(ctx SpecContext) {
		putItem(ctx, org2, row1, env("kek-a"))
		putItem(ctx, org1, row1, env("kek-a"))
		putItem(ctx, org1, row2, env("kek-b"))
		_, err := pool.Exec(ctx, `INSERT INTO sealed_others (org_id, slot, agent, envelope) VALUES ($1, 's1', $2, $3), ($1, 's2', $2, $4)`, org1, row3, env("kek-a"), env("kek-b"))
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `INSERT INTO sealed_platform (envelope) VALUES ($1)`, env("kek-a"))
		Expect(err).NotTo(HaveOccurred())
	})
	It("lists the orgs sealed with a KEK once each, in order, and not the platform", func(ctx SpecContext) {
		s := newSet(items, others, platform)
		Expect(s.Orgs(ctx, pool, "kek-a")).To(Equal([]pgtype.UUID{uuid(org1), uuid(org2)}))
		Expect(s.Orgs(ctx, pool, "kek-b")).To(Equal([]pgtype.UUID{uuid(org1)}))
		Expect(s.Orgs(ctx, pool, "kek-zzz")).To(BeEmpty())
		Expect(newSet(platform).Orgs(ctx, pool, "kek-a")).To(BeEmpty())
	})
	It("marks the values of one org lost in Set order, clears them and names the rows", func(ctx SpecContext) {
		var lost []sealed.LostRow
		Expect(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) (err error) {
			lost, err = newSet(others, items, platform).Forget(ctx, tx, uuid(org1), "kek-a")
			return err
		})).To(Succeed())
		Expect(lost).To(HaveLen(2))
		Expect(lost[0].Column.Table).To(Equal("sealed_others"))
		Expect(lost[0].Name).To(Equal(row3 + "/s1"))
		Expect(lost[0].Agent).To(Equal(row3))
		Expect(lost[1].Column.Table).To(Equal("sealed_items"))
		Expect(lost[1].Name).To(Equal(row1))
		Expect(lost[1].Agent).To(BeEmpty())

		Expect(stored(ctx, org1, row1)).To(BeNil())
		var lostAt *time.Time
		Expect(pool.QueryRow(ctx, `SELECT lost_at FROM sealed_items WHERE org_id = $1 AND id = $2`, org1, row1).Scan(&lostAt)).To(Succeed())
		Expect(lostAt).NotTo(BeNil())
		var state string
		Expect(pool.QueryRow(ctx, `SELECT state FROM sealed_others WHERE slot = 's1'`).Scan(&state)).To(Succeed())
		Expect(state).To(Equal("lost"))
	})
	It("leaves other KEKs, other orgs and the platform alone", func(ctx SpecContext) {
		Expect(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := newSet(items, others, platform).Forget(ctx, tx, uuid(org1), "kek-a")
			return err
		})).To(Succeed())
		Expect(*stored(ctx, org1, row2)).To(MatchJSON(env("kek-b")))
		Expect(*stored(ctx, org2, row1)).To(MatchJSON(env("kek-a")))
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM sealed_platform WHERE envelope IS NOT NULL`).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(1))
		var state string
		Expect(pool.QueryRow(ctx, `SELECT state FROM sealed_others WHERE slot = 's2'`).Scan(&state)).To(Succeed())
		Expect(state).To(Equal("new"))
	})
	It("changes nothing the caller rolls back", func(ctx SpecContext) {
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			lost, err := newSet(items).Forget(ctx, tx, uuid(org1), "kek-a")
			Expect(lost).To(HaveLen(1))
			Expect(err).NotTo(HaveOccurred())
			return errors.New("undo")
		})
		Expect(err).To(HaveOccurred())
		Expect(*stored(ctx, org1, row1)).To(MatchJSON(env("kek-a")))
	})
})
