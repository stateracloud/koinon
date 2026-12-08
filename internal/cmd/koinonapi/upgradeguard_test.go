// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"bytes"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpservers/mcpserverstest"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The upgrade preflight refuses while a v1 MCP credential exists (ADR 0097 12.5 step 3, spec 7). Since slice 5
// it is on by default: no component of this release serves a v1 credential.
var _ = Describe("the v1 MCP credential preflight", func() {
	const plaintext = "koinon_test_not-a-real-token-guard"
	var (
		pool *pgxpool.Pool
		dsn  string
		org  pgtype.UUID
		user pgtype.UUID
		ring *secretstore.Keyring
	)
	BeforeEach(func(ctx SpecContext) {
		dsn = pgtest.StartTemplate(ctx).DSN(ctx)
		var err error
		pool, err = pgxpool.New(ctx, dsn)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
		key := make([]byte, secretstore.KeySize)
		ring, err = secretstore.NewKeyring(map[string][]byte{"kek-20260101-aaaa": key}, "kek-20260101-aaaa")
		Expect(err).NotTo(HaveOccurred())
		org, user, _ = pgtest.NewOrg(ctx, pool)
	})
	// server stores one server with a credential sealed to rcpt (v2), or to the KEK (v1, the stored form of an
	// earlier release) when rcpt is nil.
	server := func(ctx SpecContext, rcpt *mcpserverstest.Recipient) pgtype.UUID {
		GinkgoHelper()
		svc := mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver})
		in := mcpservers.Input{Name: pgtest.Uniq("m"), URL: "https://mcp.example.com/m"}
		if rcpt != nil {
			svc = svc.WithRecipient(*rcpt)
			in.CredentialHeader, in.CredentialValue = "X-Api-Key", plaintext
		}
		s, err := svc.Create(ctx, org, audit.User(user), user, in)
		Expect(err).NotTo(HaveOccurred())
		var id pgtype.UUID
		Expect(id.Scan(s.ID)).To(Succeed())
		if rcpt == nil {
			mcpserverstest.StoreV1(ctx, pool, ring, org, id, plaintext)
		}
		return id
	}
	// runMigrate runs "koinon-api migrate" as the chart's migration Job does: with no --require-mcp-v2 flag.
	runMigrate := func(ctx SpecContext, extra ...string) error {
		cmd := NewRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"migrate", "--database-url", dsn, "--wait", "1m"}, extra...))
		return cmd.ExecuteContext(ctx)
	}

	It("refuses by default while a v1 credential remains, names keys seal-mcp, and prints no value (slice 5)", func(ctx SpecContext) {
		server(ctx, nil)
		err := runMigrate(ctx)
		Expect(errors.Is(err, ErrV1MCPCredentials)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("1 credential(s)"))
		Expect(err.Error()).To(ContainSubstring(`"koinon-api keys seal-mcp"`))
		Expect(err.Error()).To(ContainSubstring("no migration was applied"))
		Expect(err.Error()).NotTo(ContainSubstring(plaintext))
	}, SpecTimeout(2*time.Minute))

	It("passes by default when every stored credential is v2, and when none is stored", func(ctx SpecContext) {
		Expect(runMigrate(ctx)).To(Succeed())
		rcpt := mcpserverstest.NewRecipient(ctx, pool)
		server(ctx, &rcpt)
		Expect(runMigrate(ctx)).To(Succeed())
	}, SpecTimeout(2*time.Minute))

	It("counts only the envelope header, and a fresh database with no table passes", func(ctx SpecContext) {
		db := stdlib.OpenDBFromPool(pool)
		DeferCleanup(func() { _ = db.Close() })
		Expect(checkNoV1MCPCredentials(ctx, db)).To(Succeed())
		id := server(ctx, nil)
		Expect(checkNoV1MCPCredentials(ctx, db)).To(MatchError(ErrV1MCPCredentials))
		_, err := pool.Exec(ctx, `UPDATE mcp_servers SET credential = NULL, credential_header = NULL WHERE org_id = $1 AND id = $2`, org, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(checkNoV1MCPCredentials(ctx, db)).To(Succeed())

		_, err = pool.Exec(ctx, `DROP TABLE mcp_servers CASCADE`)
		Expect(err).NotTo(HaveOccurred())
		Expect(checkNoV1MCPCredentials(ctx, db)).To(Succeed())
	})
})
