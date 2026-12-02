// SPDX-License-Identifier: Apache-2.0

package credentialroute_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credentialroute"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/tokenreview"
)

const (
	orgID    = "0b9f1a2c-1111-4c2d-8e3f-0000000000b1"
	otherOrg = "0b9f1a2c-1111-4c2d-8e3f-0000000000b2"
	keyID    = "gk-0123456789abcdef"
	podUID   = "pod-uid-1"
	nonce    = "0123456789abcdef"
)

var _ = Describe("GatewayCredentialService", Ordered, func() {
	var (
		pool   *pgxpool.Pool
		srv    *httptest.Server
		copyID = podUID + "-" + nonce
		envA   = []byte(`{"format":"v2","n":"a"}`)
		refA   gateway.SealedRef
		refB   gateway.SealedRef // stored but named by no revision
	)

	BeforeAll(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		for i, id := range []string{orgID, otherOrg} {
			Expect(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				slug := []string{"cr-a", "cr-b"}[i]
				if _, err := tx.Exec(ctx, `INSERT INTO orgs (id, slug, display_name, kind) VALUES ($1, $2, 'x', 'personal')`, id, slug); err != nil {
					return err
				}
				var u string
				if err := tx.QueryRow(ctx, `INSERT INTO users (oidc_issuer, oidc_subject, personal_org_id) VALUES ('https://idp.test', $1, $2) RETURNING id::text`, slug, id).Scan(&u); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO org_memberships (org_id, user_id, source, role) VALUES ($1, $2, 'manual', 'owner')`, id, u)
				return err
			})).To(Succeed())
		}
		_, err := pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', $2, 'active', now())`, keyID, []byte("koinon_test_not-a-real-public-key-padding"))
		Expect(err).NotTo(HaveOccurred())

		// A revision names envelope A. Envelope B is stored with no revision (it is past retention or never named).
		refA = gateway.SealedRef{OrgID: orgID, ID: "forge-a", Hash: forgecredfile.Hash(envA)}
		var s gateway.State
		s.EgressCredentials = []route.Credential{{Name: "c", Org: "acme", Agent: "a", Scheme: route.SchemeBearer, OrgID: refA.OrgID, ID: refA.ID, Hash: refA.Hash}}
		_, err = staterev.Publisher{DB: pool}.PublishWith(ctx, s, []staterev.Envelope{{Ref: refA, Kind: gateway.KindForge, RecipientKeyID: keyID, Bytes: envA}})
		Expect(err).NotTo(HaveOccurred())
		envB := []byte(`{"format":"v2","n":"b"}`)
		refB = gateway.SealedRef{OrgID: otherOrg, ID: "forge-b", Hash: forgecredfile.Hash(envB)}
		_, err = pool.Exec(ctx, `INSERT INTO gateway_sealed_envelopes (org_id, id, hash, kind, recipient_key_id, envelope) VALUES ($1, $2, $3, 'forge', $4, $5)`,
			refB.OrgID, refB.ID, refB.Hash, keyID, envB)
		Expect(err).NotTo(HaveOccurred())

		// The authentication wrapper of the test sets the identity that podauth.Middleware would set.
		auth := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer koinon_test_not-a-real-token" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r.WithContext(podauth.WithIdentity(r.Context(), tokenreview.Identity{PodUID: podUID})))
			})
		}
		s2, err := credentialroute.NewServer(credentialroute.ServerConfig{DB: pool, Auth: auth})
		Expect(err).NotTo(HaveOccurred())
		srv = httptest.NewServer(s2.Mount()(http.NotFoundHandler()))
		DeferCleanup(srv.Close)
	}, NodeTimeout(3*time.Minute))

	client := func(id string) *credentialroute.Client {
		c, err := credentialroute.NewClient(credentialroute.ClientConfig{
			URL: srv.URL, Token: func() (string, error) { return "koinon_test_not-a-real-token", nil }, CopyID: id,
		})
		Expect(err).NotTo(HaveOccurred())
		return c
	}
	report := func(ctx context.Context, id string, mcp bool) {
		GinkgoHelper()
		_, err := pool.Exec(ctx, `INSERT INTO gateway_state_copies (copy_id, serves_mcp) VALUES ($1, $2)
			ON CONFLICT (copy_id) DO UPDATE SET serves_mcp = EXCLUDED.serves_mcp`, id, mcp)
		Expect(err).NotTo(HaveOccurred())
	}

	It("gives the envelope that a stored revision names to a copy of the MCP half", func(ctx SpecContext) {
		report(ctx, copyID, true)
		res, err := client(copyID).Fetch(ctx, []gateway.SealedRef{refA})
		Expect(err).NotTo(HaveOccurred())
		Expect(res[refA].Err).NotTo(HaveOccurred())
		Expect(res[refA].Envelope).To(Equal(envA))
	})

	It("answers not found for an envelope that no stored revision names", func(ctx SpecContext) {
		report(ctx, copyID, true)
		res, err := client(copyID).Fetch(ctx, []gateway.SealedRef{refB})
		Expect(err).NotTo(HaveOccurred())
		Expect(res[refB].Err).To(MatchError(credentialroute.ErrNotFound))
		Expect(res[refB].Envelope).To(BeEmpty())
	})

	It("answers not found for a key that does not exist, with the same answer as for a refused one", func(ctx SpecContext) {
		report(ctx, copyID, true)
		missing := gateway.SealedRef{OrgID: orgID, ID: "forge-a", Hash: forgecredfile.Hash([]byte("other"))}
		wrongOrg := gateway.SealedRef{OrgID: otherOrg, ID: refA.ID, Hash: refA.Hash}
		res, err := client(copyID).Fetch(ctx, []gateway.SealedRef{missing, wrongOrg, refA})
		Expect(err).NotTo(HaveOccurred())
		Expect(res[missing].Err).To(MatchError(credentialroute.ErrNotFound))
		Expect(res[wrongOrg].Err).To(MatchError(credentialroute.ErrNotFound))
		Expect(res[refA].Err).NotTo(HaveOccurred(), "one refusal does not stop the others")
	})

	It("gives a forge credential only to a copy that serves the MCP half", func(ctx SpecContext) {
		model := podUID + "-" + "fedcba9876543210"
		report(ctx, model, false)
		res, err := client(model).Fetch(ctx, []gateway.SealedRef{refA})
		Expect(err).NotTo(HaveOccurred())
		Expect(res[refA].Err).To(MatchError(credentialroute.ErrNotFound))
	})

	It("asks the copy to report first when it has not reported", func(ctx SpecContext) {
		fresh := podUID + "-" + "00000000000000aa"
		_, err := client(fresh).Fetch(ctx, []gateway.SealedRef{refA})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("has not reported"))
	})

	It("binds the copy id to the pod of the token (podauth.BindCopy)", func(ctx SpecContext) {
		other := "pod-uid-2-" + nonce
		report(ctx, other, true)
		_, err := client(other).Fetch(ctx, []gateway.SealedRef{refA})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("does not belong to the calling pod"))
	})

	It("refuses a call without the token, and never serves the route open", func(ctx SpecContext) {
		c, err := credentialroute.NewClient(credentialroute.ClientConfig{
			URL: srv.URL, Token: func() (string, error) { return "wrong", nil }, CopyID: copyID,
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = c.Fetch(ctx, []gateway.SealedRef{refA})
		Expect(err).To(HaveOccurred())
		_, err = credentialroute.NewServer(credentialroute.ServerConfig{DB: pool})
		Expect(err).To(HaveOccurred())
	})

	It("refuses a malformed name, and more than 64 names", func(ctx SpecContext) {
		report(ctx, copyID, true)
		_, err := client(copyID).Fetch(ctx, []gateway.SealedRef{{OrgID: "not-a-uuid", ID: "x", Hash: refA.Hash}})
		Expect(err).To(HaveOccurred())
		_, err = client(copyID).Fetch(ctx, []gateway.SealedRef{{OrgID: orgID, ID: strings.Repeat("a", 129), Hash: refA.Hash}})
		Expect(err).To(HaveOccurred())
		many := make([]gateway.SealedRef, gateway.MaxFetchRefs+1)
		for i := range many {
			many[i] = refA
		}
		_, err = client(copyID).Fetch(ctx, many)
		Expect(err).To(HaveOccurred())
	})
})
