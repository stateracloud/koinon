// SPDX-License-Identifier: Apache-2.0

package modelcheck_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/modelcheck"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/pricing"
)

// The check and the provider's serving state (issue #1590). After an import the gateway needs the key
// settle time and one reconcile pass before it serves the provider; the provider is saved until then.
// The check does not send a request in that period and asks for a retry, and the "gateway" (the fake
// model server) sees nothing.
var _ = Describe("Check and the provider's serving state", Ordered, ContinueOnFailure, func() {
	const model = "fake/echo"
	var (
		pool     *pgxpool.Pool
		fake     *fakemodel.Server
		gw       *httptest.Server
		onSend   func(ctx context.Context) // called before the fake answers a request
		org      pgtype.UUID
		user     pgtype.UUID
		provider pgtype.UUID
		svc      *modelcheck.Service
	)
	BeforeAll(func(ctx SpecContext) { pool = pgtest.Start(ctx) }, NodeTimeout(3*time.Minute))
	BeforeEach(func(ctx SpecContext) {
		org, user, _ = pgtest.NewOrg(ctx, pool)
		Expect(pool.QueryRow(ctx, `INSERT INTO providers (org_id, name, type, url) VALUES ($1, 'prov', 'openai', 'http://fakemodel.example.com/v1') RETURNING id`,
			org).Scan(&provider)).To(Succeed())
		addModel(ctx, pool, org, provider, model)
		onSend = func(context.Context) {}
		var err error
		fake, err = fakemodel.New(fakemodel.Script{Model: model, Turns: []fakemodel.Turn{{Text: modelcheck.Line}}})
		Expect(err).NotTo(HaveOccurred())
		gw = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			onSend(r.Context())
			fake.ServeHTTP(w, r)
		}))
		DeferCleanup(gw.Close)
		svc = modelcheck.New(pool, modelcheck.GatewayChat{URL: gw.URL, Keys: key("koinon_test_not-a-real-token")}, prices.NewResolver(pricing.Embedded()))
	})
	check := func(ctx context.Context) (modelcheck.Result, error) {
		return svc.Check(ctx, org, provider, model, audit.System("koinon-test:spec"), user)
	}
	stored := func(ctx context.Context) int {
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM provider_echo_checks WHERE org_id = $1`, org).Scan(&n)).To(Succeed())
		return n
	}
	// serve records what koinon-reconciler records after an applied gateway state that serves the
	// provider's models.
	serve := func(ctx context.Context) {
		_, err := pool.Exec(ctx, `INSERT INTO gateway_served_models (org_id, model_id, provider_id)
			SELECT org_id, id, provider_id FROM models WHERE org_id = $1 AND provider_id = $2 ON CONFLICT DO NOTHING`, org, provider)
		Expect(err).NotTo(HaveOccurred())
	}

	It("sends nothing while the provider is saved and asks for a retry; once it is served, the check runs", func(ctx SpecContext) {
		_, err := check(ctx)
		Expect(err).To(MatchError(modelcheck.ErrNotServed))
		Expect(err).To(MatchError("the provider is not served yet; try again in a few minutes"))
		Expect(fake.Requests()).To(BeEmpty(), "no request while the provider is saved")
		Expect(stored(ctx)).To(BeZero())

		By("the reconciler records the provider as served")
		serve(ctx)
		res, err := check(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Unchanged).To(BeTrue())
		Expect(fake.Requests()).To(HaveLen(1))
		Expect(stored(ctx)).To(Equal(1))
	})

	// The provider can go back to saved while the request is in flight, for example when an admin
	// adds a model the gateway does not serve yet. A 401 from the gateway is then the normal start,
	// not a failure.
	It("gives the same retry for a gateway 401 when the provider is not served any more after the request", func(ctx SpecContext) {
		serve(ctx)
		refuse(fake, model, http.StatusUnauthorized)
		onSend = func(ctx context.Context) { addModel(ctx, pool, org, provider, "fake/new") }
		_, err := check(ctx)
		Expect(err).To(MatchError(modelcheck.ErrNotServed))
		Expect(err.Error()).NotTo(ContainSubstring("the gateway answered"))
		Expect(fake.Requests()).To(HaveLen(1))
		Expect(stored(ctx)).To(BeZero())
	})

	It("keeps the gateway's answer for a 401 while the provider is served", func(ctx SpecContext) {
		serve(ctx)
		refuse(fake, model, http.StatusUnauthorized)
		_, err := check(ctx)
		var un *modelcheck.UnavailableError
		Expect(err).To(BeAssignableToTypeOf(un))
		Expect(err).To(MatchError(ContainSubstring("the gateway answered 401")))
	})

	It("keeps the current error for a failed provider, with its serving reason", func(ctx SpecContext) {
		_, err := pool.Exec(ctx, `INSERT INTO gateway_provider_failures (org_id, provider_id, reason, detail) VALUES ($1, $2, 'gateway rejected config', 'bad url')`, org, provider)
		Expect(err).NotTo(HaveOccurred())
		refuse(fake, model, http.StatusUnauthorized)
		_, err = check(ctx)
		Expect(err).NotTo(MatchError(modelcheck.ErrNotServed))
		Expect(err).To(MatchError(ContainSubstring("the gateway answered 401")))
		Expect(err).To(MatchError(HaveSuffix("; the provider failed: gateway rejected config")))
		Expect(fake.Requests()).To(HaveLen(1))
	})

	// A provider that is disabled or removed while the request is in flight is not served by design
	// (no serving state): the check keeps the gateway's answer and does not say "try again".
	It("keeps the gateway's answer for a 401 when the provider was removed during the request", func(ctx SpecContext) {
		serve(ctx)
		refuse(fake, model, http.StatusUnauthorized)
		onSend = func(ctx context.Context) {
			_, err := pool.Exec(ctx, `UPDATE providers SET removed_at = now() WHERE id = $1`, provider)
			Expect(err).NotTo(HaveOccurred())
		}
		_, err := check(ctx)
		Expect(err).NotTo(MatchError(modelcheck.ErrNotServed))
		Expect(err).To(MatchError(ContainSubstring("the gateway answered 401")))
	})
})

// addModel adds an enabled, priced model to the provider.
func addModel(ctx context.Context, pool *pgxpool.Pool, org, provider pgtype.UUID, name string) {
	GinkgoHelper()
	_, err := pool.Exec(ctx, `INSERT INTO models (org_id, provider_id, name) VALUES ($1, $2, $3)`, org, provider, name)
	Expect(err).NotTo(HaveOccurred())
	_, err = pool.Exec(ctx, `INSERT INTO price_overrides (org_id, name, entry, valid_from, created_by)
		VALUES ($1, 'price-' || replace($2::text, '/', '-'), jsonb_build_object('provider', 'openai', 'match', jsonb_build_object('glob', $2::text),
		'validFrom', '2020-01-01', 'prices', jsonb_build_object('input', '1', 'output', '2'),
		'tokenizer', 'bytes', 'ratio', '3.0', 'maxOutput', 10), now() - interval '1 hour', 'test')`, org, name)
	Expect(err).NotTo(HaveOccurred())
}

// refuse makes the fake answer the model's first request with status, as a gateway does before it
// has the provider's key.
func refuse(fake *fakemodel.Server, model string, status int) {
	GinkgoHelper()
	Expect(fake.Register(fakemodel.Script{
		Model: model, Turns: []fakemodel.Turn{{Text: modelcheck.Line}},
		Faults: fakemodel.Faults{Refuse: 1, RefuseStatus: status},
	})).To(Succeed())
}
