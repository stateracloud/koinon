// SPDX-License-Identifier: Apache-2.0

package mcpservers_test

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

type fixedKey struct {
	pub secretstore.RecipientPublicKey
	err error
}

func (f fixedKey) Current() (secretstore.RecipientPublicKey, error) { return f.pub, f.err }

// koinon-api seals every credential to the gateway key (envelope v2, ADR 0097 decision 12, spec 1). Since slice 5
// no component reads v1, so with no active key the write is refused: it never falls back to v1.
var _ = Describe("sealing a server credential to the gateway key", func() {
	const plaintext = "koinon_test_not-a-real-token-v2"
	var (
		org, user pgtype.UUID
		actor     audit.Actor
		gk        *secretstore.RecipientKey
	)
	BeforeEach(func(ctx SpecContext) {
		org, user, _ = pgtest.NewOrg(ctx, pool)
		actor = audit.User(user)
		var err error
		gk, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
	})
	svcWith := func(src mcpservers.RecipientSource) *mcpservers.Service {
		s := mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver})
		if src != nil {
			s = s.WithRecipient(src)
		}
		return s
	}
	activate := func(ctx SpecContext) {
		GinkgoHelper()
		Expect(gatewaykeys.Insert(ctx, pool, gk.Public())).To(Succeed())
		_, err := gatewaykeys.Move(ctx, pool, gk.ID(), gatewaykeys.Pending, gatewaykeys.Active)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) {
			_, _ = gatewaykeys.Move(ctx, pool, gk.ID(), gatewaykeys.Active, gatewaykeys.Retiring)
			_, _ = gatewaykeys.Move(ctx, pool, gk.ID(), gatewaykeys.Retiring, gatewaykeys.Retired)
		})
	}
	stored := func(ctx SpecContext, id string) []byte {
		GinkgoHelper()
		var sid pgtype.UUID
		Expect(sid.Scan(id)).To(Succeed())
		var b []byte
		Expect(pool.QueryRow(ctx, `SELECT credential FROM mcp_servers WHERE org_id = $1 AND id = $2`, org, sid).Scan(&b)).To(Succeed())
		return b
	}
	in := mcpservers.Input{Name: "sealed", URL: "https://mcp.example.com/sealed", CredentialHeader: "X-Api-Key", CredentialValue: plaintext}

	It("seals v2 with an active key; only the gateway key opens it, and the ordinary opener refuses it (spec 1)", func(ctx SpecContext) {
		activate(ctx)
		svc := svcWith(fixedKey{pub: gk.Public()})
		s, err := svc.Create(ctx, org, actor, user, in)
		Expect(err).NotTo(HaveOccurred())
		raw := stored(ctx, s.ID)
		Expect(raw).NotTo(ContainSubstring(plaintext))
		Expect(secretstore.EnvelopeFormat(raw)).To(Equal(secretstore.FormatV2))

		var sid pgtype.UUID
		Expect(sid.Scan(s.ID)).To(Succeed())
		// koinon-api's own opener (the KEK ring) cannot read it.
		var v1 secretstore.Envelope
		Expect(json.Unmarshal(raw, &v1)).To(Succeed())
		_, err = ring.Open(mcpservers.CredentialBinding(org, sid), v1)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, secretstore.ErrUnsupportedFormat)).To(BeTrue())
		// The gateway key opens it, with the binding of this row.
		env, err := mcpservers.ParseSealedCredential(raw)
		Expect(err).NotTo(HaveOccurred())
		Expect(env.RecipientKeyID).To(Equal(gk.ID()))
		got, err := gk.Open(mcpservers.CredentialBinding(org, sid), env)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal(plaintext))
	})

	// count is the number of servers of the org: a refused write stores no row.
	count := func(ctx SpecContext) int {
		GinkgoHelper()
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM mcp_servers WHERE org_id = $1`, org).Scan(&n)).To(Succeed())
		return n
	}

	It("refuses the write when no key is active, and stores no v1 value (slice 5)", func(ctx SpecContext) {
		svc := svcWith(fixedKey{err: gatewaykeys.ErrNoActiveKey})
		_, err := svc.Create(ctx, org, actor, user, in)
		Expect(err).To(MatchError(mcpservers.ErrNoGatewayKey))
		Expect(count(ctx)).To(BeZero())

		By("a server with no credential needs no key")
		bare := in
		bare.Name, bare.CredentialHeader, bare.CredentialValue = "bare", "", ""
		_, err = svc.Create(ctx, org, actor, user, bare)
		Expect(err).NotTo(HaveOccurred())

		By("a new credential on a stored server is refused the same way, and the row keeps none")
		s, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: "later", URL: "https://mcp.example.com/later"})
		Expect(err).NotTo(HaveOccurred())
		value := plaintext
		_, err = svc.Update(ctx, org, actor, s.ID, mcpservers.Patch{Credential: &mcpservers.CredentialPatch{Header: "X-Api-Key", Value: &value}})
		Expect(err).To(MatchError(mcpservers.ErrNoGatewayKey))
		Expect(stored(ctx, s.ID)).To(BeNil())
	})

	It("refuses the write of a service that has no gateway key source", func(ctx SpecContext) {
		_, err := svcWith(nil).Create(ctx, org, actor, user, in)
		Expect(err).To(MatchError(mcpservers.ErrNoGatewayKey))
		Expect(count(ctx)).To(BeZero())
	})

	It("refuses the write, and never falls back to v1, when the key cannot be read", func(ctx SpecContext) {
		svc := svcWith(fixedKey{err: context.DeadlineExceeded})
		_, err := svc.Create(ctx, org, actor, user, in)
		Expect(err).To(HaveOccurred())
		Expect(err).NotTo(MatchError(mcpservers.ErrNoGatewayKey), "a failed read is not \"no key\"")
		Expect(count(ctx)).To(BeZero())
	})
})
