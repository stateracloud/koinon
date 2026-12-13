// SPDX-License-Identifier: Apache-2.0

package prices_test

import (
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/pricing"
)

var _ = Describe("Resolver.Find", func() {
	BeforeEach(func() { needDocker() })

	It("reports a model nobody enabled as having no price", func(ctx SpecContext) {
		rv := prices.NewResolver(defaultList("2026-10-24.1", "fake/known"))
		qt, err := rv.Find(ctx, store.New(db), adminOrg, uniq(), time.Now())
		Expect(err).To(MatchError(prices.ErrUnpriced))
		Expect(qt.Model.Name).To(BeEmpty())
		reason, ok := prices.Unpriceable(err)
		Expect(ok).To(BeTrue())
		Expect(reason).To(Equal(prices.ReasonNoPrice))
	})

	// agentd's modelFacts keeps the model's format and provider type from this Quote.
	It("returns the enabled model with ErrUnpriced when no entry prices it", func(ctx SpecContext) {
		org, _, _ := pgtest.NewOrg(ctx, db)
		var pid pgtype.UUID
		Expect(db.QueryRow(ctx, `INSERT INTO providers (org_id, name, type, url) VALUES ($1, 'unpriced-find', 'openrouter', 'https://example.com/v1') RETURNING id`, org).Scan(&pid)).To(Succeed())
		name := uniq()
		_, err := db.Exec(ctx, `INSERT INTO models (org_id, provider_id, name) VALUES ($1, $2, $3)`, org, pid, name)
		Expect(err).NotTo(HaveOccurred())

		// The default list prices another model; the org has no override and the platform no entry.
		rv := prices.NewResolver(defaultList("2026-10-24.1", "fake/known"))
		qt, err := rv.Find(ctx, store.New(db), org, name, time.Now())
		Expect(err).To(MatchError(prices.ErrUnpriced))
		reason, ok := prices.Unpriceable(err)
		Expect(ok).To(BeTrue())
		Expect(reason).To(Equal(prices.ReasonNoPrice))
		Expect(qt.Model.Name).To(Equal(name))
		Expect(qt.Model.Format).NotTo(BeEmpty())
		Expect(qt.Model.ProviderType).To(Equal("openrouter"))
	})
})

// An org price is versioned by name: a change adds a version with a later valid_from (#1890). At a
// time t, only the version of each name valid at t takes part. A version that a later one replaced
// does not price a model that the later version no longer matches.
var _ = Describe("Resolver.Resolve of a versioned org price", func() {
	BeforeEach(func() { needDocker() })

	It("prices a model only by the version of each org price valid at the request's time", func(ctx SpecContext) {
		org, _, _ := pgtest.NewOrg(ctx, db)
		a, b, c := uniq(), uniq(), uniq()
		model := func(name string) prices.Model {
			return prices.Model{Name: name, ProviderType: "openrouter", ProviderURL: "https://example.com/v1"}
		}
		src := defaultList("2026-10-24.1", a)
		svc := prices.New(db, slog.Default(), src)
		set := func(glob string, from time.Time) prices.Override {
			GinkgoHelper()
			o, err := svc.SetOverride(ctx, org, audit.CLI("test"), prices.OverrideInput{
				Entry: pricing.Entry{
					ID: "contract", Provider: "openrouter", Match: pricing.Match{Glob: glob},
					Spec:      pricing.Spec{Prices: pricing.Wire{Input: "5", Output: "5"}},
					Tokenizer: pricing.TokenizerBytes, Ratio: "3.0", MaxOutput: 4096,
				},
				ValidFrom: from,
			})
			Expect(err).NotTo(HaveOccurred())
			return o
		}
		now := time.Now()
		v1 := set(a, now.Add(-2*time.Hour))
		v2 := set(b, now.Add(-time.Hour))
		rv := prices.NewResolver(src)
		ref := func(m prices.Model, at time.Time) string {
			GinkgoHelper()
			res, err := rv.Resolve(ctx, store.New(db), org, m, at)
			if err != nil {
				return err.Error()
			}
			return res.Ref
		}

		By("before the change: the first version prices model a")
		Expect(ref(model(a), now.Add(-90*time.Minute))).To(Equal("org#" + v1.ID))
		By("after the change: the first version no longer takes part, so the default list prices model a")
		Expect(ref(model(a), now)).To(HavePrefix("default@2026-10-24.1#"))
		By("after the change: the second version prices model b")
		Expect(ref(model(b), now)).To(Equal("org#" + v2.ID))
		By("a model that no version and no list entry matches has no price")
		_, err := rv.Resolve(ctx, store.New(db), org, model(c), now)
		Expect(err).To(MatchError(prices.ErrUnpriced))

		By("a version that starts later does not take part before it starts")
		v3 := set(c, now.Add(time.Hour))
		Expect(ref(model(b), now)).To(Equal("org#" + v2.ID))
		Expect(ref(model(c), now.Add(2*time.Hour))).To(Equal("org#" + v3.ID))
	})
})

var _ = Describe("Service.ModelWarnings", func() {
	BeforeEach(func() { needDocker() })

	It("gives an ollama provider at ollama.com no warning: the model is unpriced", func(ctx SpecContext) {
		var providerID pgtype.UUID
		Expect(db.QueryRow(ctx, `INSERT INTO providers (org_id, name, type, url) VALUES ($1, 'ollama-cloud-warn', 'ollama', 'https://ollama.com/v1') RETURNING id`, adminOrg).Scan(&providerID)).To(Succeed())
		svc := prices.New(db, slog.Default(), pricing.Embedded())
		Expect(svc.ModelWarnings(ctx, adminOrg, providerID, "gpt-oss:120b", modelformat.Default("ollama", "gpt-oss:120b"))).To(BeEmpty())
	})
})

var _ = Describe("LookupServed", func() {
	BeforeEach(func() { needDocker() })

	// A request already served may name a model that is disabled now (#1755). When the org has an
	// enabled model and a disabled one of that name, the enabled one served the request.
	It("takes the enabled model of a name first, else the one that changed last", func(ctx SpecContext) {
		org, _, _ := pgtest.NewOrg(ctx, db)
		name := uniq()
		provider := func(typ string) pgtype.UUID {
			GinkgoHelper()
			var pid pgtype.UUID
			Expect(db.QueryRow(ctx, `INSERT INTO providers (org_id, name, type, url) VALUES ($1, $2, $3, 'https://example.com/v1') RETURNING id`, org, strings.ReplaceAll(uniq(), "/", "-"), typ).Scan(&pid)).To(Succeed())
			return pid
		}
		enabled, disabled := provider("openrouter"), provider("openai")
		_, err := db.Exec(ctx, `INSERT INTO models (org_id, provider_id, name) VALUES ($1, $2, $3)`, org, enabled, name)
		Expect(err).NotTo(HaveOccurred())
		// The disabled one changed last; a declared model may share the name of the enabled UI one.
		_, err = db.Exec(ctx, `INSERT INTO models (org_id, provider_id, name, source, managed_by_secret, disabled_reason, updated_at)
			VALUES ($1, $2, $3, 'secret', 'ns/s', 'shadowed', now() + interval '1 minute')`, org, disabled, name)
		Expect(err).NotTo(HaveOccurred())

		m, err := prices.LookupServed(ctx, store.New(db), org, name, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(m.ProviderID).To(Equal(enabled))

		By("both disabled: the one that changed last")
		_, err = db.Exec(ctx, `UPDATE models SET disabled_reason = 'admin' WHERE org_id = $1 AND provider_id = $2`, org, enabled)
		Expect(err).NotTo(HaveOccurred())
		m, err = prices.LookupServed(ctx, store.New(db), org, name, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(m.ProviderID).To(Equal(disabled))
		Expect(m.ProviderType).To(Equal("openai"))
	})
})
