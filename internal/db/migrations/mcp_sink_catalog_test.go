// SPDX-License-Identifier: Apache-2.0

package migrations_test

import (
	"database/sql"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pressly/goose/v3"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The sink catalog migration (#1065) marks a tool's declaration as an admin's only when no query of
// the gateway that writes a default declaration writes it. Each shape is read from the query that
// writes it, on the current schema, and then stored in a database at the version before the
// migration.
var _ = Describe("the sink catalog migration (#1065)", Ordered, func() {
	type shape struct {
		class, derivation  string
		args               []string
		untrusted, private pgtype.Bool
	}
	shapes := map[string]shape{}
	sources := map[string]sql.NullString{}
	// tool is the tool name of a shape's row.
	tool := strings.NewReplacer(" ", "_", "'", "").Replace

	BeforeAll(func(ctx SpecContext) {
		pool := pgtest.Start(ctx)
		org, _, _ := pgtest.NewOrg(ctx, pool)
		q := store.New(pool)
		newServer := func(name string) pgtype.UUID {
			var id pgtype.UUID
			Expect(pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, $2, 'https://'||$2||'.example.com/mcp') RETURNING id`, org, name).Scan(&id)).To(Succeed())
			return id
		}
		srv, moved := newServer("tracker"), newServer("moved")
		insert := func(server pgtype.UUID, name string) {
			_, err := q.InsertMCPTool(ctx, store.InsertMCPToolParams{OrgID: org, ServerID: server, Name: name, InputSchema: []byte(`{}`), ContentHash: strings.Repeat("a", 64)})
			Expect(err).NotTo(HaveOccurred())
		}
		declare := func(server pgtype.UUID, name string, d store.SetMCPToolDeclarationParams) {
			d.OrgID, d.ServerID, d.Name = org, server, name
			_, err := q.SetMCPToolDeclaration(ctx, d)
			Expect(err).NotTo(HaveOccurred())
		}
		read := func(server pgtype.UUID, name string) shape {
			t, err := q.GetMCPTool(ctx, store.GetMCPToolParams{OrgID: org, ServerID: server, Name: name})
			Expect(err).NotTo(HaveOccurred())
			return shape{string(t.SinkClass), string(t.SinkDerivation), t.AddressArgs, t.ResultUntrustedInput, t.ResultPrivateData}
		}
		fetch := store.SetMCPToolDeclarationParams{SinkClass: store.McpSinkClassExternalHigh, SinkDerivation: store.McpSinkDerivationFetch, AddressArgs: []string{"url"}}

		By("the defaults, each from a query that writes one")
		insert(srv, "added")
		shapes["a tool a sync added"] = read(srv, "added")

		insert(srv, "changed")
		declare(srv, "changed", fetch)
		_, err := q.UpdateMCPToolContent(ctx, store.UpdateMCPToolContentParams{OrgID: org, ServerID: srv, Name: "changed", InputSchema: []byte(`{}`), ContentHash: strings.Repeat("b", 64)})
		Expect(err).NotTo(HaveOccurred())
		shapes["a tool whose text changed"] = read(srv, "changed")

		insert(srv, "uncatalogued")
		_, err = q.SetMCPToolCatalogDeclaration(ctx, store.SetMCPToolCatalogDeclarationParams{
			OrgID: org, ServerID: srv, Name: "uncatalogued",
			SinkClass: store.McpSinkClassExternalHigh, SinkDerivation: store.McpSinkDerivationFetch, AddressArgs: []string{"url"},
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = q.ResetMCPToolCatalogDeclaration(ctx, store.ResetMCPToolCatalogDeclarationParams{OrgID: org, ServerID: srv, Name: "uncatalogued"})
		Expect(err).NotTo(HaveOccurred())
		shapes["a tool the catalog no longer declares"] = read(srv, "uncatalogued")

		insert(moved, "moved")
		declare(moved, "moved", fetch)
		_, err = q.ResetMCPToolDeclarations(ctx, store.ResetMCPToolDeclarationsParams{OrgID: org, ServerID: moved})
		Expect(err).NotTo(HaveOccurred())
		shapes["a tool of a server whose URL changed"] = read(moved, "moved")

		By("an admin's declarations")
		no, yes := pgtype.Bool{Bool: false, Valid: true}, pgtype.Bool{Bool: true, Valid: true}
		for name, d := range map[string]store.SetMCPToolDeclarationParams{
			"an admin's fetch declaration":                                      fetch,
			"an admin's code_host declaration":                                  {SinkClass: store.McpSinkClassExternalHigh, SinkDerivation: store.McpSinkDerivationCodeHost, AddressArgs: []string{"owner", "repo"}},
			"an admin's external-high fixed declaration with address arguments": {SinkClass: store.McpSinkClassExternalHigh, SinkDerivation: store.McpSinkDerivationFixed, AddressArgs: []string{"channel"}},
			"an admin's class none":                                             {SinkClass: store.McpSinkClassNone, SinkDerivation: store.McpSinkDerivationFixed, AddressArgs: []string{}},
			"an admin's result legs":                                            {SinkClass: store.McpSinkClassExternalHigh, SinkDerivation: store.McpSinkDerivationFixed, AddressArgs: []string{}, ResultUntrustedInput: no, ResultPrivateData: yes},
			"an admin's default":                                                {SinkClass: store.McpSinkClassExternalHigh, SinkDerivation: store.McpSinkDerivationFixed, AddressArgs: []string{}},
		} {
			insert(srv, tool(name))
			declare(srv, tool(name), d)
			shapes[name] = read(srv, tool(name))
		}

		By("each shape in a database before the migration")
		names, err := fs.Glob(migrations.FS, "*_mcp_sink_catalog.sql")
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(HaveLen(1))
		version, err := strconv.ParseInt(strings.SplitN(names[0], "_", 2)[0], 10, 64)
		Expect(err).NotTo(HaveOccurred())
		old, err := sql.Open("pgx", pgtest.Run(ctx))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(old.Close)
		provider, err := goose.NewProvider(goose.DialectPostgres, old, migrations.FS)
		Expect(err).NotTo(HaveOccurred())
		_, err = provider.UpTo(ctx, version-1)
		Expect(err).NotTo(HaveOccurred())
		var oldOrg, oldSrv string
		Expect(old.QueryRowContext(ctx, `INSERT INTO orgs (slug, display_name, kind, deleted_at) VALUES ('before', 'Before', 'personal', now()) RETURNING id`).Scan(&oldOrg)).To(Succeed())
		Expect(old.QueryRowContext(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, 'tracker', 'https://mcp.example.com/mcp') RETURNING id`, oldOrg).Scan(&oldSrv)).To(Succeed())
		for name, s := range shapes {
			_, err := old.ExecContext(ctx, `INSERT INTO mcp_tools (org_id, server_id, name, content_hash, sink_class, sink_derivation, address_args, result_untrusted_input, result_private_data)
				VALUES ($1, $2, $3, repeat('a', 64), $4, $5, $6, $7, $8)`, oldOrg, oldSrv, tool(name), s.class, s.derivation, s.args, s.untrusted, s.private)
			Expect(err).NotTo(HaveOccurred(), name)
		}
		_, err = provider.Up(ctx)
		Expect(err).NotTo(HaveOccurred())
		rows, err := old.QueryContext(ctx, `SELECT name, declaration_source FROM mcp_tools WHERE org_id = $1`, oldOrg)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(rows.Close)
		for rows.Next() {
			var name string
			var src sql.NullString
			Expect(rows.Scan(&name, &src)).To(Succeed())
			sources[name] = src
		}
		Expect(rows.Err()).NotTo(HaveOccurred())
	}, NodeTimeout(3*time.Minute))

	DescribeTable("marks a declaration as an admin's only when no default writer makes it",
		func(name string, byAdmin bool) {
			src, ok := sources[tool(name)]
			Expect(ok).To(BeTrue(), "no row for %q", name)
			if byAdmin {
				Expect(src.String).To(Equal("admin"), "%q: %+v", name, shapes[name])
			} else {
				Expect(src.Valid).To(BeFalse(), "%q: %+v", name, shapes[name])
			}
		},
		Entry(nil, "a tool a sync added", false),
		Entry(nil, "a tool whose text changed", false),
		Entry(nil, "a tool the catalog no longer declares", false),
		Entry(nil, "a tool of a server whose URL changed", false),
		// An admin's declaration that is the default cannot be told from the default: the catalog may
		// declare the tool.
		Entry(nil, "an admin's default", false),
		Entry(nil, "an admin's fetch declaration", true),
		Entry(nil, "an admin's code_host declaration", true),
		Entry(nil, "an admin's external-high fixed declaration with address arguments", true),
		Entry(nil, "an admin's class none", true),
		Entry(nil, "an admin's result legs", true),
	)
})
