// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/encoding/protojson"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/reconciler"
	"github.com/stateracloud/koinon/internal/registryconn"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/fakebackend"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/pricing"
)

// The registry connections in the gateway State (ADR 0139 decision 9, #2005): two orgs with the same host and two
// logins. The State carries each grant and its login as a credential of kind registry, which only the gateway key
// opens, and nothing uses it for a request yet.
var _ = Describe("The registry connections of an agent's grants", func() {
	// The planted logins: obviously fake, low entropy, and never a real login.
	const (
		loginA = "koinon_test_not-a-real-registry-login-a"
		loginB = "koinon_test_not-a-real-registry-login-b"
		host   = "artifactory.example.com"
	)
	var (
		gk   *secretstore.RecipientKey
		logs *syncBuffer
		mg   *fakeModelGateway
		r    *reconciler.Reconciler
	)
	BeforeEach(func() {
		var err error
		gk, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		registerKey(gk.Public())
		logs = &syncBuffer{}
		mg = &fakeModelGateway{}
		r, err = reconciler.New(pool, fakebackend.New(), mg, reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace}, reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080},
			Egress:         &reconciler.Endpoint{Host: "koinon-mcp-gateway.koinon.svc", Port: 8081},
			Keys:           ring,
			Harnesses:      map[string]reconciler.Harness{harness.OpenCode: {Image: image}},
			URLPolicy:      testPolicy,
			MCPAckWait:     racescale.D(300 * time.Millisecond), MCPAckPoll: 20 * time.Millisecond,
			Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
		Expect(err).NotTo(HaveOccurred())
	})

	// connect adds a connection at host with the login to a new org, and grants it to a new agent of the org.
	connect := func(ctx SpecContext, login string) (org, user, agent pgtype.UUID, conn string) {
		GinkgoHelper()
		org, user = newOrg(ctx)
		a := newAgent(ctx, org, user)
		st := registryconn.NewStore(pool, staticRecipient{pub: gk.Public()})
		c, err := st.Create(ctx, org, audit.User(user), user, false, registryconn.Input{
			Name: "Artifactory", Host: host, Formats: []string{"npm"}, Placeholders: []string{"NPM_TOKEN"},
			Scheme: route.SchemeBasic, User: "reader", Secret: login,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Grant(ctx, org, audit.User(user), user, c.ID, a.ID.String())).To(Succeed())
		return org, user, a.ID, c.ID
	}
	registryCreds := func(s gateway.State, agent pgtype.UUID) []route.Credential {
		var out []route.Credential
		for _, c := range s.EgressCredentials {
			if c.Kind == route.KindRegistry && c.Agent == execution.UUIDString(agent.Bytes) {
				out = append(out, c)
			}
		}
		return out
	}
	// envelopeOf reads the sealed login that c names the way a gateway copy does: from registry_connections, as
	// text (migration 00163). The State carries the reference only; no envelope of it is in
	// gateway_sealed_envelopes.
	envelopeOf := func(ctx SpecContext, c route.Credential) []byte {
		GinkgoHelper()
		conn, ok := registryconn.ParseID(c.ID)
		Expect(ok).To(BeTrue())
		var login, hash string
		Expect(pool.QueryRow(ctx, `SELECT login::text, login_hash FROM registry_connections WHERE org_id = $1 AND id = $2`,
			c.OrgID, conn).Scan(&login, &hash)).To(Succeed())
		Expect(hash).To(Equal(c.Hash))
		Expect(forgecredfile.Hash([]byte(login))).To(Equal(hash))
		var stored int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM gateway_sealed_envelopes WHERE id = $1`, c.ID).Scan(&stored)).To(Succeed())
		Expect(stored).To(BeZero())
		return []byte(login)
	}
	keys := func() *secretstore.RecipientKeyring { return secretstore.NewRecipientKeyring(gk) }

	It("gives each org's agent only its own connection and login, which only the gateway key opens", func(ctx SpecContext) {
		orgA, userA, agentA, connA := connect(ctx, loginA)
		orgB, _, agentB, connB := connect(ctx, loginB)
		// An agent of org A with no grant gets nothing.
		bare := newAgent(ctx, orgA, userA)

		Expect(r.ReconcileAll(ctx)).To(Succeed())
		s := mg.last()

		credsA, credsB := registryCreds(s, agentA), registryCreds(s, agentB)
		Expect(credsA).To(HaveLen(1))
		Expect(credsB).To(HaveLen(1))
		Expect(registryCreds(s, bare.ID)).To(BeEmpty())
		a, b := credsA[0], credsB[0]
		Expect(a.OrgID).To(Equal(orgA.String()))
		Expect(b.OrgID).To(Equal(orgB.String()))
		Expect(a.ID).To(Equal(registryconn.IDPrefix + connA))
		Expect(b.ID).To(Equal(registryconn.IDPrefix + connB))
		Expect(a.Scheme).To(Equal(route.SchemeBasic))
		Expect(a.User).To(Equal("reader"))

		// The connections: one for each grant, at the same host, each naming its own org's login.
		Expect(s.EgressRegistryConnections).To(ConsistOf(
			And(HaveField("ID", connA), HaveField("OrgID", orgA.String()), HaveField("Host", host), HaveField("Credential", a.Name),
				HaveField("Placeholders", []string{"NPM_TOKEN"})),
			And(HaveField("ID", connB), HaveField("OrgID", orgB.String()), HaveField("Host", host), HaveField("Credential", b.Name)),
		))

		// The credentials are of kind registry. Each names the sealed login in its own org's row by its hash, and
		// only the gateway key opens it, as that org's login. A login under the name of the other org's does not open.
		Expect(a.Kind).To(Equal(gateway.KindRegistry))
		envA, envB := envelopeOf(ctx, a), envelopeOf(ctx, b)
		v, err := egress.OpenEnvelope(keys(), a.Ref(), envA)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal(loginA))
		v, err = egress.OpenEnvelope(keys(), b.Ref(), envB)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal(loginB))
		_, err = egress.OpenEnvelope(keys(), gateway.SealedRef{OrgID: b.OrgID, ID: b.ID, Hash: a.Hash}, envA)
		Expect(err).To(HaveOccurred())
		other, err := secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		_, err = egress.OpenEnvelope(secretstore.NewRecipientKeyring(other), a.Ref(), envA)
		Expect(err).To(HaveOccurred())
	})

	It("uses no login for a request yet", func(ctx SpecContext) {
		_, _, agent, _ := connect(ctx, loginA)
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		s := mg.last()
		creds := registryCreds(s, agent)
		Expect(creds).To(HaveLen(1))
		c := creds[0]

		// No route names the login.
		for _, rt := range s.EgressRoutes {
			Expect(rt.Credential).NotTo(Equal(c.Name), "route %s", rt.Name)
		}
		// The opener of a request refuses it, though the gateway key would open the envelope.
		env := envelopeOf(ctx, c)
		_, err := egress.SealedCredentials{Keys: keys(), Envelopes: staticEnvelope(env)}.Open(c)
		var oe *egress.OpenError
		Expect(err).To(BeAssignableToTypeOf(oe))
		// The gateway refuses a State in which a route names it.
		withRoute := append([]route.Route(nil), s.EgressRoutes...)
		withRoute = append(withRoute, route.Route{
			Name: "org/x/registry", Class: route.ClassRegistry, Org: c.Org, Agent: c.Agent,
			Host: host, Methods: []string{"GET"}, Credential: c.Name,
		})
		_, err = route.CheckCredentials(withRoute, s.EgressCredentials)
		Expect(err).To(MatchError(ContainSubstring("only a forge credential goes on a route")))
	})

	It("keeps the login out of the State, the database and the logs", func(ctx SpecContext) {
		connect(ctx, loginA)
		connect(ctx, loginB)
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		s := mg.last()
		wire, err := protojson.Marshal(staterev.Snapshot(s))
		Expect(err).NotTo(HaveOccurred())
		for _, login := range []string{loginA, loginB} {
			Expect(string(wire)).NotTo(ContainSubstring(login))
			Expect(fmt.Sprintf("%#v", s)).NotTo(ContainSubstring(login))
			Expect(logs.String()).NotTo(ContainSubstring(login))
			found, err := pgtest.Find(ctx, pool, login)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeEmpty())
		}

		// The control: the same searches find the clear value once a spec plants it.
		s.EgressRegistryConnections[0].Placeholders = append(s.EgressRegistryConnections[0].Placeholders, loginA)
		wire, err = protojson.Marshal(staterev.Snapshot(s))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(wire)).To(ContainSubstring(loginA))
		_, err = pool.Exec(ctx, `UPDATE registry_connections SET name = $1`, loginB)
		Expect(err).NotTo(HaveOccurred())
		found, err := pgtest.Find(ctx, pool, loginB)
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(ContainElement("registry_connections"))
	})
})
