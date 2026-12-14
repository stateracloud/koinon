// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/agentconfig"
	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/connections"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/faketls"
	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/reconciler"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/fakebackend"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/pricing"
	"github.com/stateracloud/koinon/templates"
)

// staticRecipient is the gateway's public key, as gatewaykeys.PublicKeys gives it.
type staticRecipient struct {
	pub secretstore.RecipientPublicKey
}

func (s staticRecipient) Current() (secretstore.RecipientPublicKey, error) { return s.pub, nil }

// staticEnvelope gives the one envelope that a spec fetched, for any ref.
type staticEnvelope []byte

func (s staticEnvelope) Envelope(gateway.SealedRef) ([]byte, bool) { return s, true }

// rotatingRecipient is a gateway key source whose key the spec can change between passes.
type rotatingRecipient struct {
	pub *secretstore.RecipientPublicKey
}

func (s rotatingRecipient) Current() (secretstore.RecipientPublicKey, error) { return *s.pub, nil }

// registerKey stores the gateway key as a retiring row (the table allows one active key, and the specs make many keys): a
// sealed envelope may name only an active or retiring key (migration 00129).
func registerKey(pub secretstore.RecipientPublicKey) {
	GinkgoHelper()
	_, err := pool.Exec(context.Background(), `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at, retiring_at)
		VALUES ($1, 'hpke-aaaa-bbbb-cccc', $2, 'retiring', now(), now()) ON CONFLICT (key_id) DO NOTHING`, pub.ID(), []byte("koinon_test_not-a-real-public-key-padding"))
	Expect(err).NotTo(HaveOccurred())
}

var _ = Describe("The forge credential of an agent (#1086 part C)", func() {
	const mcpSecret, mcpDir = "koinon-gateway-mcp", "/secrets/mcp"
	var (
		kube *fake.Clientset
		mg   *fakeModelGateway
		gk   *secretstore.RecipientKey
	)

	BeforeEach(func() {
		kube = fake.NewClientset()
		mg = &fakeModelGateway{}
		var err error
		gk, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		registerKey(gk.Public())
	})

	// newReconcilerWith builds a reconciler with the gateway key source (none when recipient is nil), the
	// code-host token minter and koinon-gateway's egress listener; opts change the config last.
	newReconcilerWith := func(recipient reconciler.RecipientKeys, tokens reconciler.GitHubTokens, opts ...func(*reconciler.Config)) *reconciler.Reconciler {
		GinkgoHelper()
		osg := fakebackend.New()
		cfg := reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080},
			Egress:         &reconciler.Endpoint{Host: "koinon-mcp-gateway.koinon.svc", Port: 8081},
			Keys:           ring,
			ProviderKeys:   reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: "koinon-gateway-providers"},
			ProviderKeyDir: "/secrets/providers",
			MCPKeys:        reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: mcpSecret},
			MCPKeyDir:      mcpDir, ForgeRecipient: recipient,
			Harnesses: map[string]reconciler.Harness{
				harness.OpenCode: {Image: image},
			},
			GitHub: tokens, URLPolicy: testPolicy,
			MCPAckWait: racescale.D(300 * time.Millisecond), MCPAckPoll: 20 * time.Millisecond,
			Logger: slog.New(slog.NewTextHandler(&syncBuffer{}, nil)),
		}
		for _, o := range opts {
			o(&cfg)
		}
		r, err := reconciler.New(pool, osg, mg, reconciler.KubeSecrets{Client: kube, Namespace: namespace}, cfg)
		Expect(err).NotTo(HaveOccurred())
		return r
	}
	newReconciler := func(recipient reconciler.RecipientKeys) *reconciler.Reconciler {
		GinkgoHelper()
		return newReconcilerWith(recipient, fixedTokens{})
	}

	// readAgentAt makes an active agent of a new org with a repo.read grant on the connection's site: site
	// adds its fields (baseUrl, caBundle) to the connection's config.
	readAgentAt := func(ctx SpecContext, site map[string]any) (org, agent pgtype.UUID) {
		GinkgoHelper()
		org, user := newOrg(ctx)
		conn := newCodeHostConnection(ctx, org, user, site)
		a, err := q.CreateAgent(ctx, store.CreateAgentParams{OrgID: org, DisplayName: "Forge helper", Harness: harness.OpenCode, CreatedBy: user})
		Expect(err).NotTo(HaveOccurred())
		bindRead(ctx, org, user, a.ID, conn, "acme/widgets")
		keepWarm(ctx, org, a.ID)
		return org, a.ID
	}
	// readAgent makes an active agent of a new org with a repo.read grant on github.com.
	readAgent := func(ctx SpecContext) (org, agent pgtype.UUID) {
		GinkgoHelper()
		return readAgentAt(ctx, nil)
	}
	routesOf := func(agent pgtype.UUID) []route.Route {
		GinkgoHelper()
		var out []route.Route
		for _, rt := range mg.last().EgressRoutes {
			if rt.Agent == execution.UUIDString(agent.Bytes) {
				out = append(out, rt)
			}
		}
		return out
	}

	credOf := func(agent pgtype.UUID) []route.Credential {
		GinkgoHelper()
		var out []route.Credential
		for _, c := range mg.last().EgressCredentials {
			if c.Agent == execution.UUIDString(agent.Bytes) {
				out = append(out, c)
			}
		}
		return out
	}
	// envelopeOf reads the stored envelope that the credential names (what koinon-api gives a gateway copy).
	envelopeOf := func(ctx SpecContext, c route.Credential) []byte {
		GinkgoHelper()
		var b []byte
		Expect(pool.QueryRow(ctx, `SELECT envelope FROM gateway_sealed_envelopes WHERE org_id = $1 AND id = $2 AND hash = $3`,
			c.OrgID, c.ID, c.Hash).Scan(&b)).To(Succeed())
		return b
	}
	envelopeCount := func(ctx SpecContext, org pgtype.UUID) int {
		GinkgoHelper()
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM gateway_sealed_envelopes WHERE org_id = $1`, org).Scan(&n)).To(Succeed())
		return n
	}
	envelopes := func(b []byte) egress.EnvelopeSource { return staticEnvelope(b) }

	It("seals the token to the gateway key, names the envelope in the state, and the gateway opens it", func(ctx SpecContext) {
		pub := gk.Public()
		r := newReconciler(staticRecipient{pub: pub})
		org, agent := readAgent(ctx)
		Expect(r.ReconcileAll(ctx)).To(Succeed())

		creds := credOf(agent)
		Expect(creds).To(HaveLen(1))
		c := creds[0]
		ref := execution.UUIDString(agent.Bytes)
		Expect(c.Name).To(Equal(reconciler.CodeHostCredentialName(gateway.AgentRef{Org: c.Org, Name: ref})))
		Expect(c.Scheme).To(Equal(route.SchemeBasic))
		Expect(c.User).To(Equal(reconciler.ForgeUser))
		Expect(c.OrgID).To(Equal(org.String()))
		Expect(c.ID).To(Equal(forgecredfile.ID(agent)))
		Expect(c.Hash).To(HavePrefix("sha256:"))

		// The agent's forge routes name the credential.
		named := false
		for _, rt := range mg.last().EgressRoutes {
			if rt.Agent == ref && rt.Credential == c.Name {
				named = true
			}
		}
		Expect(named).To(BeTrue())

		// The envelope is ciphertext in the table: the token is not in it or in the state, and no key file
		// holds it (the mount of the MCP keys stays, but a forge credential is no file any more).
		b := envelopeOf(ctx, c)
		Expect(forgecredfile.Hash(b)).To(Equal(c.Hash))
		Expect(string(b)).NotTo(ContainSubstring("koinon_test_not-a-real-token"))
		Expect(fmt.Sprintf("%#v", mg.last())).NotTo(ContainSubstring("koinon_test_not-a-real-token"))
		if s, err := kube.CoreV1().Secrets(namespace).Get(ctx, mcpSecret, metav1.GetOptions{}); err == nil {
			for name := range s.Data {
				Expect(name).NotTo(HavePrefix("forgev2-"))
			}
		}

		// The gateway's opener reads the token from the fetched envelope.
		v, err := egress.SealedCredentials{Keys: secretstore.NewRecipientKeyring(gk), Envelopes: envelopes(b)}.Open(c)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("koinon_test_not-a-real-token"))

		// An unchanged token keeps its envelope: no new seal, no new row.
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		Expect(credOf(agent)).To(Equal(creds))
		Expect(envelopeCount(ctx, org)).To(Equal(1))
	})

	// Issue #1786: the CA bundle of the connection goes on the forge routes, so koinon-gateway verifies the
	// host that a private CA signs as koinon-api does.
	It("puts the CA bundle of the connection on the agent's forge allow routes, and on no other route", func(ctx SpecContext) {
		const host = "ghe.example.com"
		set, err := faketls.Make("koinon-test GHE CA", []string{host})
		Expect(err).NotTo(HaveOccurred())
		r := newReconciler(staticRecipient{pub: gk.Public()})
		_, agent := readAgentAt(ctx, map[string]any{"baseUrl": "https://" + host, "caBundle": string(set.CA)})
		_, plain := readAgent(ctx)
		Expect(r.ReconcileAll(ctx)).To(Succeed())

		routes := routesOf(agent)
		Expect(routes).NotTo(BeEmpty())
		allow := 0
		for _, rt := range routes {
			Expect(rt.Host).To(Equal(host))
			if rt.Deny {
				Expect(rt.CABundle).To(BeEmpty(), rt.Name)
				continue
			}
			allow++
			Expect(rt.CABundle).To(Equal(string(set.CA)), rt.Name)
		}
		Expect(allow).To(BeNumerically(">", 0))
		// The gateway takes the set: the bundle is on exact routes of the org only.
		_, err = route.Compile(mg.last().EgressRoutes)
		Expect(err).NotTo(HaveOccurred())
		// A connection without a bundle gives routes without one.
		Expect(routesOf(plain)).NotTo(BeEmpty())
		for _, rt := range routesOf(plain) {
			Expect(rt.CABundle).To(BeEmpty(), rt.Name)
		}
	})

	It("closes the agent's forge routes when a certificate of its connection's stored CA bundle does not parse, and keeps them; other agents keep theirs", func(ctx SpecContext) {
		set, err := faketls.Make("koinon-test GHE CA", []string{"ghe.example.com"})
		Expect(err).NotTo(HaveOccurred())
		malformed := string(set.CA) + string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("koinon-test-not-a-cert")}))
		r := newReconciler(staticRecipient{pub: gk.Public()})
		_, bad := readAgentAt(ctx, map[string]any{"baseUrl": "https://ghe.example.com", "caBundle": malformed})
		_, good := readAgentAt(ctx, map[string]any{"baseUrl": "https://ghe.example.com", "caBundle": string(set.CA)})
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		// The routes stay, so a host pattern route of the agent cannot serve the forge host in their place
		// (ADR 0129 decision 3). Their bundle is a value that the gateway refuses, so the gateway closes
		// them; the stored bundle is not sent.
		Expect(routesOf(bad)).NotTo(BeEmpty())
		for _, rt := range routesOf(bad) {
			if rt.Deny {
				continue
			}
			Expect(rt.CABundle).NotTo(BeEmpty(), rt.Name)
			Expect(rt.CABundle).NotTo(Equal(malformed), rt.Name)
			_, err := codehost.ParseCABundle(rt.CABundle)
			Expect(err).To(HaveOccurred(), rt.Name)
		}
		_, err = route.Compile(mg.last().EgressRoutes)
		Expect(err).NotTo(HaveOccurred())
		Expect(routesOf(good)).NotTo(BeEmpty())
		for _, rt := range routesOf(good) {
			if !rt.Deny {
				Expect(rt.CABundle).To(Equal(string(set.CA)), rt.Name)
			}
		}
	})

	It("seals the token again when the gateway key changes: the new key opens the new envelope, the old key does not", func(ctx SpecContext) {
		pub := gk.Public()
		r := newReconciler(rotatingRecipient{pub: &pub})
		_, agent := readAgent(ctx)
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		before := credOf(agent)
		Expect(before).To(HaveLen(1))

		gk2, err := secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		pub = gk2.Public()
		registerKey(pub)

		Expect(r.ReconcileAll(ctx)).To(Succeed())
		after := credOf(agent)
		Expect(after).To(HaveLen(1))
		Expect(after[0].Hash).NotTo(Equal(before[0].Hash), "a new gateway key gives a new envelope and a new hash")
		Expect(after[0].ID).To(Equal(before[0].ID), "the credential ID stays")

		b := envelopeOf(ctx, after[0])
		v, err := egress.SealedCredentials{Keys: secretstore.NewRecipientKeyring(gk2), Envelopes: envelopes(b)}.Open(after[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(Equal("koinon_test_not-a-real-token"))
		_, err = egress.SealedCredentials{Keys: secretstore.NewRecipientKeyring(gk), Envelopes: envelopes(b)}.Open(after[0])
		Expect(err).To(HaveOccurred(), "the old gateway key cannot open the resealed token")
	})

	Describe("the credential faults of the gateway copies (ADR 0132 decision 6, rule 1)", func() {
		var copyID string
		BeforeEach(func() {
			copyID = "forge-fault-copy-" + uuid.NewString()
			// Report writes the row with its own stream id, so the cleanup of keepCopyLive does not always remove it:
			// a live copy that never acks again would make every later spec wait for it.
			DeferCleanup(func() {
				_ = staterev.ForgetCopy(context.Background(), pool, copyID, "")
				_, _ = pool.Exec(context.Background(), "DELETE FROM gateway_state_faults WHERE copy_id = $1", copyID)
			})
		})
		// fault makes the copy report one fault of the credential c, as the gateway's Report does.
		fault := func(ctx SpecContext, gen int64, rev int64, c route.Credential, reason gateway.FaultReason) {
			GinkgoHelper()
			hf := staterev.HalfFaults{Generation: gen, Revision: rev}
			if reason != "" {
				hf.Faults = []gateway.CredentialFault{{ID: c.ID, Hash: c.Hash, Reason: reason}}
			}
			_, _, err := staterev.Report(ctx, pool, staterev.ReportInput{
				CopyID: copyID, ServesMCP: true, ServesModel: true, Faults: map[gwv1.Half]staterev.HalfFaults{gwv1.Half_HALF_MCP: hf},
			})
			Expect(err).NotTo(HaveOccurred())
		}
		forgeRowOf := func(ctx SpecContext, org, agent pgtype.UUID) store.GetGatewayAgentForgeRow {
			GinkgoHelper()
			row, err := q.GetGatewayAgentForge(ctx, store.GetGatewayAgentForgeParams{OrgID: org, AgentID: agent})
			Expect(err).NotTo(HaveOccurred())
			return row
		}
		// ackRow acks the revision of the row with the copy, as the gateway does after it fetched the credential.
		ackRow := func(ctx SpecContext, row store.GetGatewayAgentForgeRow) {
			GinkgoHelper()
			Expect(row.StateRevision.Valid).To(BeTrue())
			for _, h := range []gwv1.Half{gwv1.Half_HALF_MODEL, gwv1.Half_HALF_MCP} {
				Expect(staterev.Ack(ctx, pool, copyID, row.StateRevision.Int64, h)).To(Succeed())
			}
		}

		It("keeps the credential not served while a copy reports a transient fault, and serves it when the fault clears", func(ctx SpecContext) {
			keepCopyLive(copyID, "s1", true)
			r := newReconciler(staticRecipient{pub: gk.Public()})
			// A first agent stores a revision, and the copy acks it: the copy is then a serving copy, which the
			// reconciler waits for, and the fake gateway copy of the suite does not serve the row alone.
			readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			syncCopy(ctx, copyID)
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			c := credOf(agent)[0]
			row := forgeRowOf(ctx, org, agent)
			ackRow(ctx, row)

			fault(ctx, 1, row.StateRevision.Int64, c, gateway.FaultFetchUnavailable)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			after := forgeRowOf(ctx, org, agent)
			Expect(after.ServedAt.Valid).To(BeFalse(), "a transient fault keeps the credential not served")
			Expect(after.Failure).To(BeEmpty(), "the run waits; it does not fail")
			Expect(credOf(agent)).To(Equal([]route.Credential{c}), "no new seal for a transient fault")

			fault(ctx, 2, row.StateRevision.Int64, c, "")
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(forgeRowOf(ctx, org, agent).ServedAt.Valid).To(BeTrue())
		})

		It("never marks a credential served when a copy reports its fault and acks it between the two reads", func(ctx SpecContext) {
			keepCopyLive(copyID, "s1", true)
			r := newReconciler(staticRecipient{pub: gk.Public()})
			readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			syncCopy(ctx, copyID)
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			c := credOf(agent)[0]
			row := forgeRowOf(ctx, org, agent)
			Expect(row.ServedAt.Valid).To(BeFalse())

			// One Report, as a copy sends it: the fault list of the revision and the ack of that revision, in one
			// transaction. It commits while the pass reads the gateway state.
			var once sync.Once
			r.SetForgeReadHookForTest(func() {
				once.Do(func() {
					rev := row.StateRevision.Int64
					_, _, err := staterev.Report(ctx, pool, staterev.ReportInput{
						CopyID: copyID, ServesMCP: true, ServesModel: true,
						Applied: map[gwv1.Half]int64{gwv1.Half_HALF_MCP: rev, gwv1.Half_HALF_MODEL: rev},
						Faults: map[gwv1.Half]staterev.HalfFaults{gwv1.Half_HALF_MCP: {Generation: 1, Revision: rev, Faults: []gateway.CredentialFault{
							{ID: c.ID, Hash: c.Hash, Reason: gateway.FaultFetchUnavailable},
						}}},
					})
					Expect(err).NotTo(HaveOccurred())
				})
			})
			DeferCleanup(func() { r.SetForgeReadHookForTest(nil) })
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(forgeRowOf(ctx, org, agent).ServedAt.Valid).To(BeFalse(), "the copy that acked reports a fault for the credential")
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(forgeRowOf(ctx, org, agent).ServedAt.Valid).To(BeFalse(), "the fault stays until the copy clears it")

			fault(ctx, 2, row.StateRevision.Int64, c, "")
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(forgeRowOf(ctx, org, agent).ServedAt.Valid).To(BeTrue())
		})

		It("keeps the credential not served when the fault lists cannot be read", func(ctx SpecContext) {
			keepCopyLive(copyID, "s1", true)
			r := newReconciler(staticRecipient{pub: gk.Public()})
			readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			syncCopy(ctx, copyID)
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			c := credOf(agent)[0]
			row := forgeRowOf(ctx, org, agent)
			fault(ctx, 1, row.StateRevision.Int64, c, gateway.FaultFetchUnavailable)
			_, err := pool.Exec(ctx, "UPDATE gateway_state_faults SET faults = '\"not a list\"'::jsonb WHERE copy_id = $1", copyID)
			Expect(err).NotTo(HaveOccurred())
			ackRow(ctx, row)

			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(forgeRowOf(ctx, org, agent).ServedAt.Valid).To(BeFalse(), "a copy that acked may still hold a fault: unreadable faults mean not served")
		})

		It("keeps a rotated seal not served until a copy acks the revision that names it", func(ctx SpecContext) {
			keepCopyLive(copyID, "s1", true)
			pub := gk.Public()
			r := newReconciler(rotatingRecipient{pub: &pub})
			readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			syncCopy(ctx, copyID)
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			first := credOf(agent)[0]
			row := forgeRowOf(ctx, org, agent)
			ackRow(ctx, row)
			fault(ctx, 1, row.StateRevision.Int64, first, gateway.FaultFetchUnavailable)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(forgeRowOf(ctx, org, agent).ServedAt.Valid).To(BeFalse())

			By("the gateway key rotates: a new seal with a new hash, in a later revision")
			gk2, err := secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
			Expect(err).NotTo(HaveOccurred())
			pub = gk2.Public()
			registerKey(pub)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(credOf(agent)[0].Hash).NotTo(Equal(first.Hash))
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			after := forgeRowOf(ctx, org, agent)
			Expect(after.StateRevision.Int64).To(BeNumerically(">", row.StateRevision.Int64), "the row waits for the revision that names the new seal")
			Expect(after.ServedAt.Valid).To(BeFalse(), "the copy acked only the older revision and has not fetched the new envelope")
		})

		It("seals again once for a permanent fault, and fails the run when the fault comes back", func(ctx SpecContext) {
			keepCopyLive(copyID, "s1", true)
			r := newReconciler(staticRecipient{pub: gk.Public()})
			// A first agent stores a revision, and the copy acks it: the copy is then a serving copy, which the
			// reconciler waits for, and the fake gateway copy of the suite does not serve the row alone.
			readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			syncCopy(ctx, copyID)
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			first := credOf(agent)[0]
			row := forgeRowOf(ctx, org, agent)
			Expect(row.ServedAt.Valid).To(BeFalse(), "no copy acked the revision yet")
			ackRow(ctx, row)

			fault(ctx, 1, row.StateRevision.Int64, first, gateway.FaultHashMismatch)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(forgeRowOf(ctx, org, agent).ServedAt.Valid).To(BeFalse())
			Eventually(func() string {
				Expect(r.ReconcileAll(ctx)).To(Succeed())
				return credOf(agent)[0].Hash
			}, 10*time.Second, 50*time.Millisecond).ShouldNot(Equal(first.Hash), "the token is sealed again, once")
			second := credOf(agent)[0]
			Expect(second.ID).To(Equal(first.ID))
			Expect(forgeRowOf(ctx, org, agent).Failure).To(BeEmpty(), "one permanent fault is not a failure yet")

			fault(ctx, 2, row.StateRevision.Int64, second, gateway.FaultOpenFailed)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(credOf(agent)[0].Hash).To(Equal(second.Hash), "no third seal")
			final := forgeRowOf(ctx, org, agent)
			Expect(final.Failure).To(ContainSubstring("open_failed"))
			Expect(final.Failure).NotTo(ContainSubstring("koinon_test_not-a-real-token"))
			Expect(final.ServedAt.Valid).To(BeFalse())
		})
	})

	Describe("a mint or a seal that fails when the code-host binding changes (#1775)", func() {
		var (
			fail       *atomic.Bool
			r          *reconciler.Reconciler
			org, user  pgtype.UUID
			agent      pgtype.UUID
			conn       pgtype.UUID
			pathsNamed = func(rt route.Route, repo string) bool {
				for _, p := range rt.Paths {
					if strings.Contains(p, "/"+repo) {
						return true
					}
				}
				return false
			}
		)
		// start runs a first pass with the binding acme/widgets, and returns the credential that it published.
		start := func(ctx SpecContext, expires time.Time) route.Credential {
			GinkgoHelper()
			fail = &atomic.Bool{}
			r = newReconcilerWith(staticRecipient{pub: gk.Public()}, faultyTokens{fail: fail, expires: expires})
			org, user = newOrg(ctx)
			conn = newCodeHostConnection(ctx, org, user, nil)
			a, err := q.CreateAgent(ctx, store.CreateAgentParams{OrgID: org, DisplayName: "Forge helper", Harness: harness.OpenCode, CreatedBy: user})
			Expect(err).NotTo(HaveOccurred())
			agent = a.ID
			bindRead(ctx, org, user, agent, conn, "acme/widgets")
			keepWarm(ctx, org, agent)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			creds := credOf(agent)
			Expect(creds).To(HaveLen(1))
			return creds[0]
		}
		// allowRoutes are the forge allow routes of the agent that name a repository of repos.
		allowRoutes := func(repo string) []route.Route {
			GinkgoHelper()
			var out []route.Route
			for _, rt := range routesOf(agent) {
				if rt.Class == route.ClassForge && !rt.Deny && pathsNamed(rt, repo) {
					out = append(out, rt)
				}
			}
			return out
		}

		It("keeps the previous credential on the routes of the repositories of both bindings, and names no credential the State holds on the others", func(ctx SpecContext) {
			before := start(ctx, time.Now().Add(time.Hour))
			Expect(allowRoutes("widgets")).NotTo(BeEmpty())

			By("a repository is added, and the mint of the token for the new scope fails")
			bindRead(ctx, org, user, agent, conn, "acme/widgets", "acme/gadgets")
			fail.Store(true)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(credOf(agent)).To(Equal([]route.Credential{before}), "the token minted for acme/widgets stays in the State")
			Expect(allowRoutes("widgets")).NotTo(BeEmpty())
			for _, rt := range allowRoutes("widgets") {
				Expect(rt.Credential).To(Equal(before.Name), "a route of both bindings keeps the previous credential: %s", rt.Name)
			}
			Expect(allowRoutes("gadgets")).NotTo(BeEmpty(), "the routes of the new repository stay, so no other route serves its host")
			for _, rt := range allowRoutes("gadgets") {
				Expect(rt.Credential).NotTo(BeEmpty(), "the route of the new repository is never served without a credential: %s", rt.Name)
				Expect(rt.Credential).NotTo(Equal(before.Name),
					"the token minted for acme/widgets is never sent for acme/gadgets: %s", rt.Name)
				for _, c := range mg.last().EgressCredentials {
					Expect(c.Name).NotTo(Equal(rt.Credential), "the State holds no credential for %s: it is refused with credential_unavailable", rt.Name)
				}
			}
			row, err := q.GetGatewayAgentForge(ctx, store.GetGatewayAgentForgeParams{OrgID: org, AgentID: agent})
			Expect(err).NotTo(HaveOccurred())
			Expect(row.Failure).To(ContainSubstring("mint the code-host token"), "a new run start still sees the cause")

			By("the mint works again: the next pass publishes the new seal on every route")
			fail.Store(false)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			after := credOf(agent)
			Expect(after).To(HaveLen(1))
			Expect(after[0].Hash).NotTo(Equal(before.Hash))
			for _, repo := range []string{"widgets", "gadgets"} {
				for _, rt := range allowRoutes(repo) {
					Expect(rt.Credential).To(Equal(after[0].Name), "%s", rt.Name)
				}
			}
		})

		It("keeps no credential when the binding moves to another connection and the mint fails", func(ctx SpecContext) {
			start(ctx, time.Now().Add(time.Hour))
			other := newCodeHostConnection(ctx, org, user, nil)
			bindRead(ctx, org, user, agent, other, "acme/widgets")
			fail.Store(true)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(credOf(agent)).To(BeEmpty(), "a token of one connection is never sent for another")
		})

		It("keeps no credential when the previous token has expired", func(ctx SpecContext) {
			start(ctx, time.Now().Add(-time.Minute))
			bindRead(ctx, org, user, agent, conn, "acme/widgets", "acme/gadgets")
			fail.Store(true)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(credOf(agent)).To(BeEmpty(), "an expired token is not kept")
		})

		DescribeTable("keeps no credential when the previous token is not good for more than the margin",
			func(ctx SpecContext, expires func() time.Time, why string) {
				start(ctx, expires())
				bindRead(ctx, org, user, agent, conn, "acme/widgets", "acme/gadgets")
				fail.Store(true)
				Expect(r.ReconcileAll(ctx)).To(Succeed())
				Expect(credOf(agent)).To(BeEmpty(), why)
			},
			Entry("it expires within 1 minute", func() time.Time { return time.Now().Add(30 * time.Second) }, "a token inside the margin is not kept"),
			Entry("it has no expiry", func() time.Time { return time.Time{} }, "a token with no expiry is not kept"),
		)
	})

	It("delivers no credential without a gateway key source, so the forge routes fail closed", func(ctx SpecContext) {
		r := newReconciler(nil)
		org, agent := readAgent(ctx)
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		Expect(credOf(agent)).To(BeEmpty())
		Expect(envelopeCount(ctx, org)).To(BeZero())
		row, err := q.GetGatewayAgentForge(ctx, store.GetGatewayAgentForgeParams{OrgID: org, AgentID: agent})
		Expect(err).NotTo(HaveOccurred(), "the agent expects a credential, so its runs fail with the cause")
		Expect(row.Failure).To(ContainSubstring("no key source for gateway credentials"))
	})

	Describe("the host patterns of the agent environment spec (ADR 0129, #616)", func() {
		envRoutes := func(agent pgtype.UUID) []route.Route {
			GinkgoHelper()
			var out []route.Route
			for _, rt := range mg.last().EgressRoutes {
				if rt.Agent == execution.UUIDString(agent.Bytes) && strings.Contains(rt.Name, "/env-") {
					out = append(out, rt)
				}
			}
			return out
		}
		entry := func(ctx SpecContext, org, agent pgtype.UUID, state, value string) {
			GinkgoHelper()
			_, err := q.InsertAgentEnvironmentEntry(ctx, store.InsertAgentEnvironmentEntryParams{
				OrgID: org, AgentID: agent, Kind: "network", Source: "request", State: state, Value: []byte(value), Scope: "agent",
			})
			Expect(err).NotTo(HaveOccurred())
		}

		It("serves an active pattern as a route of that agent, with no credential, and nothing for a pending or denied one", func(ctx SpecContext) {
			r := newReconcilerWith(staticRecipient{pub: gk.Public()}, fixedTokens{}, func(c *reconciler.Config) {
				c.EnvironmentCeiling = func() agentenv.Ceiling { return agentenv.Ceiling{UnrestrictedEnabled: true} }
			})
			org, agent := readAgent(ctx)
			entry(ctx, org, agent, "active", `{"host":"*"}`)
			entry(ctx, org, agent, "active", `{"host":"pypi.org"}`)
			entry(ctx, org, agent, "pending", `{"host":"*.pending.example.org"}`)
			entry(ctx, org, agent, "denied", `{"host":"*.denied.example.org"}`)
			Expect(r.ReconcileAll(ctx)).To(Succeed())

			rs := envRoutes(agent)
			Expect(rs).To(HaveLen(2))
			hosts := []string{rs[0].HostPattern + rs[0].Host, rs[1].HostPattern + rs[1].Host}
			Expect(hosts).To(ConsistOf("*", "pypi.org"))
			for _, rt := range rs {
				Expect(rt.Credential).To(BeEmpty())
				Expect(rt.Org).NotTo(BeEmpty())
			}
			By("the agent's forge routes and credential are unchanged")
			Expect(credOf(agent)).To(HaveLen(1))
		})

		It("gives no route for * or a blocked host when the platform ceiling denies it now", func(ctx SpecContext) {
			r := newReconciler(staticRecipient{pub: gk.Public()})
			org, agent := readAgent(ctx)
			entry(ctx, org, agent, "active", `{"host":"*"}`)
			entry(ctx, org, agent, "active", `{"host":"pypi.org"}`)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			rs := envRoutes(agent)
			Expect(rs).To(HaveLen(1))
			Expect(rs[0].Host).To(Equal("pypi.org"))

			By("a block list entry closes a glob that was active")
			r = newReconcilerWith(staticRecipient{pub: gk.Public()}, fixedTokens{}, func(c *reconciler.Config) {
				c.EnvironmentCeiling = func() agentenv.Ceiling {
					return agentenv.Ceiling{UnrestrictedEnabled: true, Blocked: []string{"pypi.org"}}
				}
			})
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			hosts, blocks := []string{}, []string{}
			for _, rt := range envRoutes(agent) {
				if rt.Block {
					blocks = append(blocks, rt.Host+rt.HostPattern)
					continue
				}
				hosts = append(hosts, rt.Host+rt.HostPattern)
			}
			Expect(hosts).To(ConsistOf("*"), "the blocked exact host has no allow route")
			Expect(blocks).To(ConsistOf("pypi.org"), "and a block route that refuses it before *")
		})

		It("closes the patterns, and only them, on a row the policy never saw", func(ctx SpecContext) {
			r := newReconciler(staticRecipient{pub: gk.Public()})
			org, agent := readAgent(ctx)
			entry(ctx, org, agent, "active", `{"host":"pypi.org"}`)
			entry(ctx, org, agent, "active", `{"host":"169.254.169.254"}`)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(envRoutes(agent)).To(BeEmpty())
			Expect(credOf(agent)).To(HaveLen(1))
		})

		It("drops the patterns when the agent's level is off", func(ctx SpecContext) {
			r := newReconciler(staticRecipient{pub: gk.Public()})
			org, agent := readAgent(ctx)
			entry(ctx, org, agent, "active", `{"host":"pypi.org"}`)
			_, err := q.SetAgentEnvironmentLevel(ctx, store.SetAgentEnvironmentLevelParams{OrgID: org, ID: agent, Level: "off"})
			Expect(err).NotTo(HaveOccurred())
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(envRoutes(agent)).To(BeEmpty())
		})
	})

	Describe("the record that koinon-agentd waits on before the harness starts (#1086 part C2)", func() {
		forgeRow := func(ctx SpecContext, org, agent pgtype.UUID) (store.GetGatewayAgentForgeRow, error) {
			return q.GetGatewayAgentForge(ctx, store.GetGatewayAgentForgeParams{OrgID: org, AgentID: agent})
		}

		It("records the revision that holds the credential; an archived agent has no row", func(ctx SpecContext) {
			r := newReconciler(staticRecipient{pub: gk.Public()})
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Expect(credOf(agent)).To(HaveLen(1))
			row, err := forgeRow(ctx, org, agent)
			Expect(err).NotTo(HaveOccurred())
			latest, err := staterev.Latest(ctx, pool)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.StateRevision.Valid).To(BeTrue())
			Expect(row.StateRevision.Int64).To(BeNumerically("<=", latest.Revision))
			Expect(row.Failure).To(BeEmpty())

			_, err = q.ArchiveAgent(ctx, store.ArchiveAgentParams{OrgID: org, ID: agent})
			Expect(err).NotTo(HaveOccurred())
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			_, err = forgeRow(ctx, org, agent)
			Expect(err).To(MatchError(pgx.ErrNoRows), "an agent that expects no credential has no row")
		})

		It("is not served while no koinon-gateway copy is live, however much time passes (ADR 0132)", Label(ownGatewayCopies), func(ctx SpecContext) {
			clock := time.Now()
			r := newReconcilerWith(staticRecipient{pub: gk.Public()}, fixedTokens{}, func(c *reconciler.Config) {
				c.Now = func() time.Time { return clock }
			})
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			row, err := forgeRow(ctx, org, agent)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.StateRevision.Valid).To(BeTrue())
			Expect(row.ServedAt.Valid).To(BeFalse(), "no copy serves the credential")

			clock = clock.Add(10 * time.Minute)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			row, err = forgeRow(ctx, org, agent)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.ServedAt.Valid).To(BeFalse(), "time alone never serves it")
		})

		It("is served within 2 s once the live copy acks, on a frozen clock", func(ctx SpecContext) {
			frozen := time.Now()
			r := newReconcilerWith(staticRecipient{pub: gk.Public()}, fixedTokens{}, func(c *reconciler.Config) {
				c.Now = func() time.Time { return frozen }
			})
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(r.ReconcileAll(ctx)).To(Succeed())
				row, err := forgeRow(ctx, org, agent)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(row.ServedAt.Valid).To(BeTrue())
			}).WithTimeout(racescale.D(2 * time.Second)).WithPolling(50 * time.Millisecond).Should(Succeed())
		})

		It("writes no row for an agent without a forge read grant, so its runs start at once", func(ctx SpecContext) {
			r := newReconciler(staticRecipient{pub: gk.Public()})
			org, user := newOrg(ctx)
			a := newAgent(ctx, org, user)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			_, err := forgeRow(ctx, org, a.ID)
			Expect(err).To(MatchError(pgx.ErrNoRows))
		})

		It("writes no row when the install has no egress listener: git then uses the driver's own rule", func(ctx SpecContext) {
			r := newReconcilerWith(staticRecipient{pub: gk.Public()}, fixedTokens{}, func(c *reconciler.Config) { c.Egress = nil })
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			_, err := forgeRow(ctx, org, agent)
			Expect(err).To(MatchError(pgx.ErrNoRows))
		})

		It("records why the reconciler cannot make the credential, and never the token", func(ctx SpecContext) {
			r := newReconcilerWith(staticRecipient{pub: gk.Public()}, failingTokens{})
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed(), "the failed mint is recorded in the row, not returned by the pass")
			Expect(credOf(agent)).To(BeEmpty(), "the forge routes fail closed")
			row, err := forgeRow(ctx, org, agent)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.Failure).To(ContainSubstring("mint the code-host token"))
			Expect(row.Failure).To(ContainSubstring("koinon_test_installation_suspended"))
			Expect(row.StateRevision.Valid).To(BeFalse())
			Expect(row.ServedAt.Valid).To(BeFalse())
		})

		It("keeps the actor wait when the live copies of the model half are all new or lagging (#1610 slice 1c)", Label(ownGatewayCopies), func(ctx SpecContext) {
			const copyMCP, copyModel = "koinon-gateway-test/boot-half-mcp", "koinon-gateway-test/boot-half-model"
			pub, err := staterev.Publisher{DB: pool}.Publish(ctx, gateway.State{})
			Expect(err).NotTo(HaveOccurred())
			rev := pub.Revision
			for _, c := range []string{copyMCP, copyModel} {
				DeferCleanup(func() { _ = staterev.ForgetCopy(context.Background(), pool, c, "") })
			}
			report := func(in staterev.ReportInput) {
				GinkgoHelper()
				_, _, err := staterev.Report(ctx, pool, in)
				Expect(err).NotTo(HaveOccurred())
			}
			// One MCP-only copy that acked the revision, and one model-only copy that acked nothing yet.
			report(staterev.ReportInput{CopyID: copyMCP, ServesMCP: true, ServesModel: false, Applied: map[gwv1.Half]int64{gwv1.Half_HALF_MCP: rev}})
			report(staterev.ReportInput{CopyID: copyModel, ServesMCP: false, ServesModel: true})
			r := newReconciler(staticRecipient{pub: gk.Public()})
			Expect(r.ActorAckedForTest(ctx, rev)).To(BeFalse(), "a model copy exists, serves the model half and has not acked it: the actor is not served")

			report(staterev.ReportInput{CopyID: copyModel, ServesMCP: false, ServesModel: true, Applied: map[gwv1.Half]int64{gwv1.Half_HALF_MODEL: rev}})
			Expect(r.ActorAckedForTest(ctx, rev)).To(BeTrue())
		})

		It("is served only when every live copy acked the revision: one copy of two lags", func(ctx SpecContext) {
			const copyA, copyB = "koinon-gateway-test/boot-forge-a", "koinon-gateway-test/boot-forge-b"
			// Both copies must have acked an older revision, or they are new copies that the served set leaves out
			// until their first ack (#1610 slice 1c): a revision must exist before keepCopyLive syncs them.
			_, err := staterev.Publisher{DB: pool}.Publish(ctx, gateway.State{})
			Expect(err).NotTo(HaveOccurred())
			for _, c := range []string{copyA, copyB} {
				keepCopyLive(c, "test-stream", true)
				DeferCleanup(func() { _ = staterev.ForgetCopy(context.Background(), pool, c, "test-stream") })
			}
			r := newReconciler(staticRecipient{pub: gk.Public()})
			org, agent := readAgent(ctx)
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			row, err := forgeRow(ctx, org, agent)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.StateRevision.Valid).To(BeTrue())
			Expect(row.ServedAt.Valid).To(BeFalse(), "no copy acked")

			rev := row.StateRevision.Int64
			Expect(staterev.Ack(ctx, pool, copyA, rev, gwv1.Half_HALF_MCP)).To(Succeed())
			Expect(staterev.Ack(ctx, pool, copyB, rev, gwv1.Half_HALF_MODEL)).To(Succeed())
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			row, err = forgeRow(ctx, org, agent)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.ServedAt.Valid).To(BeFalse(), "copy B acked only the model half")

			Expect(staterev.Ack(ctx, pool, copyB, rev, gwv1.Half_HALF_MCP)).To(Succeed())
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			row, err = forgeRow(ctx, org, agent)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.ServedAt.Valid).To(BeFalse(), "copy A serves both halves and acked only the MCP half: the model half is its own ack (#1610 slice 1c)")

			Expect(staterev.Ack(ctx, pool, copyA, rev, gwv1.Half_HALF_MODEL)).To(Succeed())
			Expect(r.ReconcileAll(ctx)).To(Succeed())
			row, err = forgeRow(ctx, org, agent)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.ServedAt.Valid).To(BeTrue())
			Expect(row.StateRevision.Int64).To(Equal(rev), "the revision that first held the credential stays")
		})
	})
})

// newCodeHostConnection stores a GitHub connection of org; site adds its fields (baseUrl, caBundle) to the
// connection's config.
func newCodeHostConnection(ctx context.Context, org, user pgtype.UUID, site map[string]any) pgtype.UUID {
	GinkgoHelper()
	id := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	envelope, err := connections.SealFields(ring, org, id, map[string][]byte{connections.GitHubPrivateKeyField: []byte("unused")})
	Expect(err).NotTo(HaveOccurred())
	fields := map[string]any{"appId": 1, "installationId": 2}
	maps.Copy(fields, site)
	config, err := json.Marshal(fields)
	Expect(err).NotTo(HaveOccurred())
	conn, err := q.CreateConnectionWithEnvelope(ctx, store.CreateConnectionWithEnvelopeParams{
		OrgID: org, ID: id, Connector: "github", DisplayName: "github", Config: config,
		SecretEnvelope: envelope, Source: store.ConfigSourceUi, CreatedBy: user,
	})
	Expect(err).NotTo(HaveOccurred())
	return conn.ID
}

// bindRead activates a new version of agent with a repo.read grant on conn for repos: the code-host binding of
// the agent changes.
func bindRead(ctx context.Context, org, user, agent, conn pgtype.UUID, repos ...string) {
	GinkgoHelper()
	raw, err := agentconfig.Config{
		Instructions: "help",
		Grants:       []templates.Grant{{Connector: "github", Scopes: []string{"repo.read"}, Preset: templates.PresetStandard}},
		Bindings:     []agentconfig.Binding{{Connector: "github", ConnectionID: uuidOf(conn), Targets: repos}},
	}.Marshal()
	Expect(err).NotTo(HaveOccurred())
	version, err := q.CreateAgentVersion(ctx, store.CreateAgentVersionParams{OrgID: org, AgentID: agent, Config: raw, CreatedBy: user})
	Expect(err).NotTo(HaveOccurred())
	_, err = q.ActivateAgent(ctx, store.ActivateAgentParams{OrgID: org, ID: agent, VersionID: version.ID, ActivatedBy: user})
	Expect(err).NotTo(HaveOccurred())
}

// faultyTokens is a code-host token minter whose mint fails while fail is set. Each token it mints names its
// scope and expires at expires.
type faultyTokens struct {
	fail    *atomic.Bool
	expires time.Time
}

func (t faultyTokens) ReadToken(_ context.Context, _ store.Connection, scope codehost.Scope) (codehost.Token, error) {
	if t.fail.Load() {
		return codehost.Token{}, errors.New("koinon_test_mint_unavailable")
	}
	return codehost.NewToken("koinon_test_not-a-real-token-"+strings.Join(scope.Repositories, "+"), t.expires, scope.Repositories), nil
}

// failingTokens is a code-host token minter that always fails, as GitHub does for a suspended installation.
type failingTokens struct{}

func (failingTokens) ReadToken(context.Context, store.Connection, codehost.Scope) (codehost.Token, error) {
	return codehost.Token{}, errors.New("koinon_test_installation_suspended")
}
