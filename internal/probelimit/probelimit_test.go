// SPDX-License-Identifier: Apache-2.0

package probelimit_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/probelimit"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

func TestProbeLimit(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Probe Limit Suite")
}

var _ = Describe("Limiter", func() {
	var (
		pool *pgxpool.Pool
		org  pgtype.UUID
		user pgtype.UUID
	)
	BeforeEach(func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		pool = pgtest.StartTemplate(ctx).NewDB(ctx)
		org, user, _ = pgtest.NewOrg(ctx, pool)
	})
	probe := func(o pgtype.UUID) probelimit.Probe {
		return probelimit.Probe{Org: o, Actor: audit.User(user), Call: probelimit.CallDiscoverOAuthClient, URL: "https://mcp.example.com:8443/mcp"}
	}
	events := func(ctx context.Context, o pgtype.UUID) []store.AuditEvent {
		GinkgoHelper()
		got, _, err := audit.List(ctx, store.New(pool), audit.Filter{Org: o, ActionPrefix: probelimit.ActionProbe})
		Expect(err).NotTo(HaveOccurred())
		return got
	}

	It("refuses the setting out of range", func() {
		_, err := probelimit.New(pool, 0)
		Expect(err).To(HaveOccurred())
		_, err = probelimit.New(pool, probelimit.MaxLimit+1)
		Expect(err).To(HaveOccurred())
	})

	It("admits the limit, then refuses with the fixed error and records nothing more; another org is not affected", func(ctx SpecContext) {
		l, err := probelimit.New(pool, 3)
		Expect(err).NotTo(HaveOccurred())
		for range 3 {
			Expect(l.Admit(ctx, probe(org))).To(Succeed())
		}
		for range 2 {
			Expect(l.Admit(ctx, probe(org))).To(MatchError(probelimit.ErrLimited))
		}
		Expect(events(ctx, org)).To(HaveLen(3))

		other, _, _ := pgtest.NewOrg(ctx, pool)
		Expect(l.Admit(ctx, probe(other))).To(Succeed())
	})

	It("records the org, the actor, the call and the host", func(ctx SpecContext) {
		l, err := probelimit.New(pool, 3)
		Expect(err).NotTo(HaveOccurred())
		Expect(l.Admit(ctx, probe(org))).To(Succeed())
		got := events(ctx, org)
		Expect(got).To(HaveLen(1))
		e := got[0]
		Expect(e.OrgID).To(Equal(org))
		Expect(e.ActorKind).To(Equal(audit.KindUser))
		Expect(e.ActorID).To(Equal(user.String()))
		Expect(e.TargetKind).To(Equal("host"))
		Expect(e.TargetID).To(Equal("mcp.example.com:8443"))
		var sum struct {
			After map[string]string `json:"after"`
		}
		Expect(json.Unmarshal(e.Summary, &sum)).To(Succeed())
		Expect(sum.After).To(HaveKeyWithValue("call", probelimit.CallDiscoverOAuthClient))
		Expect(sum.After).To(HaveKeyWithValue("host", "mcp.example.com:8443"))
	})

	It("admits again once the window has passed", func(ctx SpecContext) {
		base, err := probelimit.New(pool, 1)
		Expect(err).NotTo(HaveOccurred())
		l := base.WithWindow(time.Second)
		Expect(l.Admit(ctx, probe(org))).To(Succeed())
		Expect(l.Admit(ctx, probe(org))).To(MatchError(probelimit.ErrLimited))
		Eventually(func(ctx context.Context) error { return l.Admit(ctx, probe(org)) }).WithContext(ctx).
			WithTimeout(5 * time.Second).WithPolling(200 * time.Millisecond).Should(Succeed())
	})

	It("holds the limit for calls at the same time", func(ctx SpecContext) {
		l, err := probelimit.New(pool, 4)
		Expect(err).NotTo(HaveOccurred())
		errs := make(chan error, 12)
		for range 12 {
			go func() { errs <- l.Admit(ctx, probe(org)) }()
		}
		ok := 0
		for range 12 {
			if <-errs == nil {
				ok++
			}
		}
		Expect(ok).To(Equal(4))
		Expect(events(ctx, org)).To(HaveLen(4))
	})

	It("records a long host with many-byte characters cut at a character, not in a character", func(ctx SpecContext) {
		l, err := probelimit.New(pool, 3)
		Expect(err).NotTo(HaveOccurred())
		p := probe(org)
		p.URL = "https://" + strings.Repeat("ä", 400) + ".example/mcp"
		Expect(l.Admit(ctx, p)).To(Succeed())
		got := events(ctx, org)
		Expect(got).To(HaveLen(1))
		Expect([]rune(got[0].TargetID)).To(HaveLen(300))
	})

	It("refuses when no limiter is configured", func(ctx SpecContext) {
		var l *probelimit.Limiter
		Expect(l.Admit(ctx, probe(org))).To(MatchError(probelimit.ErrNoLimiter))
	})
})
