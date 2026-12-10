// SPDX-License-Identifier: Apache-2.0

package keyset_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/keyset"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/sealed"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The KEK commands and MCP sign-ins (ADR 0096 A1.7, issue #1804). The tokens are sealed to the gateway key and
// koinon-api cannot read them, so verify counts the sign-ins by status. The PKCE verifier of a pending flow is
// under the KEK: rewrap moves it, and keys forget of a lost KEK expires its flow at once.
var _ = Describe("koinon-api keys and MCP sign-ins", func() {
	const (
		firstKEK = "kek-20260101-aaaa"
		verifier = "koinon_test_not-a-real-pkce-verifier"
	)
	var (
		kube        *fake.Clientset
		ks          keyset.KubeStore
		tool        *keyset.Tool
		out         *bytes.Buffer
		now         time.Time
		org, user   pgtype.UUID
		server      pgtype.UUID
		nextKEK     string
		flowColumn  sealed.Column
		gatewayKey  *secretstore.RecipientKey
		accessToken []byte
	)
	ring := func(ctx SpecContext) *secretstore.Keyring {
		GinkgoHelper()
		set, err := ks.Load(ctx)
		Expect(err).NotTo(HaveOccurred())
		r, err := secretstore.NewKeyring(set.Keys, set.Active)
		Expect(err).NotTo(HaveOccurred())
		return r
	}

	BeforeEach(func(ctx SpecContext) {
		pgtest.TruncateOrgs(ctx, pool)
		_, err := pool.Exec(ctx, `DELETE FROM kek_fingerprints`)
		Expect(err).NotTo(HaveOccurred())
		now = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		kube = fake.NewClientset()
		kek := make([]byte, secretstore.KeySize)
		_, _ = rand.Read(kek)
		_, err = kube.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "koinon-kek", Namespace: ns},
			Data:       map[string][]byte{firstKEK: secretstore.EncodeKey(kek), "active": []byte(firstKEK)},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		ks = keyset.KubeStore{Client: kube, Namespace: ns, Name: "koinon-kek"}
		out = &bytes.Buffer{}
		nextKEK = freshKEK("s")
		tool = &keyset.Tool{Pool: pool, Store: ks, Out: out, Now: func() time.Time { return now }, ProbeTimeout: 5 * time.Second, ProbePoll: 10 * time.Millisecond}
		freeStorage()
		org, user, _ = pgtest.NewOrg(ctx, pool)
		Expect(pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, $2, 'https://mcp.example.com/mcp') RETURNING id`,
			org, pgtest.Uniq("m")).Scan(&server)).To(Succeed())
		for _, c := range mcpsignin.SealedColumns() {
			if c.Table == mcpsignin.FlowsTable {
				flowColumn = c
			}
		}

		// An active gateway key, for the token of an active sign-in. The key-check trigger wants one.
		gatewayKey, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		Expect(gatewaykeys.Insert(ctx, pool, gatewayKey.Public())).To(Succeed())
		_, err = gatewaykeys.Move(ctx, pool, gatewayKey.ID(), gatewaykeys.Pending, gatewaykeys.Active)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) {
			_, _ = pool.Exec(ctx, `DELETE FROM mcp_sign_ins`)
			_, _ = gatewaykeys.Move(ctx, pool, gatewayKey.ID(), gatewaykeys.Active, gatewaykeys.Retiring)
			_, _ = gatewaykeys.Move(ctx, pool, gatewayKey.ID(), gatewaykeys.Retiring, gatewaykeys.Retired)
		})
		e, err := secretstore.SealV2(gatewayKey.Public(), secretstore.Binding{OrgID: org.String(), Table: mcpsignin.SignInsTable, RowID: "r", Column: mcpsignin.AccessTokenColumn},
			[]byte("koinon_test_not-a-real-token"))
		Expect(err).NotTo(HaveOccurred())
		accessToken, err = json.Marshal(e)
		Expect(err).NotTo(HaveOccurred())
	})

	// flow stores a pending flow whose PKCE verifier is sealed with r, as koinon-api does at the start of a sign-in.
	flow := func(ctx SpecContext, r *secretstore.Keyring) pgtype.UUID {
		GinkgoHelper()
		var id pgtype.UUID
		Expect(pool.QueryRow(ctx, `SELECT uuidv7()`).Scan(&id)).To(Succeed())
		e, err := r.Seal(flowColumn.Binding(org.String(), id.String()), []byte(verifier))
		Expect(err).NotTo(HaveOccurred())
		raw, err := json.Marshal(e)
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `INSERT INTO mcp_sign_in_flows (org_id, id, state, started_by, owner_kind, owner_id, mcp_server_id, issuer,
			resource, redirect_uri, code_verifier) VALUES ($1, $2, md5(random()::text), $3, 'org', $1, $4, 'https://as.example.com',
			'https://mcp.example.com/mcp', 'https://koinon.example.com/oauth/callback', $5)`, org, id, user, server, raw)
		Expect(err).NotTo(HaveOccurred())
		return id
	}
	// signIn stores a sign-in of a new server in status, as the table owner.
	signIn := func(ctx SpecContext, status string) {
		GinkgoHelper()
		var srv pgtype.UUID
		Expect(pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, $2, 'https://mcp.example.com/mcp') RETURNING id`,
			org, pgtest.Uniq("m")).Scan(&srv)).To(Succeed())
		var token any
		if status == "active" {
			token = accessToken
		}
		_, err := pool.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, access_token, status)
			VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://mcp.example.com/mcp', $3, $4)`, org, srv, token, status)
		Expect(err).NotTo(HaveOccurred())
	}
	verifierOf := func(ctx SpecContext, id pgtype.UUID) (raw []byte, expired bool) {
		GinkgoHelper()
		Expect(pool.QueryRow(ctx, `SELECT code_verifier, expires_at <= now() FROM mcp_sign_in_flows WHERE org_id = $1 AND id = $2`, org, id).
			Scan(&raw, &expired)).To(Succeed())
		return raw, expired
	}

	It("rewraps the PKCE verifier of a pending flow with the other values, and it still opens", func(ctx SpecContext) {
		id := flow(ctx, ring(ctx))
		Expect(tool.Add(ctx, nextKEK)).To(Succeed())
		Expect(tool.Activate(ctx, nextKEK)).To(Succeed())
		now = now.Add(6 * time.Minute)
		Expect(tool.Rewrap(ctx)).To(Succeed())

		raw, expired := verifierOf(ctx, id)
		Expect(expired).To(BeFalse())
		var env secretstore.Envelope
		Expect(json.Unmarshal(raw, &env)).To(Succeed())
		Expect(env.KEKID).To(Equal(nextKEK))
		got, err := ring(ctx).Open(flowColumn.Binding(org.String(), id.String()), env)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal(verifier))
	})

	It("reencrypts the PKCE verifier of a pending flow under a new data key, and it still opens", func(ctx SpecContext) {
		id := flow(ctx, ring(ctx))
		before, _ := verifierOf(ctx, id)
		tool.Yes = true
		Expect(tool.Reencrypt(ctx)).To(Succeed())

		raw, expired := verifierOf(ctx, id)
		Expect(expired).To(BeFalse())
		var was, env secretstore.Envelope
		Expect(json.Unmarshal(before, &was)).To(Succeed())
		Expect(json.Unmarshal(raw, &env)).To(Succeed())
		Expect(env.WrappedDEK).NotTo(Equal(was.WrappedDEK), "a new data key")
		got, err := ring(ctx).Open(flowColumn.Binding(org.String(), id.String()), env)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal(verifier))
	})

	It("keys forget of a lost KEK expires a flow whose verifier it sealed at once, and leaves the sign-ins as they are", func(ctx SpecContext) {
		id := flow(ctx, ring(ctx))
		signIn(ctx, "active")
		Expect(tool.Add(ctx, nextKEK)).To(Succeed())
		Expect(tool.Activate(ctx, nextKEK)).To(Succeed())
		now = now.Add(6 * time.Minute)
		sec, err := kube.CoreV1().Secrets(ns).Get(ctx, "koinon-kek", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		delete(sec.Data, firstKEK)
		_, err = kube.CoreV1().Secrets(ns).Update(ctx, sec, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())

		tool.Yes = true
		Expect(tool.Forget(ctx, firstKEK)).To(Succeed())
		raw, expired := verifierOf(ctx, id)
		Expect(raw).To(BeNil(), "the verifier is gone")
		Expect(expired).To(BeTrue(), "the flow cannot complete: the person starts the sign-in again")

		var status string
		Expect(pool.QueryRow(ctx, `SELECT status FROM mcp_sign_ins WHERE org_id = $1`, org).Scan(&status)).To(Succeed())
		Expect(status).To(Equal("active"), "a lost KEK does not touch a token sealed to the gateway key")
	})

	It("verify counts the sign-ins by status and the pending flows, and opens no token", func(ctx SpecContext) {
		r := ring(ctx)
		flow(ctx, r)
		claimed := flow(ctx, r)
		_, err := pool.Exec(ctx, `UPDATE mcp_sign_in_flows SET claimed_at = now() WHERE org_id = $1 AND id = $2`, org, claimed)
		Expect(err).NotTo(HaveOccurred(), "a flow that a callback claimed is not pending: it is never redeemed again")
		_, err = pool.Exec(ctx, `INSERT INTO mcp_sign_in_flows (org_id, state, started_by, owner_kind, owner_id, mcp_server_id, issuer,
			resource, redirect_uri, expires_at) VALUES ($1, md5(random()::text), $2, 'org', $1, $3, 'https://as.example.com',
			'https://mcp.example.com/mcp', 'https://koinon.example.com/oauth/callback', now())`, org, user, server)
		Expect(err).NotTo(HaveOccurred(), "a flow whose verifier keys forget cleared")
		for _, s := range []string{"active", "active", "needs_sign_in", "lost", "revoked"} {
			signIn(ctx, s)
		}

		Expect(tool.Verify(ctx)).To(Succeed())
		Expect(out.String()).To(And(
			ContainSubstring("MCP sign-ins: 2 active, 1 need a sign-in, 1 lost, 1 revoked (tokens sealed to the gateway key: counted, not opened here)."),
			ContainSubstring("MCP sign-in flows: 1 pending, 1 claimed by a callback, 1 expired; 1 lost its PKCE verifier (keys forget)."),
		))
	})

	It("verify reports a database error of the sign-in counts as a failure", func(ctx SpecContext) {
		own := pgtest.Start(ctx)
		_, err := own.Exec(ctx, `ALTER TABLE mcp_sign_ins RENAME COLUMN status TO status_renamed`)
		Expect(err).NotTo(HaveOccurred())
		tool.Pool = own
		Expect(tool.Verify(ctx)).To(MatchError(keyset.ErrVerifyFailed))
		// Its own line with the class (42703: undefined_column), not the text, and not a failed value.
		Expect(out.String()).To(ContainSubstring("FAIL MCP sign-in counts: database, SQLSTATE 42703 ("))
		Expect(out.String()).NotTo(ContainSubstring("status_renamed"))
		Expect(out.String()).To(ContainSubstring(" 0 failed."))
	})

	It("verify prints no sign-in counts on a database without the sign-in tables", func(ctx SpecContext) {
		own := pgtest.Start(ctx)
		_, err := own.Exec(ctx, `DROP TABLE mcp_sign_ins`)
		Expect(err).NotTo(HaveOccurred())
		tool.Pool = own
		Expect(tool.Verify(ctx)).To(Succeed())
		Expect(out.String()).NotTo(ContainSubstring("MCP sign-ins:"))
	})
})
