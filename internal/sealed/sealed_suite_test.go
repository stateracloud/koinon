// SPDX-License-Identifier: Apache-2.0

package sealed_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

var pool *pgxpool.Pool

func TestSealed(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Sealed Suite")
}

// The suite makes its own tables, so the specs depend on no owner's schema.
var _ = BeforeSuite(func(ctx SpecContext) {
	pool = pgtest.Start(ctx)
	for _, q := range []string{
		`CREATE TABLE sealed_items (org_id uuid NOT NULL, id uuid NOT NULL, envelope jsonb, lost_at timestamptz, PRIMARY KEY (org_id, id))`,
		`CREATE TABLE sealed_others (org_id uuid NOT NULL, slot text NOT NULL, agent uuid, envelope jsonb, state text NOT NULL DEFAULT 'new', PRIMARY KEY (org_id, slot))`,
		`CREATE TABLE sealed_platform (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), envelope jsonb, lost_at timestamptz)`,
	} {
		_, err := pool.Exec(ctx, q)
		Expect(err).NotTo(HaveOccurred())
	}
}, NodeTimeout(3*time.Minute))

var _ = BeforeEach(func(ctx context.Context) {
	_, err := pool.Exec(ctx, `TRUNCATE sealed_items, sealed_others, sealed_platform`)
	Expect(err).NotTo(HaveOccurred())
})
