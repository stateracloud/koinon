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

	// activate stores an active gateway recipient key, as the gateway recipient key Job does.
	activate := func(ctx SpecContext) {
		GinkgoHelper()
		k, err := secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		pub := k.Public()
		_, err = pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, $2, $3, 'active', now())`, pub.ID(), pub.Suite(), pub.Bytes())
		Expect(err).NotTo(HaveOccurred())
	}
	// expectRequiredStop checks the refusal: nothing was migrated, the count, the required stop and the steps at it,
	// and no value.
	expectRequiredStop := func(err error, count string) {
		GinkgoHelper()
		Expect(errors.Is(err, ErrV1MCPCredentials)).To(BeTrue(), "%v", err)
		msg := err.Error()
		Expect(msg).To(ContainSubstring(count + " credential(s)"))
		Expect(msg).To(ContainSubstring("no migration was applied"))
		Expect(msg).To(ContainSubstring("v0.1.0-rc.41"), "the required stop")
		Expect(msg).To(ContainSubstring("v0.1.0-rc.30"), "the first release that can be the stop")
		Expect(msg).To(ContainSubstring("gateway.mcp.koinon.recipientKey.enabled"), "the switch that blocks the stop when off")
		Expect(msg).To(ContainSubstring(`"koinon-api keys seal-mcp"`))
		Expect(msg).To(ContainSubstring(`"koinon-api keys verify"`))
		Expect(msg).To(ContainSubstring("An install that already runs a release after v0.1.0-rc.41 runs keys seal-mcp with that release instead."),
			"an install past the stop does not go back to it")
		Expect(msg).To(ContainSubstring("v0.1.0-rc.27 or earlier"), "the upgrade that is not supported")
		Expect(msg).NotTo(ContainSubstring(plaintext))
	}

	// The check is strict: no component of this release serves a v1 credential, and only a release that still
	// reads v1 can move it. So the operator stops at such a release first, whatever this database has.
	It("refuses while a v1 credential remains and no gateway recipient key is active, and names the required stop", func(ctx SpecContext) {
		server(ctx, nil)
		expectRequiredStop(runMigrate(ctx), "1")
	}, SpecTimeout(2*time.Minute))

	It("refuses while a v1 credential remains and a gateway recipient key is active", func(ctx SpecContext) {
		server(ctx, nil)
		server(ctx, nil)
		activate(ctx)
		expectRequiredStop(runMigrate(ctx), "2")
	}, SpecTimeout(2*time.Minute))

	// v0.1.0-rc.27 and earlier have no gateway_recipient_keys. A database from such a release, or the retry of a
	// migration from it that failed partway, is refused the same way.
	It("refuses while a v1 credential remains and the schema has no gateway_recipient_keys", func(ctx SpecContext) {
		server(ctx, nil)
		_, err := pool.Exec(ctx, `DROP TABLE gateway_recipient_keys CASCADE`)
		Expect(err).NotTo(HaveOccurred())
		expectRequiredStop(runMigrate(ctx), "1")
	}, SpecTimeout(2*time.Minute))

	It("passes when every stored credential is v2", func(ctx SpecContext) {
		rcpt := mcpserverstest.NewRecipient(ctx, pool)
		server(ctx, &rcpt)
		Expect(runMigrate(ctx)).To(Succeed())
	}, SpecTimeout(2*time.Minute))

	It("passes when no MCP server is stored", func(ctx SpecContext) {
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
