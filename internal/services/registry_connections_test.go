// SPDX-License-Identifier: Apache-2.0

package services

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"

	connect "connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/auth"
	"github.com/stateracloud/koinon/internal/db/store"
	registryv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/registry/v1alpha1"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/mcpservers/mcpserverstest"
	"github.com/stateracloud/koinon/internal/registryconn"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// The planted logins of the specs: obviously fake, low entropy, and never a real login.
const (
	plantedLoginA = "koinon_test_not-a-real-registry-login-a"
	plantedLoginB = "koinon_test_not-a-real-registry-login-b"
)

// foundIn returns where the database holds needle (pgtest.Find).
func foundIn(ctx context.Context, pool *pgxpool.Pool, needle string) []string {
	GinkgoHelper()
	found, err := pgtest.Find(ctx, pool, needle)
	Expect(err).NotTo(HaveOccurred())
	return found
}

// The registry connections of an org (ADR 0139 decision 9, #2005): two orgs with the same host and two logins.
var _ = Describe("RegistryConnectionService", func() {
	var (
		s          *Server
		pool       *pgxpool.Pool
		recipient  mcpserverstest.Recipient
		logs       *bytes.Buffer
		orgA, orgB pgtype.UUID
		adminA     *auth.Principal
		adminB     *auth.Principal
		agentA     pgtype.UUID
		agentB     pgtype.UUID
	)
	BeforeEach(func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		pool = pgtest.StartTemplate(ctx).NewDB(ctx)
		recipient = mcpserverstest.NewRecipient(ctx, pool)
		logs = &bytes.Buffer{}
		s = &Server{
			pool: pool, q: store.New(pool), registryConns: registryconn.NewStore(pool, recipient),
			log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		}
		var userA, userB pgtype.UUID
		orgA, userA, _ = pgtest.NewOrg(ctx, pool)
		orgB, userB, _ = pgtest.NewOrg(ctx, pool)
		adminA = &auth.Principal{UserID: userA, Memberships: []auth.Membership{{OrgID: orgA, Role: store.OrgRoleAdmin}}}
		adminB = &auth.Principal{UserID: userB, Memberships: []auth.Membership{{OrgID: orgB, Role: store.OrgRoleAdmin}}}
		q := store.New(pool)
		a, err := q.CreateAgent(ctx, store.CreateAgentParams{OrgID: orgA, DisplayName: "builder-a", Harness: harness.OpenCode, CreatedBy: userA})
		Expect(err).NotTo(HaveOccurred())
		agentA = a.ID
		b, err := q.CreateAgent(ctx, store.CreateAgentParams{OrgID: orgB, DisplayName: "builder-b", Harness: harness.OpenCode, CreatedBy: userB})
		Expect(err).NotTo(HaveOccurred())
		agentB = b.ID
	})
	as := func(ctx SpecContext, p *auth.Principal) context.Context {
		return auth.WithPrincipal(context.Context(ctx), p)
	}
	api := func() registryAPI { return registryAPI{s} }
	input := func(secret string) *registryv1alpha1.RegistryConnectionInput {
		return &registryv1alpha1.RegistryConnectionInput{
			Name: "Artifactory", Host: "artifactory.example.com", PathPrefixes: []string{"/artifactory/api/npm/npm-remote/"},
			Formats:       []registryv1alpha1.RegistryFormat{registryv1alpha1.RegistryFormat_REGISTRY_FORMAT_NPM},
			DownloadHosts: []string{"downloads.example.net"}, GoHosts: []string{"go.example.com"}, Placeholders: []string{"NPM_TOKEN"},
			LoginScheme: registryv1alpha1.LoginScheme_LOGIN_SCHEME_BASIC, LoginUser: "reader", LoginSecret: secret,
		}
	}
	create := func(ctx SpecContext, p *auth.Principal, org pgtype.UUID, secret string) *registryv1alpha1.RegistryConnection {
		GinkgoHelper()
		res, err := api().CreateRegistryConnection(as(ctx, p), &registryv1alpha1.CreateRegistryConnectionRequest{OrgId: org.String(), Connection: input(secret)})
		Expect(err).NotTo(HaveOccurred())
		return res.GetConnection()
	}
	list := func(ctx SpecContext, p *auth.Principal, org pgtype.UUID) []*registryv1alpha1.RegistryConnection {
		GinkgoHelper()
		res, err := api().ListRegistryConnections(as(ctx, p), &registryv1alpha1.ListRegistryConnectionsRequest{OrgId: org.String()})
		Expect(err).NotTo(HaveOccurred())
		return res.GetConnections()
	}
	storedLogin := func(ctx SpecContext, org pgtype.UUID, id string) []byte {
		GinkgoHelper()
		var b []byte
		Expect(pool.QueryRow(ctx, `SELECT login::text FROM registry_connections WHERE org_id = $1 AND id = $2::uuid`, org, id).Scan(&b)).To(Succeed())
		return b
	}

	It("gives two orgs with the same host each its own connection and login, and shows neither org the other's", func(ctx SpecContext) {
		ca := create(ctx, adminA, orgA, plantedLoginA)
		cb := create(ctx, adminB, orgB, plantedLoginB)
		Expect(ca.GetHost()).To(Equal(cb.GetHost()))

		Expect(list(ctx, adminA, orgA)).To(HaveExactElements(HaveField("Id", ca.GetId())))
		Expect(list(ctx, adminB, orgB)).To(HaveExactElements(HaveField("Id", cb.GetId())))

		// The admin of one org cannot read, change, grant or delete in the other org.
		_, err := api().ListRegistryConnections(as(ctx, adminA), &registryv1alpha1.ListRegistryConnectionsRequest{OrgId: orgB.String()})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		_, err = api().DeleteRegistryConnection(as(ctx, adminA), &registryv1alpha1.DeleteRegistryConnectionRequest{OrgId: orgA.String(), Id: cb.GetId()})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		_, err = api().UpdateRegistryConnection(as(ctx, adminA), &registryv1alpha1.UpdateRegistryConnectionRequest{OrgId: orgA.String(), Id: cb.GetId(), Connection: input("")})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		// A grant of the other org's connection, or to the other org's agent, is not found.
		_, err = api().GrantRegistryConnection(as(ctx, adminA), &registryv1alpha1.GrantRegistryConnectionRequest{OrgId: orgA.String(), Id: cb.GetId(), AgentId: agentA.String()})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		_, err = api().GrantRegistryConnection(as(ctx, adminA), &registryv1alpha1.GrantRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId(), AgentId: agentB.String()})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		Expect(list(ctx, adminB, orgB)).To(HaveExactElements(HaveField("AgentIds", BeEmpty())))

		// Each login is sealed to the gateway key and bound to its own org and row: only the gateway key opens it,
		// and the envelope of one org does not open as the other's.
		envA, envB := storedLogin(ctx, orgA, ca.GetId()), storedLogin(ctx, orgB, cb.GetId())
		Expect(openLogin(recipient, orgA.String(), ca.GetId(), envA)).To(Equal(plantedLoginA))
		Expect(openLogin(recipient, orgB.String(), cb.GetId(), envB)).To(Equal(plantedLoginB))
		_, err = tryOpenLogin(recipient, orgB.String(), cb.GetId(), envA)
		Expect(err).To(HaveOccurred())
	})

	It("gives an agent a connection only by a grant, and takes it back", func(ctx SpecContext) {
		ca := create(ctx, adminA, orgA, plantedLoginA)
		Expect(list(ctx, adminA, orgA)[0].GetAgentIds()).To(BeEmpty())
		grant := &registryv1alpha1.GrantRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId(), AgentId: agentA.String()}
		_, err := api().GrantRegistryConnection(as(ctx, adminA), grant)
		Expect(err).NotTo(HaveOccurred())
		Expect(list(ctx, adminA, orgA)[0].GetAgentIds()).To(Equal([]string{agentA.String()}))
		ids, err := store.New(pool).ListAgentRegistryConnectionIDs(ctx, store.ListAgentRegistryConnectionIDsParams{OrgID: orgA, AgentID: agentA})
		Expect(err).NotTo(HaveOccurred())
		Expect(ids).To(HaveLen(1))

		_, err = api().RevokeRegistryConnection(as(ctx, adminA), &registryv1alpha1.RevokeRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId(), AgentId: agentA.String()})
		Expect(err).NotTo(HaveOccurred())
		Expect(list(ctx, adminA, orgA)[0].GetAgentIds()).To(BeEmpty())

		// A delete takes the grants with it.
		_, err = api().GrantRegistryConnection(as(ctx, adminA), grant)
		Expect(err).NotTo(HaveOccurred())
		_, err = api().DeleteRegistryConnection(as(ctx, adminA), &registryv1alpha1.DeleteRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId()})
		Expect(err).NotTo(HaveOccurred())
		Expect(list(ctx, adminA, orgA)).To(BeEmpty())
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM agent_registry_connections`).Scan(&n)).To(Succeed())
		Expect(n).To(BeZero())
	})

	It("refuses a member", func(ctx SpecContext) {
		member := &auth.Principal{UserID: adminA.UserID, Memberships: []auth.Membership{{OrgID: orgA, Role: store.OrgRoleMember}}}
		_, err := api().ListRegistryConnections(as(ctx, member), &registryv1alpha1.ListRegistryConnectionsRequest{OrgId: orgA.String()})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
	})

	It("keeps the login on a change without one, and needs a new one when the user name changes", func(ctx SpecContext) {
		ca := create(ctx, adminA, orgA, plantedLoginA)
		before := storedLogin(ctx, orgA, ca.GetId())
		in := input("")
		in.PathPrefixes = []string{"/artifactory/api/pypi/pypi-remote/"}
		res, err := api().UpdateRegistryConnection(as(ctx, adminA), &registryv1alpha1.UpdateRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId(), Connection: in})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.GetConnection().GetPathPrefixes()).To(Equal(in.GetPathPrefixes()))
		Expect(storedLogin(ctx, orgA, ca.GetId())).To(Equal(before))

		in.LoginUser = "another-reader"
		_, err = api().UpdateRegistryConnection(as(ctx, adminA), &registryv1alpha1.UpdateRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId(), Connection: in})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))

		in.LoginSecret = plantedLoginB
		_, err = api().UpdateRegistryConnection(as(ctx, adminA), &registryv1alpha1.UpdateRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId(), Connection: in})
		Expect(err).NotTo(HaveOccurred())
		Expect(openLogin(recipient, orgA.String(), ca.GetId(), storedLogin(ctx, orgA, ca.GetId()))).To(Equal(plantedLoginB))
	})

	It("does not move a stored login to another host: a new host needs the login again", func(ctx SpecContext) {
		ca := create(ctx, adminA, orgA, plantedLoginA)
		before := storedLogin(ctx, orgA, ca.GetId())
		in := input("")
		in.Host = "nexus.example.test"
		_, err := api().UpdateRegistryConnection(as(ctx, adminA), &registryv1alpha1.UpdateRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId(), Connection: in})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		Expect(err.Error()).NotTo(ContainSubstring(plantedLoginA))
		Expect(storedLogin(ctx, orgA, ca.GetId())).To(Equal(before))

		in.LoginSecret = plantedLoginB
		res, err := api().UpdateRegistryConnection(as(ctx, adminA), &registryv1alpha1.UpdateRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId(), Connection: in})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.GetConnection().GetHost()).To(Equal("nexus.example.test"))
		Expect(openLogin(recipient, orgA.String(), ca.GetId(), storedLogin(ctx, orgA, ca.GetId()))).To(Equal(plantedLoginB))
	})

	It("refuses a second connection at the same host and port in one org", func(ctx SpecContext) {
		create(ctx, adminA, orgA, plantedLoginA)
		_, err := api().CreateRegistryConnection(as(ctx, adminA), &registryv1alpha1.CreateRegistryConnectionRequest{OrgId: orgA.String(), Connection: input(plantedLoginB)})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeAlreadyExists))
	})

	It("leaves a port other than 443 to the platform admin, takes an internal name and refuses an IP address", func(ctx SpecContext) {
		in := input(plantedLoginA)
		in.Port = 8443
		_, err := api().CreateRegistryConnection(as(ctx, adminA), &registryv1alpha1.CreateRegistryConnectionRequest{OrgId: orgA.String(), Connection: in})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		Expect(err.Error()).To(ContainSubstring("platform admin"))

		platform := &auth.Principal{UserID: adminA.UserID, PlatformAdmin: true, Memberships: adminA.Memberships}
		res, err := api().CreateRegistryConnection(as(ctx, platform), &registryv1alpha1.CreateRegistryConnectionRequest{OrgId: orgA.String(), Connection: in})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.GetConnection().GetPort()).To(Equal(int32(8443)))
		// Every change of a connection on such a port needs the platform admin too.
		in.LoginSecret, in.Name = "", "Artifactory 2"
		_, err = api().UpdateRegistryConnection(as(ctx, adminA), &registryv1alpha1.UpdateRegistryConnectionRequest{OrgId: orgA.String(), Id: res.GetConnection().GetId(), Connection: in})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		_, err = api().UpdateRegistryConnection(as(ctx, platform), &registryv1alpha1.UpdateRegistryConnectionRequest{OrgId: orgA.String(), Id: res.GetConnection().GetId(), Connection: in})
		Expect(err).NotTo(HaveOccurred())

		// A company registry is often on an internal name: an org admin saves it, and the agent reaches it only
		// inside a range that the platform admin names (ADR 0139 decision 3).
		for _, host := range []string{"artifactory.corp.internal", "nexus.tools.svc.cluster.local"} {
			in := input(plantedLoginA)
			in.Host = host
			_, err := api().CreateRegistryConnection(as(ctx, adminA), &registryv1alpha1.CreateRegistryConnectionRequest{OrgId: orgA.String(), Connection: in})
			Expect(err).NotTo(HaveOccurred(), host)
		}
		for _, host := range []string{"10.0.0.5", "[fd00::1]", "localhost", "registry.localhost", "10.1", "127.1", "registry.127", "10.0x1", "1.2.3.0xa", "a_b.example.com", "-a.example.com"} {
			in := input(plantedLoginA)
			in.Host = host
			_, err := api().CreateRegistryConnection(as(ctx, platform), &registryv1alpha1.CreateRegistryConnectionRequest{OrgId: orgA.String(), Connection: in})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), host)
			Expect(err.Error()).NotTo(ContainSubstring(plantedLoginA), host)
		}
	})

	It("stores nothing when no gateway key is active", func(ctx SpecContext) {
		s.registryConns = registryconn.NewStore(pool, nil)
		_, err := api().CreateRegistryConnection(as(ctx, adminA), &registryv1alpha1.CreateRegistryConnectionRequest{OrgId: orgA.String(), Connection: input(plantedLoginA)})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
		Expect(list(ctx, adminA, orgA)).To(BeEmpty())
	})

	// The planted login is nowhere in clear text: not in a row of any table (the audit chain too), not in an
	// answer and not in the logs. The search is proved by its control: the same search finds the clear value once
	// a spec plants it in a column.
	It("keeps the login out of the database, the answers and the logs", func(ctx SpecContext) {
		ca := create(ctx, adminA, orgA, plantedLoginA)
		_, err := api().GrantRegistryConnection(as(ctx, adminA), &registryv1alpha1.GrantRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId(), AgentId: agentA.String()})
		Expect(err).NotTo(HaveOccurred())
		in := input(plantedLoginB)
		res, err := api().UpdateRegistryConnection(as(ctx, adminA), &registryv1alpha1.UpdateRegistryConnectionRequest{OrgId: orgA.String(), Id: ca.GetId(), Connection: in})
		Expect(err).NotTo(HaveOccurred())
		// A refused write logs and answers nothing of the login either.
		_, err = api().CreateRegistryConnection(as(ctx, adminA), &registryv1alpha1.CreateRegistryConnectionRequest{OrgId: orgA.String(), Connection: input(plantedLoginA)})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring(plantedLoginA))

		Expect(res.String()).NotTo(ContainSubstring(plantedLoginB))
		Expect(list(ctx, adminA, orgA)[0].String()).NotTo(Or(ContainSubstring(plantedLoginA), ContainSubstring(plantedLoginB)))
		Expect(logs.String()).NotTo(Or(ContainSubstring(plantedLoginA), ContainSubstring(plantedLoginB)))
		Expect(foundIn(ctx, pool, plantedLoginA)).To(BeEmpty())
		Expect(foundIn(ctx, pool, plantedLoginB)).To(BeEmpty())
		// Only the sealed value is stored, and it opens to the login.
		Expect(openLogin(recipient, orgA.String(), ca.GetId(), storedLogin(ctx, orgA, ca.GetId()))).To(Equal(plantedLoginB))

		// The control: the same search finds a clear value in a column.
		_, err = pool.Exec(ctx, `UPDATE agents SET display_name = $1 WHERE org_id = $2 AND id = $3`, plantedLoginB, orgA, agentA)
		Expect(err).NotTo(HaveOccurred())
		Expect(foundIn(ctx, pool, plantedLoginB)).To(ContainElement("agents"))
	})
})

// openLogin opens a stored login with the gateway key, as koinon-gateway does.
func openLogin(r mcpserverstest.Recipient, org, conn string, stored []byte) string {
	GinkgoHelper()
	v, err := tryOpenLogin(r, org, conn, stored)
	Expect(err).NotTo(HaveOccurred())
	return v
}

func tryOpenLogin(r mcpserverstest.Recipient, org, conn string, stored []byte) (string, error) {
	var env secretstore.EnvelopeV2
	if err := json.Unmarshal(stored, &env); err != nil {
		return "", err
	}
	plain, err := r.Key.Open(registryconn.Binding(org, conn), env)
	return string(plain), err
}
