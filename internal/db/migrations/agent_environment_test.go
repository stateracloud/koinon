// SPDX-License-Identifier: Apache-2.0

package migrations_test

import (
	"database/sql"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pressly/goose/v3"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

var _ = Describe("the agent environment migration (ADR 0129, #616)", func() {
	It("gives every agent the default level and checks the shape of an entry", func(ctx SpecContext) {
		db, err := sql.Open("pgx", pgtest.Run(ctx))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)
		provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
		Expect(err).NotTo(HaveOccurred())
		_, err = provider.Up(ctx)
		Expect(err).NotTo(HaveOccurred())

		var org, agent string
		Expect(db.QueryRowContext(ctx, `INSERT INTO orgs (slug, display_name, kind, deleted_at) VALUES ('envspec', 'Env', 'personal', now()) RETURNING id`).Scan(&org)).To(Succeed())
		Expect(db.QueryRowContext(ctx, `INSERT INTO agents (org_id, display_name, harness) VALUES ($1, 'a', 'opencode') RETURNING id`, org).Scan(&agent)).To(Succeed())

		By("a new agent has the default level, and only the four levels are valid")
		var level string
		Expect(db.QueryRowContext(ctx, `SELECT environment_level FROM agents WHERE org_id = $1 AND id = $2`, org, agent).Scan(&level)).To(Succeed())
		Expect(level).To(Equal("default"))
		_, err = db.ExecContext(ctx, `UPDATE agents SET environment_level = 'wide' WHERE org_id = $1 AND id = $2`, org, agent)
		Expect(err).To(MatchError(ContainSubstring("environment_level")))

		insert := func(kind, source, state, value string) error {
			_, err := db.ExecContext(ctx, `INSERT INTO agent_environment_entries (org_id, agent_id, kind, source, state, value) VALUES ($1, $2, $3, $4, $5, $6::jsonb)`,
				org, agent, kind, source, state, value)
			return err
		}
		By("a valid entry of each kind is stored")
		Expect(insert("network", "request", "pending", `{"host":"*.example.org"}`)).To(Succeed())
		Expect(insert("env_var", "operator", "active", `{"name":"PIP_NO_INPUT","value":"1"}`)).To(Succeed())

		By("an unknown kind, source or state, and a non-object value, are refused")
		Expect(insert("credential_route", "request", "pending", `{}`)).To(MatchError(ContainSubstring("kind")))
		Expect(insert("network", "guest", "pending", `{}`)).To(MatchError(ContainSubstring("source")))
		Expect(insert("network", "request", "approved", `{}`)).To(MatchError(ContainSubstring("state")))
		Expect(insert("network", "request", "pending", `[]`)).To(MatchError(ContainSubstring("value")))

		By("an entry of another org's agent is refused by the composite key")
		_, err = db.ExecContext(ctx, `INSERT INTO agent_environment_entries (org_id, agent_id, kind, source, state, value)
			VALUES ($1, gen_random_uuid(), 'network', 'request', 'pending', '{}')`, org)
		Expect(err).To(HaveOccurred())

		By("a task scope needs a task, and an agent scope has none")
		_, err = db.ExecContext(ctx, `INSERT INTO agent_environment_entries (org_id, agent_id, kind, source, state, value, scope)
			VALUES ($1, $2, 'network', 'request', 'pending', '{}', 'task')`, org, agent)
		Expect(err).To(MatchError(ContainSubstring("check")))
	})
})
