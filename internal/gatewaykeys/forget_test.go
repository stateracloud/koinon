// SPDX-License-Identifier: Apache-2.0

package gatewaykeys_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// kmsWrapper is a KMS adapter whose every call fails with err: a key that the KMS refuses (secretstore.ErrOpen) or
// a KMS that does not answer (secretstore.ErrUnreachable).
type kmsWrapper struct{ err error }

func (kmsWrapper) Backend() string { return "awskms" }
func (kmsWrapper) KeyID() string {
	return "arn:aws:kms:eu-west-1:000000000000:key/koinon-test-not-a-real-key"
}

func (w kmsWrapper) Wrap(context.Context, []byte, []byte) ([]byte, error) {
	return nil, w.err
}

func (w kmsWrapper) Unwrap(context.Context, []byte, []byte) ([]byte, error) {
	return nil, w.err
}
func (w kmsWrapper) Probe(context.Context) error { return w.err }

// ADR 0097, amendment of 2026-12-17 (#1829): the forget action of the gateway key-admin Job.
var _ = Describe("the forget of a lost gateway key", func() {
	var (
		pool   gatewaykeys.Pool
		owner  *pgxpool.Pool
		sec    gatewaykeys.SecretStore
		client *fake.Clientset
		admin  gatewaykeys.Admin
		now    time.Time
		org    pgtype.UUID
	)
	BeforeEach(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		owner = pool.(*pgxpool.Pool)
		client = fake.NewClientset()
		sec = gatewaykeys.SecretStore{Client: client, Namespace: "koinon", Name: "rel-gateway-recipient-key"}
		ws, err := secretstore.NewKeyAdminWrappers(secretstore.StaticBoundOnly(secretstore.BoundOnly{}), secretstore.Local{})
		Expect(err).NotTo(HaveOccurred())
		now = time.Now()
		admin = gatewaykeys.Admin{DB: pool, Secrets: sec, Wrap: ws, Replicas: 2, Now: func() time.Time { return now }}
		org, _, _ = pgtest.NewOrg(ctx, owner)
	})

	// activate adds a key, reports it loaded by both gateway processes and activates it.
	activate := func(ctx SpecContext) string {
		GinkgoHelper()
		id, err := admin.Add(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(gatewaykeys.ReportLoaded(ctx, pool, id, "gw-a")).To(Succeed())
		Expect(gatewaykeys.ReportLoaded(ctx, pool, id, "gw-b")).To(Succeed())
		_, err = admin.Activate(ctx)
		Expect(err).NotTo(HaveOccurred())
		return id
	}
	envelope := func(keyID string) string {
		return fmt.Sprintf(`{"fmt":2,"recipient_key_id":%q,"note":"koinon_test_not-a-real-envelope"}`, keyID)
	}
	stateOf := func(ctx SpecContext, keyID string) (state string, lost bool) {
		GinkgoHelper()
		Expect(owner.QueryRow(ctx, `SELECT state, lost_at IS NOT NULL FROM gateway_recipient_keys WHERE key_id = $1`, keyID).
			Scan(&state, &lost)).To(Succeed())
		return state, lost
	}
	count := func(ctx SpecContext, q string, args ...any) int {
		GinkgoHelper()
		var n int
		Expect(owner.QueryRow(ctx, q, args...).Scan(&n)).To(Succeed())
		return n
	}
	// snapshot is every row that a forget may change, as text: a refused forget leaves it equal.
	snapshot := func(ctx SpecContext) string {
		GinkgoHelper()
		var s string
		Expect(owner.QueryRow(ctx, `SELECT concat_ws('|',
			(SELECT string_agg(key_id || state, ',' ORDER BY key_id) FROM gateway_recipient_keys),
			(SELECT string_agg(coalesce(credential::text, 'null'), ',' ORDER BY id) FROM mcp_servers),
			(SELECT string_agg(status, ',' ORDER BY id) FROM mcp_sign_ins),
			(SELECT count(*)::text FROM mcp_oauth_clients),
			(SELECT string_agg(state, ',' ORDER BY kid) FROM passport_signing_keys),
			(SELECT string_agg(coalesce(login::text, 'null'), ',' ORDER BY id) FROM registry_connections),
			(SELECT count(*)::text FROM install_audit_events WHERE action LIKE 'gateway_key.%'))`).Scan(&s)).To(Succeed())
		return s
	}

	// plant stores one value of each kind under keyID, for this org.
	type planted struct {
		server, signIn, revoked, dcr, adminClient, registry pgtype.UUID
		passport                                            string
	}
	plant := func(ctx SpecContext, keyID string) planted {
		GinkgoHelper()
		var p planted
		env := envelope(keyID)
		Expect(owner.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url, credential, credential_header)
			VALUES ($1, $2, 'https://mcp.example.com/mcp', $3, 'Authorization') RETURNING id`, org, pgtest.Uniq("m"), env).Scan(&p.server)).To(Succeed())
		for _, st := range []struct {
			status string
			id     *pgtype.UUID
		}{{"active", &p.signIn}, {"revoked", &p.revoked}} {
			// One sign-in per owner and server: each sign-in has its own server.
			var server pgtype.UUID
			Expect(owner.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, $2, 'https://mcp.example.com/mcp') RETURNING id`,
				org, pgtest.Uniq("m")).Scan(&server)).To(Succeed())
			Expect(owner.QueryRow(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, access_token, status)
				VALUES ($1, 'org', $1, $2, $3, 'https://mcp.example.com/mcp', $4, $5) RETURNING id`,
				org, server, "https://"+pgtest.Uniq("as")+".example.com", env, st.status).Scan(st.id)).To(Succeed())
		}
		Expect(owner.QueryRow(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method, client_secret, registration_access_token)
			VALUES ($1, $2, 'dcr', 'koinon-dcr-client', 'client_secret_basic', $3, $3) RETURNING id`,
			org, "https://"+pgtest.Uniq("dcr")+".example.com", env).Scan(&p.dcr)).To(Succeed())
		Expect(owner.QueryRow(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method, client_secret)
			VALUES ($1, $2, 'admin', 'koinon-admin-client', 'client_secret_basic', $3) RETURNING id`,
			org, "https://"+pgtest.Uniq("adm")+".example.com", env).Scan(&p.adminClient)).To(Succeed())
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		jwk, err := jws.PublicJWKOf(&k.PublicKey)
		Expect(err).NotTo(HaveOccurred())
		jb, err := json.Marshal(jwk)
		Expect(err).NotTo(HaveOccurred())
		_, err = owner.Exec(ctx, `INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope, current_at, previous_at)
			VALUES ($1, $2, 'previous', $3, now(), now())`, jwk.Kid, jb, env)
		Expect(err).NotTo(HaveOccurred())
		p.passport = jwk.Kid
		// A registry login (ADR 0139 decision 9, #2005).
		Expect(owner.QueryRow(ctx, `INSERT INTO registry_connections (org_id, id, name, host, login_scheme, login)
			VALUES ($1, gen_random_uuid(), 'r', $2, 'bearer', $3) RETURNING id`, org, pgtest.Uniq("reg")+".example.com", env).
			Scan(&p.registry)).To(Succeed())
		return p
	}

	Describe("a key whose entry is still in the Secret", func() {
		It("is refused when the entry unwraps, and nothing changes", func(ctx SpecContext) {
			id := activate(ctx)
			plant(ctx, id)
			before := snapshot(ctx)
			_, err := admin.Forget(ctx, id)
			Expect(err).To(MatchError(gatewaykeys.ErrNotLost))
			Expect(err.Error()).To(SatisfyAll(ContainSubstring("Correct the access to the KMS"), ContainSubstring("remove it from the Secret")))
			Expect(snapshot(ctx)).To(Equal(before))
		})

		DescribeTable("is refused whatever the KMS answers, and nothing changes",
			func(ctx SpecContext, kmsErr error) {
				id := activate(ctx)
				plant(ctx, id)
				entries, _, err := sec.Read(ctx)
				Expect(err).NotTo(HaveOccurred())
				e := entries[id]
				e.Backend, e.KeyID = kmsWrapper{}.Backend(), kmsWrapper{}.KeyID()
				Expect(sec.Put(ctx, id, e)).To(Succeed())
				kms, err := secretstore.NewKeyAdminWrappers(secretstore.StaticBoundOnly(secretstore.BoundOnly{}), kmsWrapper{err: kmsErr})
				Expect(err).NotTo(HaveOccurred())
				admin.Wrap = kms
				before := snapshot(ctx)
				_, err = admin.Forget(ctx, id)
				Expect(err).To(MatchError(gatewaykeys.ErrNotLost))
				Expect(snapshot(ctx)).To(Equal(before))
			},
			Entry("the KMS denies the decrypt", secretstore.ErrOpen),
			Entry("the KMS is not reachable", secretstore.ErrUnreachable),
		)

		// The Job reads the Secret itself: a Secret that it cannot read is not a missing entry. Each case removes the
		// entry first, so only the failed read stops the forget.
		DescribeTable("is refused when the Secret cannot be read, and nothing changes",
			func(ctx SpecContext, fail func(ctx SpecContext)) {
				id := activate(ctx)
				plant(ctx, id)
				Expect(sec.Delete(ctx, id)).To(Succeed())
				fail(ctx)
				before := snapshot(ctx)
				_, err := admin.Forget(ctx, id)
				Expect(err).To(MatchError(gatewaykeys.ErrSecretUnreadable))
				Expect(snapshot(ctx)).To(Equal(before))
			},
			Entry("the Secret is not found", func(ctx SpecContext) {
				err := client.CoreV1().Secrets(sec.Namespace).Delete(ctx, sec.Name, metav1.DeleteOptions{})
				Expect(err == nil || apierrors.IsNotFound(err)).To(BeTrue())
			}),
			Entry("the read is denied", func(SpecContext) {
				client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, sec.Name, errors.New("koinon test: denied"))
				})
			}),
			Entry("the read fails with another error", func(SpecContext) {
				client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("koinon test: connection refused")
				})
			}),
		)

		It("is forgotten once its entry is removed (the control)", func(ctx SpecContext) {
			id := activate(ctx)
			Expect(sec.Delete(ctx, id)).To(Succeed())
			res, err := admin.Forget(ctx, id)
			Expect(err).To(Or(Not(HaveOccurred()), MatchError(gatewaykeys.ErrNotLoaded)))
			Expect(res.KeyID).To(Equal(id))
			state, lost := stateOf(ctx, id)
			Expect(state).To(Equal("retired"))
			Expect(lost).To(BeTrue())
		})
	})

	It("refuses a pending key and an unknown key", func(ctx SpecContext) {
		id, err := admin.Add(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(sec.Delete(ctx, id)).To(Succeed())
		_, err = admin.Forget(ctx, id)
		Expect(err).To(MatchError(gatewaykeys.ErrPendingNotLost))
		_, err = admin.Forget(ctx, "gk-00000000000000ff")
		Expect(err).To(MatchError(gatewaykeys.ErrUnknownKey))
	})

	It("marks every value under a retiring key lost, and nothing under the active key", func(ctx SpecContext) {
		lost := activate(ctx)
		p := plant(ctx, lost)
		live := activate(ctx) // lost is now retiring
		q := plant(ctx, live)
		Expect(sec.Delete(ctx, lost)).To(Succeed())

		listen, err := owner.Acquire(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer listen.Release()
		_, err = listen.Exec(ctx, `LISTEN `+pgx.Identifier{staterev.ReconcileChannel}.Sanitize())
		Expect(err).NotTo(HaveOccurred())

		res, err := admin.Forget(ctx, lost)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.StateBefore).To(Equal(gatewaykeys.Retiring))
		Expect(res.NewKeyID).To(BeEmpty(), "an active key exists: the forget adds none")
		Expect(res.Usage).To(Equal(gatewaykeys.KeyUsage{MCPCredentials: 1, SignIns: 2, RevokedSignIns: 1, OAuthClients: 2, PassportKeys: 1, RegistryLogins: 1}))

		By("retiring the key with lost_at")
		state, isLost := stateOf(ctx, lost)
		Expect(state).To(Equal("retired"))
		Expect(isLost).To(BeTrue())

		By("marking the MCP credential lost")
		Expect(count(ctx, `SELECT count(*) FROM mcp_servers WHERE id = $1 AND credential IS NULL AND credential_lost_at IS NOT NULL`, p.server)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM mcp_servers WHERE id = $1 AND credential IS NOT NULL AND credential_lost_at IS NULL`, q.server)).To(Equal(1))

		By("marking the sign-in lost and keeping the revoked one")
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE id = $1 AND status = 'lost' AND access_token IS NULL AND last_error = $2`, p.signIn, mcpsignin.LostError)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE id = $1 AND status = 'revoked'`, p.revoked)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM mcp_sign_ins WHERE id = $1 AND status = 'active'`, q.signIn)).To(Equal(1))

		By("deleting the DCR client and clearing the secret of the admin client")
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE id = $1`, p.dcr)).To(BeZero())
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE id = $1 AND client_secret IS NULL AND secret_lost_at IS NOT NULL`, p.adminClient)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE id = ANY($1) AND client_secret IS NOT NULL`, []pgtype.UUID{q.dcr, q.adminClient})).To(Equal(2))

		By("revoking the passport key sealed to it")
		Expect(count(ctx, `SELECT count(*) FROM passport_signing_keys WHERE kid = $1 AND state = 'revoked' AND envelope IS NULL`, p.passport)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM passport_signing_keys WHERE kid = $1 AND state <> 'revoked' AND envelope->>'recipient_key_id' = $2`, q.passport, live)).To(Equal(1))

		By("clearing the registry login and marking it lost")
		Expect(count(ctx, `SELECT count(*) FROM registry_connections WHERE id = $1 AND login IS NULL AND login_lost_at IS NOT NULL AND login_hash = ''`, p.registry)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM registry_connections WHERE id = $1 AND login->>'recipient_key_id' = $2 AND login_lost_at IS NULL`, q.registry, live)).To(Equal(1))

		By("asking the reconciler for a new State revision")
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		n, err := listen.Conn().WaitForNotification(wctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(n.Channel).To(Equal(staterev.ReconcileChannel))

		By("writing the install audit event and one org event, with the counts")
		Expect(count(ctx, `SELECT count(*) FROM install_audit_events WHERE action = 'gateway_key.lost' AND target_id = $1
			AND summary->>'state_before' = 'retiring' AND (summary->'counts'->>'mcp_credentials')::int = 1
			AND (summary->'counts'->>'registry_logins')::int = 1`, lost)).To(Equal(1))
		Expect(count(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'gateway_key.forget'
			AND (summary->'after'->>'registry_logins_lost')::int = 1`, org)).To(Equal(1))
	})

	It("ends the forget of the active key with a new active key, also after a crash before the activation", func(ctx SpecContext) {
		lost := activate(ctx)
		plant(ctx, lost)
		Expect(sec.Delete(ctx, lost)).To(Succeed())

		By("adding a pending key in the same run; the gateway processes have not loaded it yet")
		res, err := admin.Forget(ctx, lost)
		Expect(err).To(MatchError(gatewaykeys.ErrNotLoaded))
		Expect(res.NewKeyID).NotTo(BeEmpty())
		state, _ := stateOf(ctx, lost)
		Expect(state).To(Equal("retired"))

		By("continuing on the next run with the same key ID")
		Expect(gatewaykeys.ReportLoaded(ctx, pool, res.NewKeyID, "gw-a")).To(Succeed())
		Expect(gatewaykeys.ReportLoaded(ctx, pool, res.NewKeyID, "gw-b")).To(Succeed())
		again, err := admin.Forget(ctx, lost)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.Already).To(BeTrue())
		Expect(again.NewKeyID).To(Equal(res.NewKeyID))
		state, _ = stateOf(ctx, res.NewKeyID)
		Expect(state).To(Equal("active"))
		Expect(count(ctx, `SELECT count(*) FROM gateway_recipient_keys WHERE state <> 'retired' AND key_id = $1`, lost)).To(BeZero())
	})

	It("changes nothing on a second run or a later upgrade with the same forgetKeyId", func(ctx SpecContext) {
		lost := activate(ctx)
		activate(ctx)
		plant(ctx, lost)
		Expect(sec.Delete(ctx, lost)).To(Succeed())
		before := snapshot(ctx)
		_, err := admin.Forget(ctx, lost)
		Expect(err).NotTo(HaveOccurred())
		after := snapshot(ctx)
		Expect(after).NotTo(Equal(before), "the first run changes rows (the control)")

		By("a second run")
		res, err := admin.Forget(ctx, lost)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Already).To(BeTrue())
		Expect(snapshot(ctx)).To(Equal(after))

		By("a later upgrade: a rotation has happened since, and the value is still set")
		now = now.Add(time.Hour)
		activate(ctx)
		after = snapshot(ctx)
		res, err = admin.Forget(ctx, lost)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Already).To(BeTrue())
		Expect(res.NewKeyID).To(BeEmpty())
		Expect(snapshot(ctx)).To(Equal(after))
	})
})
