// SPDX-License-Identifier: Apache-2.0

package staterev_test

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

const testKeyID = "gk-0123456789abcdef"

// fakeEnvelope is the JSON shape of a v2 envelope sealed to keyID, with no real ciphertext; note tells them apart.
func fakeEnvelope(keyID, note string) []byte {
	return []byte(`{"fmt":2,"recipient_key_id":"` + keyID + `","note":"koinon_test_not-a-real-envelope-` + note + `"}`)
}

var _ = Describe("Envelope.Validate", func() {
	envelope := func(b []byte, keyID string) staterev.Envelope {
		return staterev.Envelope{
			Ref:  gateway.SealedRef{OrgID: testOrgID, ID: "forge-v", Hash: forgecredfile.Hash(b)},
			Kind: gateway.KindForge, RecipientKeyID: keyID, Bytes: b,
		}
	}

	It("accepts a v2 envelope sealed to the key it names", func() {
		Expect(envelope(fakeEnvelope(testKeyID, "v"), testKeyID).Validate()).To(Succeed())
	})

	It("refuses an envelope sealed to another key than the one it names, so the key-in-use count never misses a key", func() {
		err := envelope(fakeEnvelope("gk-ffffffffffffffff", "v"), testKeyID).Validate()
		Expect(err).To(MatchError(ContainSubstring("another key")))
	})

	It("refuses bytes that are not a v2 envelope", func() {
		Expect(envelope([]byte("not json"), testKeyID).Validate()).To(MatchError(ContainSubstring("not a v2 envelope")))
		Expect(envelope([]byte(`{"fmt":1,"recipient_key_id":"`+testKeyID+`"}`), testKeyID).Validate()).
			To(MatchError(ContainSubstring("not a v2 envelope")))
	})
})

// seedEnvelopeParents makes the org of testOrgID and an active gateway key, which the envelope tables need.
func seedEnvelopeParents(ctx context.Context, pool *pgxpool.Pool) {
	GinkgoHelper()
	var have int
	Expect(pool.QueryRow(ctx, `SELECT count(*) FROM orgs WHERE id = $1`, testOrgID).Scan(&have)).To(Succeed())
	if have == 0 {
		Expect(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO orgs (id, slug, display_name, kind) VALUES ($1, 'envelopes-org', 'Envelopes', 'personal')`, testOrgID); err != nil {
				return err
			}
			var user string
			if err := tx.QueryRow(ctx, `INSERT INTO users (oidc_issuer, oidc_subject, personal_org_id) VALUES ('https://idp.test', 'envelopes', $1) RETURNING id::text`, testOrgID).Scan(&user); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO org_memberships (org_id, user_id, source, role) VALUES ($1, $2, 'manual', 'owner')`, testOrgID, user)
			return err
		})).To(Succeed())
	}
	var err error
	var n int
	Expect(pool.QueryRow(ctx, `SELECT count(*) FROM gateway_recipient_keys WHERE key_id = $1`, testKeyID).Scan(&n)).To(Succeed())
	if n == 0 {
		_, err = pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', $2, 'active', now())`, testKeyID, []byte("koinon_test_not-a-real-public-key-padding"))
		Expect(err).NotTo(HaveOccurred())
	}
}

// testEnvelopesOf gives the envelope of each credential of s, all with the bytes of testEnvelope.
func testEnvelopesOf(s gateway.State) []staterev.Envelope {
	var out []staterev.Envelope
	for _, c := range s.EgressCredentials {
		out = append(out, staterev.Envelope{Ref: c.Ref(), Kind: gateway.KindForge, RecipientKeyID: testKeyID, Bytes: testEnvelope})
	}
	return out
}

var _ = Describe("Sealed envelopes of the State (ADR 0132 decision 6, slice 1d of #1610)", Ordered, func() {
	var (
		pool *pgxpool.Pool
		pub  staterev.Publisher
	)
	BeforeAll(func(ctx SpecContext) { pool = pgtest.Start(ctx) }, NodeTimeout(3*time.Minute))
	BeforeEach(func(ctx SpecContext) {
		_, err := pool.Exec(ctx, "DELETE FROM gateway_state_revisions; DELETE FROM gateway_sealed_envelopes")
		Expect(err).NotTo(HaveOccurred())
		seedEnvelopeParents(ctx, pool)
		pub = staterev.Publisher{DB: pool, Keep: 2}
	})

	count := func(ctx context.Context, q string) int {
		var n int
		Expect(pool.QueryRow(ctx, q).Scan(&n)).To(Succeed())
		return n
	}
	// stateWith is a State with one forge credential named by the bytes b; n tells states apart.
	stateWith := func(b []byte, n string) (gateway.State, staterev.Envelope) {
		var s gateway.State
		ref := gateway.SealedRef{OrgID: testOrgID, ID: "forge-" + n, Hash: forgecredfile.Hash(b)}
		s.EgressCredentials = []route.Credential{{Name: "c-" + n, Org: "acme", Agent: n, Scheme: route.SchemeBearer, OrgID: ref.OrgID, ID: ref.ID, Hash: ref.Hash}}
		return s, staterev.Envelope{Ref: ref, Kind: gateway.KindForge, RecipientKeyID: testKeyID, Bytes: b}
	}
	named := func(ctx context.Context) int {
		return count(ctx, "SELECT count(*) FROM gateway_state_revision_envelopes")
	}

	It("stores the envelope and the link in the transaction of the revision", func(ctx SpecContext) {
		s, e := stateWith(fakeEnvelope(testKeyID, "1"), "a")
		r, err := pub.PublishWith(ctx, s, []staterev.Envelope{e})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Changed).To(BeTrue())
		Expect(count(ctx, "SELECT count(*) FROM gateway_sealed_envelopes")).To(Equal(1))
		Expect(named(ctx)).To(Equal(1))
	})

	It("refuses a state that names an envelope that is not stored, and stores no revision", func(ctx SpecContext) {
		s, _ := stateWith(fakeEnvelope(testKeyID, "2"), "b")
		_, err := pub.PublishWith(ctx, s, nil)
		Expect(err).To(MatchError(staterev.ErrEnvelopeMissing))
		Expect(count(ctx, "SELECT count(*) FROM gateway_state_revisions")).To(BeZero())
	})

	It("publishes a registry login as a reference only: no envelope is stored or needed for it (#2005)", func(ctx SpecContext) {
		var s gateway.State
		s.EgressCredentials = []route.Credential{{
			Name: "registry-login", Kind: gateway.KindRegistry, Org: "acme", Agent: "a",
			OrgID: testOrgID, ID: "registry-0b9f1a2c-4444-4c2d-8e3f-000000000004", Hash: forgecredfile.Hash([]byte("not-stored-here")),
		}}
		r, err := pub.PublishWith(ctx, s, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Changed).To(BeTrue())
		Expect(count(ctx, "SELECT count(*) FROM gateway_sealed_envelopes")).To(BeZero())
		Expect(named(ctx)).To(BeZero())
	})

	It("accepts an envelope that an earlier revision stored, with none given", func(ctx SpecContext) {
		s, e := stateWith(fakeEnvelope(testKeyID, "3"), "c")
		_, err := pub.PublishWith(ctx, s, []staterev.Envelope{e})
		Expect(err).NotTo(HaveOccurred())
		s.EgressCredentials[0].Name = "c-renamed"
		r, err := pub.PublishWith(ctx, s, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Changed).To(BeTrue())
		Expect(named(ctx)).To(Equal(2))
	})

	It("refuses an envelope whose bytes do not match the hash, and one for a key that is not active", func(ctx SpecContext) {
		s, e := stateWith(fakeEnvelope(testKeyID, "4"), "d")
		bad := e
		bad.Bytes = []byte("other bytes")
		_, err := pub.PublishWith(ctx, s, []staterev.Envelope{bad})
		Expect(err).To(HaveOccurred())

		ss, stale := stateWith(fakeEnvelope("gk-ffffffffffffffff", "4"), "d")
		stale.RecipientKeyID = "gk-ffffffffffffffff"
		_, err = pub.PublishWith(ctx, ss, []staterev.Envelope{stale})
		Expect(err).To(MatchError(ContainSubstring("active or retiring")))
		Expect(count(ctx, "SELECT count(*) FROM gateway_state_revisions")).To(BeZero())
	})

	It("never changes a stored envelope: only unnamed_at moves", func(ctx SpecContext) {
		s, e := stateWith(fakeEnvelope(testKeyID, "5"), "e")
		_, err := pub.PublishWith(ctx, s, []staterev.Envelope{e})
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `UPDATE gateway_sealed_envelopes SET envelope = '\x00'`)
		Expect(err).To(MatchError(ContainSubstring("never changes")))
		_, err = pool.Exec(ctx, `UPDATE gateway_sealed_envelopes SET unnamed_at = now()`)
		Expect(err).NotTo(HaveOccurred())
	})

	It("keeps an envelope while a kept revision names it, then 10 minutes more, and counts it for its key", func(ctx SpecContext) {
		// Keep is 2: revisions 1 and 2 name envelope A; 3 and 4 name B, so 1 and 2 are pruned.
		a, ea := stateWith(fakeEnvelope(testKeyID, "A"), "f")
		b, eb := stateWith(fakeEnvelope(testKeyID, "B"), "f")
		_, err := pub.PublishWith(ctx, a, []staterev.Envelope{ea})
		Expect(err).NotTo(HaveOccurred())
		a.EgressCredentials[0].Name = "c-f2"
		_, err = pub.PublishWith(ctx, a, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(count(ctx, "SELECT count(*) FROM gateway_sealed_envelopes")).To(Equal(1))
		Expect(count(ctx, "SELECT gateway_recipient_key_in_use('"+testKeyID+"')::int")).To(Equal(1))

		_, err = pub.PublishWith(ctx, b, []staterev.Envelope{eb})
		Expect(err).NotTo(HaveOccurred())
		b.EgressCredentials[0].Name = "c-f3"
		_, err = pub.PublishWith(ctx, b, nil)
		Expect(err).NotTo(HaveOccurred())

		// A is unnamed now but inside the grace: it is still stored, and its key is still in use.
		Expect(count(ctx, "SELECT count(*) FROM gateway_state_revision_envelopes WHERE hash = '"+ea.Ref.Hash+"'")).To(BeZero())
		Expect(count(ctx, "SELECT count(*) FROM gateway_sealed_envelopes")).To(Equal(2))
		Expect(count(ctx, "SELECT count(*) FROM gateway_sealed_envelopes WHERE unnamed_at IS NOT NULL")).To(Equal(1))
		Expect(count(ctx, "SELECT gateway_recipient_key_in_use('"+testKeyID+"')::int")).To(Equal(2))

		// Past the grace the next retention deletes it; B stays.
		_, err = pool.Exec(ctx, `UPDATE gateway_sealed_envelopes SET unnamed_at = now() - interval '11 minutes' WHERE unnamed_at IS NOT NULL`)
		Expect(err).NotTo(HaveOccurred())
		b.EgressCredentials[0].Name = "c-f4"
		_, err = pub.PublishWith(ctx, b, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(count(ctx, "SELECT count(*) FROM gateway_sealed_envelopes")).To(Equal(1))
		Expect(count(ctx, "SELECT gateway_recipient_key_in_use('"+testKeyID+"')::int")).To(Equal(1))
	})

	It("never deletes an expired envelope that a concurrent publish links again", func(ctx SpecContext) {
		// A is named by revisions 1 and 2, which Keep 2 prunes when 3 and 4 name B; then its grace runs out.
		a, ea := stateWith(fakeEnvelope(testKeyID, "R"), "g")
		b, eb := stateWith(fakeEnvelope(testKeyID, "S"), "g")
		_, err := pub.PublishWith(ctx, a, []staterev.Envelope{ea})
		Expect(err).NotTo(HaveOccurred())
		a.EgressCredentials[0].Name = "c-g2"
		_, err = pub.PublishWith(ctx, a, nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = pub.PublishWith(ctx, b, []staterev.Envelope{eb})
		Expect(err).NotTo(HaveOccurred())
		b.EgressCredentials[0].Name = "c-g3"
		_, err = pub.PublishWith(ctx, b, nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `UPDATE gateway_sealed_envelopes SET unnamed_at = now() - interval '11 minutes' WHERE unnamed_at IS NOT NULL`)
		Expect(err).NotTo(HaveOccurred())
		Expect(count(ctx, "SELECT count(*) FROM gateway_state_revision_envelopes WHERE hash = '"+ea.Ref.Hash+"'")).To(BeZero())

		// A publish holds its lock and links A again (what PublishWith does in its transaction), not committed yet.
		tx, err := pool.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = tx.Rollback(context.Background()) }()
		q := store.New(tx)
		Expect(q.LockGatewayStatePublish(ctx)).To(Succeed())
		rev, err := q.InsertGatewayStateRevision(ctx, store.InsertGatewayStateRevisionParams{Snapshot: []byte(`{}`), Digest: strings.Repeat("ab", 32)})
		Expect(err).NotTo(HaveOccurred())
		Expect(q.LinkGatewayStateRevisionEnvelopes(ctx, store.LinkGatewayStateRevisionEnvelopesParams{
			Revision: rev, Refs: []string{staterev.RefKey(ea.Ref)},
		})).To(BeNumerically("==", 1))

		// The retention runs while the publish is open, and waits for a lock (the publish lock, or the row lock
		// that the link holds on A). Only then does the publish commit.
		pruned := make(chan error, 1)
		go func() { pruned <- pub.PruneForTest(ctx) }()
		Eventually(func() int {
			return count(ctx, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'")
		}, racescale.D(5*time.Second), 5*time.Millisecond).Should(BeNumerically(">=", 1))
		Expect(tx.Commit(ctx)).To(Succeed())
		Eventually(pruned, racescale.D(5*time.Second)).Should(Receive(Not(HaveOccurred())))

		Expect(count(ctx, "SELECT count(*) FROM gateway_sealed_envelopes WHERE hash = '"+ea.Ref.Hash+"'")).To(Equal(1),
			"the revision that the publish committed names A, so A stays")
		Expect(count(ctx, "SELECT count(*) FROM gateway_state_revision_envelopes WHERE hash = '"+ea.Ref.Hash+"'")).To(Equal(1))
	})
})

var _ = Describe("The kind of a sealed envelope (ADR 0139 decision 9, #2005)", func() {
	const regID = "registry-0b9f1a2c-4444-4c2d-8e3f-000000000004"
	envelope := func(kind, id string) staterev.Envelope {
		b := fakeEnvelope(testKeyID, "k")
		return staterev.Envelope{Ref: gateway.SealedRef{OrgID: testOrgID, ID: id, Hash: forgecredfile.Hash(b)}, Kind: kind, RecipientKeyID: testKeyID, Bytes: b}
	}

	It("stores a forge envelope only: a registry login stays in its own table", func() {
		Expect(envelope(gateway.KindForge, "forge-v").Validate()).To(Succeed())
		Expect(envelope(gateway.KindRegistry, regID).Validate()).To(MatchError(ContainSubstring("the State stores no sealed envelope of kind")))
		Expect(envelope("cloud", "forge-v").Validate()).To(MatchError(ContainSubstring("the State stores no sealed envelope of kind")))
	})

	It("refuses a forge envelope under the ID of a registry login", func() {
		Expect(envelope(gateway.KindForge, regID).Validate()).To(MatchError(ContainSubstring("has the ID of a registry login")))
	})
})
