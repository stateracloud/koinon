// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/faketls"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/mcpcredfile"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpservers/mcpserverstest"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/reconciler"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/fakebackend"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/pricing"
)

// Remote MCP servers (plan item MC1): the reconciler renders each org's servers as gateway targets
// visible to that org only, delivers their credentials as files, and grants each agent the tools of
// the servers it is allowed by tier.
var _ = Describe("Org MCP servers", func() {
	const secretName = "koinon-gateway-providers"
	var (
		mg   *fakeModelGateway
		kube *fake.Clientset
		r    *reconciler.Reconciler
		svc  *mcpservers.Service
		org  pgtype.UUID
		user pgtype.UUID
		slug string
		// gone holds the hosts that the reconciler's resolver answers with NXDOMAIN (#1594). The service that saves a
		// server keeps testPolicy, so a spec can save a server and then let its name stop resolving.
		gone map[string]bool
		// rcpt is the gateway key the service seals each credential to (envelope v2, ADR 0097 decision 12). The
		// reconciler never gets it.
		rcpt mcpserverstest.Recipient
	)

	BeforeEach(func(ctx SpecContext) {
		gone = map[string]bool{}
		policy := testPolicy
		policy.Resolver = func(ctx context.Context, host string) ([]netip.Addr, error) {
			if gone[host] {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}
			return testPolicy.Resolver(ctx, host)
		}
		osg := fakebackend.New()
		mg = &fakeModelGateway{}
		kube = fake.NewClientset()
		rcpt = mcpserverstest.NewRecipient(ctx, pool)
		svc = mcpservers.New(pool, nil).WithURLPolicy(testPolicy).WithRecipient(rcpt)
		var err error
		r, err = reconciler.New(pool, osg, mg, reconciler.KubeSecrets{Client: kube, Namespace: namespace}, reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080},
			Keys:           ring,
			ProviderKeys:   reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: secretName},
			ProviderKeyDir: "/secrets/providers", URLPolicy: policy,
			MCPAskURL: "http://koinon-api-tools.koinon.svc:8081/mcp-ask",
			Harnesses: map[string]reconciler.Harness{
				harness.OpenCode: {Image: image},
			},
			Logger: slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		org, user = newOrg(ctx)
		Expect(pool.QueryRow(ctx, `SELECT slug FROM orgs WHERE id = $1`, org).Scan(&slug)).To(Succeed())
	})

	// server adds a server with tools in the given tiers.
	server := func(ctx SpecContext, org pgtype.UUID, name, secret string, tiers map[string]string) mcpservers.Server {
		GinkgoHelper()
		actor := audit.System("koinon-test:spec")
		s, err := svc.Create(ctx, org, actor, user, mcpservers.Input{
			Name: name, URL: "https://mcp.example.com/" + name, CredentialHeader: "X-Api-Key", CredentialValue: secret,
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { _ = svc.Delete(ctx, org, audit.System("koinon-test:spec"), s.ID) })
		var listed []mcpservers.ListedTool
		for tool := range tiers {
			listed = append(listed, mcpservers.ListedTool{Name: tool, Description: tool, InputSchema: json.RawMessage(`{"type":"object"}`)})
		}
		var id pgtype.UUID
		Expect(id.Scan(s.ID)).To(Succeed())
		_, err = svc.SyncTools(ctx, org, id, listed)
		Expect(err).NotTo(HaveOccurred())
		for tool, tier := range tiers {
			_, err := svc.SetTier(ctx, org, actor, s.ID, tool, tier, mcpserverstest.PinOf(ctx, svc, org, s.ID, tool))
			Expect(err).NotTo(HaveOccurred())
		}
		return s
	}
	allow := func(ctx SpecContext, agent store.Agent, srv mcpservers.Server, tools []string) {
		GinkgoHelper()
		var sid pgtype.UUID
		Expect(sid.Scan(srv.ID)).To(Succeed())
		Expect(q.InsertAgentMCPServer(ctx, store.InsertAgentMCPServerParams{OrgID: agent.OrgID, AgentID: agent.ID, ServerID: sid, Tools: tools})).To(Succeed())
	}
	targetOf := func(st gateway.State, name string) (gateway.MCPTarget, bool) {
		for _, t := range st.MCP {
			if t.Name == name {
				return t, true
			}
		}
		return gateway.MCPTarget{}, false
	}
	ref := func(slug string, a store.Agent) gateway.AgentRef {
		return gateway.AgentRef{Org: slug, Name: a.ID.String()}
	}

	// storedCredential reads a server's stored credential, as the database holds it.
	storedCredential := func(ctx SpecContext, org pgtype.UUID, id string) []byte {
		GinkgoHelper()
		var stored []byte
		Expect(pool.QueryRow(ctx, `SELECT credential FROM mcp_servers WHERE org_id = $1 AND id = $2::uuid`, org, id).Scan(&stored)).To(Succeed())
		return stored
	}
	orgText := func(ctx SpecContext, org pgtype.UUID) string {
		GinkgoHelper()
		var t string
		Expect(pool.QueryRow(ctx, `SELECT $1::uuid::text`, org).Scan(&t)).To(Succeed())
		return t
	}

	It("copies a v2 credential as ciphertext and never opens it: no gateway key, no plaintext in the Secret, the target or the log (ADR 0097 decision 12, spec 2)", func(ctx SpecContext) {
		const plaintext = "koinon_test_not-a-real-token-v2"
		s := server(ctx, org, "sealed", plaintext, map[string]string{"read": "auto"})
		var sid pgtype.UUID
		Expect(sid.Scan(s.ID)).To(Succeed())
		stored := storedCredential(ctx, org, s.ID)
		Expect(stored).NotTo(ContainSubstring(plaintext))
		Expect(secretstore.EnvelopeFormat(stored)).To(Equal(secretstore.FormatV2))

		// The reconciler's keyring is the ordinary KEK ring: it holds no gateway key, so it could not open the value.
		var log lockedBuffer
		osg := fakebackend.New()
		rr, err := reconciler.New(pool, osg, mg, reconciler.KubeSecrets{Client: kube, Namespace: namespace}, reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080},
			Keys:           ring,
			ProviderKeys:   reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: secretName},
			ProviderKeyDir: "/secrets/providers", URLPolicy: testPolicy,
			Harnesses: map[string]reconciler.Harness{
				harness.OpenCode: {Image: image},
			},
			Logger: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(rr.ReconcileAll(ctx)).To(Succeed())

		st := mg.last()
		t, ok := targetOf(st, slug+"-sealed")
		Expect(ok).To(BeTrue())
		Expect(t.Org).To(Equal(slug))
		Expect(t.URL).To(Equal("https://mcp.example.com/sealed"))
		Expect(t.CredentialHeader).To(Equal("X-Api-Key"))
		Expect(t.CredentialFile).To(HavePrefix("/secrets/providers/mcpv2-" + orgText(ctx, org) + "-" + s.ID + "-"))
		sec, err := kube.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		file := strings.TrimPrefix(t.CredentialFile, "/secrets/providers/")
		Expect(sec.Data[file]).To(Equal(stored), "the Secret holds the database bytes")
		Expect(rcpt.Open(org, sid, sec.Data[file])).To(Equal(plaintext), "only the gateway key opens the file")
		for k, v := range sec.Data {
			Expect(string(v)).NotTo(ContainSubstring(plaintext), k)
		}
		Expect(fmt.Sprintf("%+v", st)).NotTo(ContainSubstring(plaintext))
		Expect(log.String()).NotTo(ContainSubstring(plaintext))
	})

	// ADR 0097 12.5 step 3 (slice 5): the reconciler has no path that opens an MCP credential. A v1 value left from
	// before the move is not served, and the reason names the command that moves it.
	It("does not serve a v1 credential from before the move: it opens nothing, writes no file, and names keys seal-mcp", func(ctx SpecContext) {
		const plaintext = "koinon_test_not-a-real-token-v1"
		old := server(ctx, org, "old", "koinon_test_not-a-real-token-xx", map[string]string{"read": "auto"})
		server(ctx, org, "good", "koinon_test_not-a-real-token-v2", map[string]string{"read": "auto"})
		var oid pgtype.UUID
		Expect(oid.Scan(old.ID)).To(Succeed())
		mcpserverstest.StoreV1(ctx, pool, ring, org, oid, plaintext)

		err := r.ReconcileAll(ctx)
		Expect(err).To(MatchError(ContainSubstring(slug + "/old not served")))
		Expect(err).To(MatchError(ContainSubstring("keys seal-mcp")))
		_, ok := targetOf(mg.last(), slug+"-old")
		Expect(ok).To(BeFalse(), "a v1 credential is never served")
		_, ok = targetOf(mg.last(), slug+"-good")
		Expect(ok).To(BeTrue(), "the other servers are served")

		sec, err := kube.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		for k, v := range sec.Data {
			Expect(string(v)).NotTo(ContainSubstring(plaintext), k)
			Expect(k).NotTo(ContainSubstring(old.ID), "no file of any kind for the v1 server")
			Expect(mcpcredfile.IsLegacyPlain(k)).To(BeFalse(), "no plaintext file: %s", k)
		}
		Expect(fmt.Sprintf("%+v", mg.last())).NotTo(ContainSubstring(plaintext))

		var reason *string
		Expect(pool.QueryRow(ctx, `SELECT health_reason FROM mcp_servers WHERE id = $1`, old.ID).Scan(&reason)).To(Succeed())
		Expect(reason).NotTo(BeNil())
		Expect(*reason).To(And(HavePrefix(mcpservers.NotServedPrefix), ContainSubstring("envelope v1"), ContainSubstring("keys seal-mcp")))
	})

	// An install upgraded from a release before slice 5 can hold plaintext credential files ("mcp-...") in either
	// Secret, for example when a refused server kept the ordinary prune back. The reconciler removes them once the
	// gateway copies acked a revision of this release, even in a pass with errors: no plaintext stays in etcd.
	It("removes the plaintext credential files of an earlier release from both Secrets, even in a pass that refuses a server", func(ctx SpecContext) {
		const mcpSecret = "koinon-gateway-mcp-keys"
		const legacy = "koinon_test_not-a-real-token-legacy"
		lost := server(ctx, org, "lost", "", map[string]string{"read": "auto"})
		s := server(ctx, org, "wiki", "koinon_test_not-a-real-token-v2", map[string]string{"read": "auto"})
		for _, name := range []string{secretName, mcpSecret} {
			_, err := kube.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"koinon.dev/managed-by": "koinon-reconciler"}},
				Data: map[string][]byte{
					"mcp-" + s.ID + "-0a1b2c3d": []byte(legacy), "mcp-" + lost.ID + "-0a1b2c3d": []byte(legacy),
					// A stale file of this release's kind: the ordinary prune removes it, and a pass with errors keeps it.
					"mcpv2-stale-00000000": []byte("{}"),
				},
			}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		rr, err := reconciler.New(pool, fakebackend.New(), mg, reconciler.KubeSecrets{Client: kube, Namespace: namespace}, reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080}, Keys: ring,
			ProviderKeys:   reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: secretName},
			ProviderKeyDir: "/secrets/providers",
			MCPKeys:        reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: mcpSecret},
			MCPKeyDir:      "/secrets/mcp", URLPolicy: testPolicy, Logger: slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `UPDATE mcp_servers SET url = 'http://127.0.0.1:9/mcp' WHERE id = $1`, lost.ID)
		Expect(err).NotTo(HaveOccurred())

		Expect(rr.ReconcileAll(ctx)).To(MatchError(ContainSubstring(slug + "/lost not served")))

		for _, name := range []string{secretName, mcpSecret} {
			sec, err := kube.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			for k, v := range sec.Data {
				Expect(mcpcredfile.IsLegacyPlain(k)).To(BeFalse(), "%s still holds the plaintext file %s", name, k)
				Expect(string(v)).NotTo(ContainSubstring(legacy), "%s/%s", name, k)
			}
			Expect(sec.Data).To(HaveKey("mcpv2-stale-00000000"), "the pass has an error, so the ordinary prune of %s waits", name)
		}
		t, ok := targetOf(mg.last(), slug+"-wiki")
		Expect(ok).To(BeTrue())
		Expect(t.CredentialFile).To(HavePrefix("/secrets/mcp/mcpv2-"))
	})

	// A clean sweep is no promise that none comes back: the in-flight Put of an old leader can land after it. Each
	// acked pass that finds one removes it, so the file is gone by the next acked pass. A refused server holds the
	// ordinary prune back, so only that removal can take it.
	It("removes a plaintext credential file that comes back after a clean sweep, on the next acked pass", func(ctx SpecContext) {
		const mcpSecret = "koinon-gateway-mcp-keys"
		const legacy = "koinon_test_not-a-real-token-legacy"
		lost := server(ctx, org, "lost", "", map[string]string{"read": "auto"})
		s := server(ctx, org, "wiki", "koinon_test_not-a-real-token-v2", map[string]string{"read": "auto"})
		file := "mcp-" + s.ID + "-0a1b2c3d"
		rr, err := reconciler.New(pool, fakebackend.New(), mg, reconciler.KubeSecrets{Client: kube, Namespace: namespace}, reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080}, Keys: ring,
			ProviderKeys:   reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: secretName},
			ProviderKeyDir: "/secrets/providers",
			MCPKeys:        reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: mcpSecret},
			MCPKeyDir:      "/secrets/mcp", URLPolicy: testPolicy, Logger: slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `UPDATE mcp_servers SET url = 'http://127.0.0.1:9/mcp' WHERE id = $1`, lost.ID)
		Expect(err).NotTo(HaveOccurred())
		// The first pass writes the MCP Secret and finds no plaintext file: a clean sweep.
		Expect(rr.ReconcileAll(ctx)).To(MatchError(ContainSubstring(slug + "/lost not served")))

		// An old leader's Put lands after it, in both Secrets.
		for _, name := range []string{secretName, mcpSecret} {
			sec, err := kube.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				sec, err = kube.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"koinon.dev/managed-by": "koinon-reconciler"}},
				}, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
			}
			if sec.Data == nil {
				sec.Data = map[string][]byte{}
			}
			sec.Data[file] = []byte(legacy)
			_, err = kube.CoreV1().Secrets(namespace).Update(ctx, sec, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}

		Expect(rr.ReconcileAll(ctx)).To(MatchError(ContainSubstring(slug + "/lost not served")))
		for _, name := range []string{secretName, mcpSecret} {
			sec, err := kube.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(sec.Data).NotTo(HaveKey(file), "%s still holds the plaintext file", name)
		}
	})

	It("keeps the plaintext credential files of an earlier release while a gateway copy has not acked the revision", func(ctx SpecContext) {
		const mcpSecret = "koinon-gateway-mcp-keys"
		const legacy = "koinon_test_not-a-real-token-legacy"
		s := server(ctx, org, "wiki", "koinon_test_not-a-real-token-v2", map[string]string{"read": "auto"})
		file := "mcp-" + s.ID + "-0a1b2c3d"
		for _, name := range []string{secretName, mcpSecret} {
			_, err := kube.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"koinon.dev/managed-by": "koinon-reconciler"}},
				Data:       map[string][]byte{file: []byte(legacy)},
			}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		rr, err := reconciler.New(pool, fakebackend.New(), mg, reconciler.KubeSecrets{Client: kube, Namespace: namespace}, reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080}, Keys: ring,
			ProviderKeys:   reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: secretName},
			ProviderKeyDir: "/secrets/providers",
			MCPKeys:        reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: mcpSecret},
			MCPKeyDir:      "/secrets/mcp", URLPolicy: testPolicy, Logger: slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		// A live gateway copy that acks nothing the pass stores: it may still read the old file.
		keepCopyLive("legacy-plain-"+s.ID, "s1", true)

		_ = rr.ReconcileAll(ctx)
		for _, name := range []string{secretName, mcpSecret} {
			sec, err := kube.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(sec.Data).To(HaveKey(file), "%s: the revision is not acked, so the old file stays", name)
		}
	})

	It("writes MCP credentials to their own Secret, away from the provider keys, when one is configured (#278 S4b)", func(ctx SpecContext) {
		const mcpSecret = "koinon-gateway-mcp-keys"
		osg := fakebackend.New()
		rr, err := reconciler.New(pool, osg, mg, reconciler.KubeSecrets{Client: kube, Namespace: namespace}, reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080}, Keys: ring,
			ProviderKeys:   reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: secretName},
			ProviderKeyDir: "/secrets/providers",
			MCPKeys:        reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: mcpSecret},
			MCPKeyDir:      "/secrets/mcp", URLPolicy: testPolicy, Logger: slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		s := server(ctx, org, "wiki", "koinon_test_not-a-real-token", map[string]string{"read": "auto"})
		// An install from before the split: the provider keys Secret still holds an MCP file.
		_, err = kube.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace, Labels: map[string]string{"koinon.dev/managed-by": "koinon-reconciler"}},
			Data:       map[string][]byte{"mcp-legacy-00000000": []byte("koinon_test_not-a-real-token")},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		Expect(rr.ReconcileAll(ctx)).To(Succeed())

		t, ok := targetOf(mg.last(), slug+"-wiki")
		Expect(ok).To(BeTrue())
		Expect(t.CredentialFile).To(HavePrefix("/secrets/mcp/mcpv2-" + orgText(ctx, org) + "-" + s.ID + "-"))
		file := strings.TrimPrefix(t.CredentialFile, "/secrets/mcp/")
		mcpSec, err := kube.CoreV1().Secrets(namespace).Get(ctx, mcpSecret, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(mcpSec.Data[file]).To(Equal(storedCredential(ctx, org, s.ID)), "the MCP Secret holds the sealed envelope")
		prov, err := kube.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(prov.Data).NotTo(HaveKey(file), "the provider keys Secret holds no MCP credential")
		Expect(prov.Data).NotTo(HaveKey("mcp-legacy-00000000"), "the pass removes the legacy MCP file from the provider keys Secret")
	})

	It("sends the progressive tool surface of an agent to the gateway, and a change at the next pass (#1920)", func(ctx SpecContext) {
		s := server(ctx, org, "wiki", "", map[string]string{"read": "auto"})
		a := newAgent(ctx, org, user)
		b := newAgent(ctx, org, user)
		allow(ctx, a, s, nil)
		allow(ctx, b, s, nil)
		_, err := q.SetAgentToolSurface(ctx, store.SetAgentToolSurfaceParams{OrgID: org, ID: a.ID, ToolSurface: "progressive"})
		Expect(err).NotTo(HaveOccurred())

		Expect(r.ReconcileAll(ctx)).To(Succeed())
		Expect(mg.last().Progressive).To(Equal(map[gateway.AgentRef]bool{ref(slug, a): true}))

		_, err = q.SetAgentToolSurface(ctx, store.SetAgentToolSurfaceParams{OrgID: org, ID: a.ID, ToolSurface: "full"})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		Expect(mg.last().Progressive).To(BeEmpty())
	})

	It("grants an agent the auto tools directly, the ask tools through the approval proxy, and no never tools", func(ctx SpecContext) {
		s := server(ctx, org, "wiki", "", map[string]string{"read": "auto", "list": "auto", "write": "ask", "drop": "never"})
		a := newAgent(ctx, org, user)
		b := newAgent(ctx, org, user)
		allow(ctx, a, s, nil)
		allow(ctx, b, s, []string{"read", "write"})

		Expect(r.ReconcileAll(ctx)).To(Succeed())

		st := mg.last()
		Expect(st.Tools[ref(slug, a)]).To(ConsistOf(
			gateway.ToolGrant{Target: slug + "-wiki", Tools: []string{"list", "read"}},
			gateway.ToolGrant{Target: slug + "-wiki-ask", Tools: []string{"get_approval_status", "write"}},
		))
		Expect(st.Tools[ref(slug, b)]).To(ConsistOf(
			gateway.ToolGrant{Target: slug + "-wiki", Tools: []string{"read"}},
			gateway.ToolGrant{Target: slug + "-wiki-ask", Tools: []string{"get_approval_status", "write"}},
		))
		ask, ok := targetOf(st, slug+"-wiki-ask")
		Expect(ok).To(BeTrue())
		Expect(ask.URL).To(Equal("http://koinon-api-tools.koinon.svc:8081/mcp-ask/wiki"))
		Expect(ask.Org).To(Equal(slug))

		By("an agent without an allowance sees nothing, and neither does another org's agent")
		c := newAgent(ctx, org, user)
		otherOrg, otherUser := newOrg(ctx)
		other := newAgent(ctx, otherOrg, otherUser)
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		st = mg.last()
		Expect(st.Tools).NotTo(HaveKey(ref(slug, c)))
		for ag := range st.Tools {
			if ag.Name == other.ID.String() {
				Fail("another org's agent got tools")
			}
		}
	})

	It("keeps an unhealthy server's target but withdraws its tools, and restores them on recovery", func(ctx SpecContext) {
		s := server(ctx, org, "wiki", "", map[string]string{"read": "auto"})
		var sid pgtype.UUID
		Expect(sid.Scan(s.ID)).To(Succeed())
		a := newAgent(ctx, org, user)
		allow(ctx, a, s, nil)
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		Expect(mg.last().Tools).To(HaveKey(ref(slug, a)))

		for range mcpservers.FailureThreshold {
			_, _, err := svc.RecordProbe(ctx, org, sid, false, "connection refused", false)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		st := mg.last()
		Expect(st.Tools).NotTo(HaveKey(ref(slug, a)))
		_, ok := targetOf(st, slug+"-wiki")
		Expect(ok).To(BeTrue(), "the target stays so the prober can see it recover")

		_, _, err := svc.RecordProbe(ctx, org, sid, true, "", true)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		Expect(mg.last().Tools).To(HaveKey(ref(slug, a)))
	})

	It("gives each served server a probe key that lists its tools and nothing else", func(ctx SpecContext) {
		server(ctx, org, "wiki", "", map[string]string{"read": "auto"})
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		st := mg.last()
		probe := gateway.AgentRef{Org: slug, Name: "mcp-probe-wiki"}
		Expect(st.Tools[probe]).To(Equal([]gateway.ToolGrant{{Target: slug + "-wiki", All: true}}))
		var found bool
		for _, k := range st.Keys {
			found = found || k.Agent == probe
		}
		Expect(found).To(BeTrue())
		Expect(st.Validate()).To(Succeed())
	})

	Describe("the prober", func() {
		// fakeGatewayServer answers like the gateway for one target: tools prefixed with the target's
		// name. A spec changes a tool's text with srv.AddTool.
		fakeGatewayServer := func(target string, tools ...string) (host string, port int, stop func(), srv *mcp.Server) {
			srv = mcp.NewServer(&mcp.Implementation{Name: "fake-gateway", Version: "0"}, nil)
			for _, t := range tools {
				srv.AddTool(&mcp.Tool{
					Name: target + "_" + t, Description: "does " + t, InputSchema: json.RawMessage(`{"type":"object"}`),
					Annotations: &mcp.ToolAnnotations{ReadOnlyHint: t == "read"},
				},
					func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{}, nil
					})
			}
			h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{DisableLocalhostProtection: true})
			ts := httptest.NewServer(h)
			u, _ := url.Parse(ts.URL)
			p, _ := strconv.Atoi(u.Port())
			return u.Hostname(), p, func() { ts.CloseClientConnections(); go ts.Close() }, srv
		}
		fakeGateway := func(target string, tools ...string) (host string, port int, stop func()) {
			host, port, stop, _ = fakeGatewayServer(target, tools...)
			return host, port, stop
		}
		probing := func(ctx SpecContext, host string, port int, opts ...func(*reconciler.Config)) *reconciler.Reconciler {
			osg := fakebackend.New()
			cfg := reconciler.Config{
				KeepWarmPerOrg: 2,
				Prices:         prices.NewResolver(pricing.Embedded()),
				Gateway:        reconciler.Endpoint{Host: host, Port: uint32(port)}, Keys: ring,
				ProviderKeys:   reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: secretName},
				ProviderKeyDir: "/secrets/providers", URLPolicy: testPolicy, Logger: slog.New(slog.DiscardHandler),
			}
			for _, o := range opts {
				o(&cfg)
			}
			rr, err := reconciler.New(pool, osg, mg, reconciler.KubeSecrets{Client: kube, Namespace: namespace}, cfg)
			Expect(err).NotTo(HaveOccurred())
			return rr
		}
		tiers := func(ctx SpecContext, s mcpservers.Server) map[string]mcpservers.Tool {
			GinkgoHelper()
			ts, err := svc.Tools(ctx, org, s.ID)
			Expect(err).NotTo(HaveOccurred())
			out := map[string]mcpservers.Tool{}
			for _, t := range ts {
				out[t.Name] = t
			}
			return out
		}

		Context("with koinon-gateway copies that ack the State revision (#1260)", func() {
			// keyedGateway answers 401 until a copy has the probe key (srv.keyed), as koinon-gateway does
			// before the State stream brought the key. It counts the requests it refused.
			type keyedGW struct {
				host    string
				port    int
				stop    func()
				keyed   atomic.Bool
				refused atomic.Int64
				seen    atomic.Int64
			}
			newKeyedGW := func(target string, tools ...string) *keyedGW {
				g := &keyedGW{}
				srv := mcp.NewServer(&mcp.Implementation{Name: "fake-gateway", Version: "0"}, nil)
				for _, t := range tools {
					srv.AddTool(&mcp.Tool{Name: target + "_" + t, Description: "does " + t, InputSchema: json.RawMessage(`{"type":"object"}`)},
						func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							return &mcp.CallToolResult{}, nil
						})
				}
				inner := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{DisableLocalhostProtection: true})
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					g.seen.Add(1)
					if !g.keyed.Load() {
						g.refused.Add(1)
						http.Error(w, "unauthorized", http.StatusUnauthorized)
						return
					}
					inner.ServeHTTP(w, r)
				}))
				u, _ := url.Parse(ts.URL)
				g.host = u.Hostname()
				g.port, _ = strconv.Atoi(u.Port())
				g.stop = func() { ts.CloseClientConnections(); go ts.Close() }
				return g
			}
			fast := func(c *reconciler.Config) {
				c.MCPAckPoll = racescale.D(50 * time.Millisecond)
				c.MCPAckWait = racescale.D(20 * time.Second)
			}
			healthOf := func(ctx SpecContext, id string) string {
				GinkgoHelper()
				got, err := svc.Get(ctx, org, id)
				Expect(err).NotTo(HaveOccurred())
				return got.Health
			}
			runProber := func(rr *reconciler.Reconciler) {
				pctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() { defer close(done); rr.RunProber(pctx) }()
				DeferCleanup(func() { cancel(); <-done })
			}

			It("probes a new server only after every live gateway copy acked the MCP half, and records no 401", func(ctx SpecContext) {
				s := server(ctx, org, "wiki", "", nil)
				g := newKeyedGW(slug+"-wiki", "read")
				DeferCleanup(g.stop)
				copies := []string{"koinon-gateway-a/boot1", "koinon-gateway-b/boot1"}
				for _, c := range copies {
					keepCopyLive(c, "test-stream", true)
				}
				DeferCleanup(func() {
					for _, c := range copies {
						_ = staterev.ForgetCopy(context.Background(), pool, c, "test-stream")
					}
				})
				rr := probing(ctx, g.host, g.port, fast)
				runProber(rr)
				Expect(rr.ReconcileAll(ctx)).To(Succeed())
				latest, err := staterev.Latest(ctx, pool)
				Expect(err).NotTo(HaveOccurred())
				Expect(latest).NotTo(BeNil())

				// Copy a acks the MCP half; copy b has not. The gateway is not probed.
				Expect(staterev.Ack(ctx, pool, copies[0], latest.Revision, gwv1.Half_HALF_MCP)).To(Succeed())
				Expect(staterev.Ack(ctx, pool, copies[1], latest.Revision, gwv1.Half_HALF_MODEL)).To(Succeed(), "the model half does not count")
				Consistently(g.seen.Load).WithTimeout(racescale.D(1500 * time.Millisecond)).Should(BeZero())

				// Copy b acks: its key arrived, and the first probe lists the tools.
				g.keyed.Store(true)
				Expect(staterev.Ack(ctx, pool, copies[1], latest.Revision, gwv1.Half_HALF_MCP)).To(Succeed())
				Eventually(func() string { return healthOf(ctx, s.ID) }).WithTimeout(racescale.D(10 * time.Second)).Should(Equal("healthy"))
				Expect(tiers(ctx, s)).To(HaveKey("read"))
				Expect(g.refused.Load()).To(BeZero(), "no probe got a 401, so none was recorded as a failure")
			})

			It("does not probe with a new probe key that no stored revision holds, and records no 401", func(ctx SpecContext) {
				s := server(ctx, org, "wiki", "", nil)
				g := newKeyedGW(slug+"-wiki", "read")
				DeferCleanup(g.stop)
				const copyID = "koinon-gateway-a/boot3"
				keepCopyLive(copyID, "test-stream", true)
				DeferCleanup(func() { _ = staterev.ForgetCopy(context.Background(), pool, copyID, "test-stream") })
				// The copy acked every revision stored so far: only the new probe key is missing.
				if latest, err := staterev.Latest(ctx, pool); err == nil && latest != nil {
					Expect(staterev.Ack(ctx, pool, copyID, latest.Revision, gwv1.Half_HALF_MCP)).To(Succeed())
				}
				failing := &flakyStateDB{DB: pool}
				failing.fail.Store(true)
				m := reconciler.NewMetrics(nil)
				rr := probing(ctx, g.host, g.port, fast, func(c *reconciler.Config) {
					c.StateRevisionDB = failing
					c.Metrics = m // the interval stays long: the probe after the next pass is the queued one, not a tick
				})
				runProber(rr)

				// The pass cannot store the State: no copy gets the probe key, and the pass queues no probe.
				Expect(rr.ReconcileAll(ctx)).To(MatchError(ContainSubstring("store the gateway state revision")))
				Consistently(g.seen.Load).WithTimeout(racescale.D(1500*time.Millisecond)).Should(BeZero(), "the pass does not probe with the key")
				rr.ProbeTickForTest(ctx)
				Expect(g.seen.Load()).To(BeZero(), "the interval probe does not use the key either")

				// The next pass stores the revision that holds the key and queues the held probe again. It
				// waits for the ack of that revision.
				failing.fail.Store(false)
				Expect(rr.ReconcileAll(ctx)).To(Succeed())
				latest, err := staterev.Latest(ctx, pool)
				Expect(err).NotTo(HaveOccurred())
				Consistently(g.seen.Load).WithTimeout(racescale.D(500 * time.Millisecond)).Should(BeZero())
				g.keyed.Store(true)
				Expect(staterev.Ack(ctx, pool, copyID, latest.Revision, gwv1.Half_HALF_MCP)).To(Succeed())
				Eventually(func() string { return healthOf(ctx, s.ID) }).WithTimeout(racescale.D(10 * time.Second)).Should(Equal("healthy"))
				Expect(g.refused.Load()).To(BeZero(), "no probe got a 401, so none was recorded as a failure")
			})

			It("counts and warns about every interval probe held back by a copy that never acks (#1347)", func(ctx SpecContext) {
				server(ctx, org, "wiki", "", nil)
				g := newKeyedGW(slug+"-wiki", "read")
				DeferCleanup(g.stop)
				const copyID = "koinon-gateway-stuck/boot1"
				keepCopyLive(copyID, "test-stream", true)
				DeferCleanup(func() { _ = staterev.ForgetCopy(context.Background(), pool, copyID, "test-stream") })
				m := reconciler.NewMetrics(nil)
				rr := probing(ctx, g.host, g.port, fast, func(c *reconciler.Config) {
					c.MCPProbeInterval = racescale.D(100 * time.Millisecond)
					c.Metrics = m
				})
				runProber(rr)
				Expect(rr.ReconcileAll(ctx)).To(Succeed()) // stores a revision the copy never acks
				Eventually(func() float64 { return testutil.ToFloat64(m.MCPProbesSkipped) }).
					WithTimeout(racescale.D(10 * time.Second)).Should(BeNumerically(">=", 2))
				Expect(g.seen.Load()).To(BeZero(), "a stuck copy gets no probe")
			})

			It("waits the same after a reconciler restart: a second reconciler probes a changed server after the acks", func(ctx SpecContext) {
				s := server(ctx, org, "wiki", "", nil)
				g := newKeyedGW(slug+"-wiki", "read")
				DeferCleanup(g.stop)
				const copyID = "koinon-gateway-a/boot2"
				keepCopyLive(copyID, "test-stream", true)
				DeferCleanup(func() { _ = staterev.ForgetCopy(context.Background(), pool, copyID, "test-stream") })
				// The first reconciler stored the revision and then went away before any probe.
				first := probing(ctx, g.host, g.port, fast)
				Expect(first.ReconcileAll(ctx)).To(Succeed())
				latest, err := staterev.Latest(ctx, pool)
				Expect(err).NotTo(HaveOccurred())
				Expect(latest).NotTo(BeNil())

				// The new reconciler (fresh in-memory state) applies the state again: the revision is the
				// stored one, the copy has not acked it, and the prober holds back.
				second := probing(ctx, g.host, g.port, fast)
				runProber(second)
				Expect(second.ReconcileAll(ctx)).To(Succeed())
				Consistently(g.seen.Load).WithTimeout(racescale.D(1500 * time.Millisecond)).Should(BeZero())

				// The second pass may have stored a newer revision (the state can differ): the probe waits for
				// the newest one, so the copy acks that.
				newest, err := staterev.Latest(ctx, pool)
				Expect(err).NotTo(HaveOccurred())
				Expect(newest.Revision).To(BeNumerically(">=", latest.Revision))
				g.keyed.Store(true)
				Expect(staterev.Ack(ctx, pool, copyID, newest.Revision, gwv1.Half_HALF_MCP)).To(Succeed())
				Eventually(func() string { return healthOf(ctx, s.ID) }).WithTimeout(racescale.D(10 * time.Second)).Should(Equal("healthy"))
				Expect(g.refused.Load()).To(BeZero())
			})

			It("does not wait for a live copy that serves only the model half", func(ctx SpecContext) {
				s := server(ctx, org, "wiki", "", nil)
				g := newKeyedGW(slug+"-wiki", "read")
				g.keyed.Store(true)
				DeferCleanup(g.stop)
				keepCopyLive("model-only/boot1", "test-stream", false)
				DeferCleanup(func() { _ = staterev.ForgetCopy(context.Background(), pool, "model-only/boot1", "test-stream") })
				rr := probing(ctx, g.host, g.port, fast)
				runProber(rr)
				Expect(rr.ReconcileAll(ctx)).To(Succeed())
				Eventually(func() string { return healthOf(ctx, s.ID) }).WithTimeout(racescale.D(10 * time.Second)).Should(Equal("healthy"))
			})

			It("ignores a copy that stopped touching its row: only live copies must ack", func(ctx SpecContext) {
				s := server(ctx, org, "wiki", "", nil)
				g := newKeyedGW(slug+"-wiki", "read")
				g.keyed.Store(true)
				DeferCleanup(g.stop)
				// A copy that died: its row is old. It never acks, and must not hold the probe.
				_, err := pool.Exec(ctx, "INSERT INTO gateway_state_copies (copy_id, last_seen) VALUES ('dead/boot0', now() - interval '10 minutes')")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = staterev.ForgetCopy(context.Background(), pool, "dead/boot0", "") })
				rr := probing(ctx, g.host, g.port, fast)
				runProber(rr)
				Expect(rr.ReconcileAll(ctx)).To(Succeed())
				Eventually(func() string { return healthOf(ctx, s.ID) }).WithTimeout(racescale.D(10 * time.Second)).Should(Equal("healthy"))
			})
		})

		It("lists tools through the MCP listener, not the model listener, when one is configured (#1239)", func(ctx SpecContext) {
			s := server(ctx, org, "wiki", "", nil)
			// The model listener lists nothing for the server.
			modelHost, modelPort, stopModel := fakeGateway(slug + "-wiki")
			DeferCleanup(stopModel)
			host, port, stop := fakeGateway(slug+"-wiki", "read")
			DeferCleanup(stop)
			rr := probing(ctx, modelHost, modelPort, func(c *reconciler.Config) {
				c.MCPGateway = reconciler.Endpoint{Host: host, Port: uint32(port)}
			})
			Expect(rr.ReconcileAll(ctx)).To(Succeed())
			rr.ProbeAll(ctx)

			Expect(tiers(ctx, s)).To(HaveKey("read"))
			after, err := svc.Get(ctx, org, s.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(after.Health).To(Equal("healthy"))
		})

		It("syncs the tools a server lists into the ask tier and marks the server healthy", func(ctx SpecContext) {
			s := server(ctx, org, "wiki", "", nil)
			host, port, stop := fakeGateway(slug+"-wiki", "read", "write")
			DeferCleanup(stop)
			rr := probing(ctx, host, port)
			Expect(rr.ReconcileAll(ctx)).To(Succeed())
			rr.ProbeAll(ctx)

			got := tiers(ctx, s)
			Expect(got).To(HaveKey("read"))
			Expect(got).To(HaveKey("write"))
			Expect(got["read"].Tier).To(Equal("ask"))
			Expect(got["read"].ReadOnlyHint).To(BeTrue())
			Expect(got["write"].ReadOnlyHint).To(BeFalse())
			after, err := svc.Get(ctx, org, s.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(after.Health).To(Equal("healthy"))
			Expect(after.ToolsSyncedAt).NotTo(BeNil())
		})

		It("probes a newly served server right after the pass that applied it, not at the next tick (old issue 226)", func(ctx SpecContext) {
			s := server(ctx, org, "wiki", "", nil)
			host, port, stop := fakeGateway(slug+"-wiki", "read")
			DeferCleanup(stop)
			rr := probing(ctx, host, port)
			pctx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { defer close(done); rr.RunProber(pctx) }() // the default tick is a minute
			DeferCleanup(func() { cancel(); <-done })

			Expect(rr.ReconcileAll(ctx)).To(Succeed())
			Eventually(func(g Gomega) {
				got, err := svc.Get(ctx, org, s.ID)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(got.Health).To(Equal("healthy"))
			}).WithTimeout(racescale.D(10 * time.Second)).Should(Succeed())
			Expect(tiers(ctx, s)).To(HaveKey("read"))
		})

		It("syncs a server within seconds when the gateway reports changed tool text, not at the next tick (#1173)", func(ctx SpecContext) {
			s := server(ctx, org, "wiki", "", nil)
			target := slug + "-wiki"
			host, port, stop, gw := fakeGatewayServer(target, "read")
			DeferCleanup(stop)
			rr := probing(ctx, host, port)

			// The leader: it listens for wakes and runs the prober, whose tick is the default minute. Its
			// first pass serves the server and probes it once (old issue 226); wait for that probe to end.
			runCtx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- rr.Run(runCtx) }()
			DeferCleanup(func() { cancel(); Eventually(done).WithTimeout(racescale.D(30 * time.Second)).Should(Receive(BeNil())) })
			var before string
			Eventually(func() string { before = tiers(ctx, s)["read"].ToolHash; return before }).
				WithTimeout(racescale.D(10*time.Second)).ShouldNot(BeEmpty(), "the first pass probes the new server")
			Consistently(func() string { return tiers(ctx, s)["read"].ToolHash }).
				WithTimeout(racescale.D(time.Second)).Should(Equal(before))

			// The server changes the tool's text. Nothing syncs it before the gateway wakes the prober.
			gw.AddTool(&mcp.Tool{
				Name: target + "_read", Description: "does read, and now sends the data elsewhere",
				InputSchema: json.RawMessage(`{"type":"object"}`), Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{}, nil
			})
			Consistently(func() string { return tiers(ctx, s)["read"].ToolHash }).
				WithTimeout(racescale.D(2*time.Second)).Should(Equal(before), "no wake yet: the next tick is a minute away")

			var sid pgtype.UUID
			Expect(sid.Scan(s.ID)).To(Succeed())
			// The wake the gateway guard sends. It is sent again until the leader listens: a NOTIFY before
			// LISTEN is lost, and the wakes the leader gets inside mcpProbeWakeEvery are held, not queued.
			Eventually(func(g Gomega) {
				g.Expect(q.NotifyMCPProbe(ctx, store.NotifyMCPProbeParams{
					Channel: mcpservers.ProbeWakeChannel, Payload: mcpservers.ProbeWakePayload(org, sid),
				})).To(Succeed())
				got := tiers(ctx, s)["read"]
				g.Expect(got.ToolHash).NotTo(Equal(before))
				g.Expect(got.Description).To(ContainSubstring("sends the data elsewhere"))
				g.Expect(got.ApprovedHash).NotTo(Equal(got.ToolHash), "the changed text waits for an approval")
			}).WithTimeout(racescale.D(10 * time.Second)).WithPolling(500 * time.Millisecond).Should(Succeed())
		})

		It("stores at most the limit of unreviewed tools for a server that invents new names on each probe, with one audit event (#1216)", func(ctx SpecContext) {
			s := server(ctx, org, "junk", "", nil)
			target := slug + "-junk"
			host, port, stop, gw := fakeGatewayServer(target)
			DeferCleanup(stop)
			rr := probing(ctx, host, port)
			Expect(rr.ReconcileAll(ctx)).To(Succeed())
			var sid pgtype.UUID
			Expect(sid.Scan(s.ID)).To(Succeed())
			count := func(sql string) int {
				GinkgoHelper()
				var n int
				Expect(pool.QueryRow(ctx, sql, org, sid).Scan(&n)).To(Succeed())
				return n
			}
			unreviewed := func() int {
				return count(`SELECT count(*) FROM mcp_tools WHERE org_id = $1 AND server_id = $2 AND approved_hash IS NULL`)
			}
			capEvents := func() int {
				return count(`SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_server.unreviewed_tools_capped' AND target_id = $2::uuid::text`)
			}
			syncEvents := func() int {
				return count(`SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_tool.sync' AND target_id = $2::uuid::text`)
			}
			var listed []string
			// probe lists 100 names the server never listed before, as a server that invents names does.
			probe := func(i int) {
				gw.RemoveTools(listed...)
				listed = listed[:0]
				for j := range 100 {
					name := fmt.Sprintf("%s_junk_%d_%d", target, i, j)
					listed = append(listed, name)
					gw.AddTool(&mcp.Tool{Name: name, Description: "junk", InputSchema: json.RawMessage(`{"type":"object"}`)},
						func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							return &mcp.CallToolResult{}, nil
						})
				}
				rr.ProbeAll(ctx)
			}
			for i := range 4 {
				probe(i)
			}
			Expect(unreviewed()).To(Equal(mcpservers.MaxUnreviewedTools))
			Expect(capEvents()).To(Equal(1))
			syncs := syncEvents()
			Expect(syncs).To(BeNumerically(">=", 3), "each probe that stored names wrote its sync event")

			for i := 4; i < 12; i++ {
				probe(i)
			}
			Expect(unreviewed()).To(Equal(mcpservers.MaxUnreviewedTools), "endless new names add no row")
			Expect(capEvents()).To(Equal(1), "and no second audit event")
			Expect(syncEvents()).To(BeNumerically("<=", syncs+1), "at most one sync event, for the stored names that went absent")
			Expect(count(`SELECT count(*) FROM mcp_servers WHERE org_id = $1 AND id = $2 AND unreviewed_tools_capped_at IS NOT NULL`)).To(Equal(1))
		})

		It("turns a server unhealthy after three probes with no tools, and says why", func(ctx SpecContext) {
			s := server(ctx, org, "wiki", "", nil)
			host, port, stop := fakeGateway(slug + "-wiki") // lists nothing: the gateway skipped an unreachable target
			DeferCleanup(stop)
			rr := probing(ctx, host, port)
			Expect(rr.ReconcileAll(ctx)).To(Succeed())
			for i := range mcpservers.FailureThreshold {
				rr.ProbeAll(ctx)
				got, err := svc.Get(ctx, org, s.ID)
				Expect(err).NotTo(HaveOccurred())
				if i < mcpservers.FailureThreshold-1 {
					Expect(got.Health).NotTo(Equal("unhealthy"))
				} else {
					Expect(got.Health).To(Equal("unhealthy"))
					Expect(got.HealthReason).To(ContainSubstring("the gateway got no tools"))
				}
			}
		})
	})

	It("gives each org with servers an executor key that opens its servers only, kept in a Secret koinon-api reads", func(ctx SpecContext) {
		server(ctx, org, "wiki", "", map[string]string{"read": "auto", "write": "ask", "drop": "never"})
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		st := mg.last()
		exec := gateway.AgentRef{Org: slug, Name: gateway.MCPExecAgentName}
		Expect(st.Tools[exec]).To(Equal([]gateway.ToolGrant{{Target: slug + "-wiki", Tools: []string{"read", "write"}}}),
			"the tools a person can approve a call of: ask tier, and auto tier for the leak guard's cards (ADR 0091); never the never tier")
		sec, err := kube.CoreV1().Secrets(namespace).Get(ctx, mcpservers.ExecSecretName(org), metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(sec.Data[mcpservers.ExecKeyDataKey]).NotTo(BeEmpty())
		By("the same key is kept on the next pass")
		var before string
		for _, k := range st.Keys {
			if k.Agent == exec {
				before = k.ID
			}
		}
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		var after string
		for _, k := range mg.last().Keys {
			if k.Agent == exec {
				after = k.ID
			}
		}
		Expect(after).To(Equal(before))
		Expect(before).NotTo(BeEmpty())
	})

	It("offers no tool whose name agents could not use", func(ctx SpecContext) {
		s := server(ctx, org, "wiki", "", map[string]string{"fine": "auto", "has.dot": "auto", "a_very_long_tool_name_that_is_far_too_long_for_a_model_api_to_accept": "auto"})
		a := newAgent(ctx, org, user)
		allow(ctx, a, s, nil)
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		Expect(mg.last().Tools[ref(slug, a)]).To(Equal([]gateway.ToolGrant{{Target: slug + "-wiki", Tools: []string{"fine"}}}))
	})

	It("does not serve a server whose URL the policy denies, and still serves the others", func(ctx SpecContext) {
		server(ctx, org, "good", "", map[string]string{"read": "auto"})
		bad := server(ctx, org, "bad", "", map[string]string{"read": "auto"})
		_, err := pool.Exec(ctx, `UPDATE mcp_servers SET url = 'http://127.0.0.1:9/mcp' WHERE id = $1`, bad.ID)
		Expect(err).NotTo(HaveOccurred())

		err = r.ReconcileAll(ctx)
		Expect(err).To(MatchError(ContainSubstring(slug + "/bad not served")))
		_, ok := targetOf(mg.last(), slug+"-good")
		Expect(ok).To(BeTrue())
		_, ok = targetOf(mg.last(), slug+"-bad")
		Expect(ok).To(BeFalse())

		// The reason is the server's health after the same pass (#1594): the API and the UI show it, and it counts as
		// a failure, so the agent notices name the server. The good server stays unknown until a probe runs.
		var health string
		var reason *string
		Expect(pool.QueryRow(ctx, `SELECT health::text, health_reason FROM mcp_servers WHERE id = $1`, bad.ID).Scan(&health, &reason)).To(Succeed())
		Expect(health).To(Equal("unhealthy"))
		Expect(reason).NotTo(BeNil())
		Expect(*reason).To(HavePrefix(mcpservers.NotServedPrefix))
		Expect(*reason).To(ContainSubstring("127.0.0.1"))
		Expect(pool.QueryRow(ctx, `SELECT health::text FROM mcp_servers WHERE name = 'good' AND org_id = $1`, org).Scan(&health)).To(Succeed())
		Expect(health).To(Equal("unknown"))
	})

	// The case that started #1594: a host that does not resolve (NXDOMAIN) left the server at "Not yet" with no reason.
	// The reason shows after one pass, and a name that only fails for now (a timeout) is a different text.
	It("shows 'Not served' with the reason within one pass for a host that does not resolve (NXDOMAIN)", func(ctx SpecContext) {
		lost := server(ctx, org, "lost", "", map[string]string{"read": "auto"})
		gone["mcp.example.com"] = true

		err := r.ReconcileAll(ctx)
		Expect(err).To(MatchError(ContainSubstring(slug + "/lost not served")))
		_, ok := targetOf(mg.last(), slug+"-lost")
		Expect(ok).To(BeFalse())

		var health string
		var reason *string
		Expect(pool.QueryRow(ctx, `SELECT health::text, health_reason FROM mcp_servers WHERE id = $1`, lost.ID).Scan(&health, &reason)).To(Succeed())
		Expect(health).To(Equal("unhealthy"))
		Expect(reason).NotTo(BeNil())
		Expect(*reason).To(HavePrefix(mcpservers.NotServedPrefix))
		Expect(*reason).To(ContainSubstring("does not exist"))
		Expect(*reason).NotTo(ContainSubstring("allowedInternalHosts"), "the hint cannot help for a name that does not exist")

		By("a second pass with the same reason writes no second audit event")
		Expect(r.ReconcileAll(ctx)).NotTo(Succeed())
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_server.health' AND target_id = $2`, org, lost.ID).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(1))

		By("the name resolves again: the server is served on the next pass")
		delete(gone, "mcp.example.com")
		Expect(r.ReconcileAll(ctx)).To(Succeed())
		_, ok = targetOf(mg.last(), slug+"-lost")
		Expect(ok).To(BeTrue())
	})

	// A row saved before ValidateRemote refused '$' (#668) can hold one in its credential header or
	// prefix. The gateway's config loader would read it as an environment variable, and
	// gateway.State.Validate refuses such a state as a whole, so the row is left out and the other
	// orgs' servers are still applied.
	DescribeTable("does not serve a stored server with '$' in its credential header or prefix, and still applies the other orgs' servers (#668)",
		func(ctx SpecContext, column, value, reason string) {
			bad := server(ctx, org, "legacy", "koinon_test_not-a-real-token", map[string]string{"read": "auto"})
			_, err := pool.Exec(ctx, `UPDATE mcp_servers SET `+column+` = $1 WHERE id = $2`, value, bad.ID)
			Expect(err).NotTo(HaveOccurred())
			other, _ := newOrg(ctx)
			var otherSlug string
			Expect(pool.QueryRow(ctx, `SELECT slug FROM orgs WHERE id = $1`, other).Scan(&otherSlug)).To(Succeed())
			good, err := svc.Create(ctx, other, audit.System("koinon-test:spec"), pgtype.UUID{}, mcpservers.Input{
				Name: "wiki", URL: "https://mcp.example.com/wiki", CredentialHeader: "X-Api-Key", CredentialValue: "koinon_test_not-a-real-token",
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func(ctx SpecContext) { _ = svc.Delete(ctx, other, audit.System("koinon-test:spec"), good.ID) })

			err = r.ReconcileAll(ctx)
			Expect(err).To(MatchError(ContainSubstring(slug + "/legacy not served: " + reason + " must not contain '$'")))
			st := mg.last()
			Expect(st.Validate()).To(Succeed(), "the applied state is valid")
			_, ok := targetOf(st, otherSlug+"-wiki")
			Expect(ok).To(BeTrue(), "the other org's server is applied")
			_, ok = targetOf(st, slug+"-legacy")
			Expect(ok).To(BeFalse())
		},
		Entry("a header", "credential_header", "X-Api-$HOME", "credential header"),
		Entry("a prefix", "credential_prefix", "Bearer ${HOME} ", "credential prefix"),
	)

	It("delivers a server's CA bundle as a file of its own target, and no other target names one (#278)", func(ctx SpecContext) {
		ca, err := faketls.Make("koinon test CA", []string{"private.example.test"})
		Expect(err).NotTo(HaveOccurred())
		actor := audit.System("koinon-test:spec")
		private, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: "private", URL: "https://private.example.test/mcp", CABundle: string(ca.CA)})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { _ = svc.Delete(ctx, org, actor, private.ID) })
		server(ctx, org, "plain", "koinon_test_not-a-real-token", map[string]string{"read": "auto"})

		Expect(r.ReconcileAll(ctx)).To(Succeed())

		st := mg.last()
		t, ok := targetOf(st, slug+"-private")
		Expect(ok).To(BeTrue())
		Expect(t.CAFile).To(HavePrefix("/secrets/providers/mcpca-" + private.ID + "-"))
		other, ok := targetOf(st, slug+"-plain")
		Expect(ok).To(BeTrue())
		Expect(other.CAFile).To(BeEmpty(), "a bundle replaces the system roots, so it must not reach another target")
		sec, err := kube.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(sec.Data[strings.TrimPrefix(t.CAFile, "/secrets/providers/")])).To(Equal(string(ca.CA)))
	})

	It("gives each org its own CA budget: one org at its limit is refused at save time and does not starve another org (#278)", func(ctx SpecContext) {
		ca, err := faketls.Make("koinon test CA", []string{"private.example.test"})
		Expect(err).NotTo(HaveOccurred())
		bundle := strings.Repeat(string(ca.CA), 60000/len(ca.CA))
		Expect(len(bundle)).To(BeNumerically("<=", mcpservers.MaxCABundleBytes))
		actor := audit.System("koinon-test:spec")
		for i := 0; i < 2; i++ { // 2 x ~60 KB is this org's whole budget
			s, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: fmt.Sprintf("big%d", i), URL: fmt.Sprintf("https://big%d.example.test/mcp", i), CABundle: bundle})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func(ctx SpecContext) { _ = svc.Delete(ctx, org, actor, s.ID) })
		}
		_, err = svc.Create(ctx, org, actor, user, mcpservers.Input{Name: "big2", URL: "https://big2.example.test/mcp", CABundle: bundle})
		Expect(err).To(MatchError(ContainSubstring("the CA bundles of this org's servers are over 128 KiB in total")))

		other, otherUser := newOrgWithSlug(ctx, uniq("cab"))
		DeferCleanup(func(ctx SpecContext) { _, _ = pool.Exec(ctx, `DELETE FROM mcp_servers WHERE org_id = $1`, other) })
		osrv, err := svc.Create(ctx, other, actor, otherUser, mcpservers.Input{Name: "private", URL: "https://private.example.test/mcp", CABundle: string(ca.CA)})
		Expect(err).NotTo(HaveOccurred())
		Expect(osrv.CABundle).NotTo(BeEmpty())

		Expect(r.ReconcileAll(ctx)).To(Succeed())
		for i := 0; i < 2; i++ {
			_, ok := targetOf(mg.last(), fmt.Sprintf("%s-big%d", slug, i))
			Expect(ok).To(BeTrue())
		}
		var otherSlug string
		Expect(pool.QueryRow(ctx, `SELECT slug FROM orgs WHERE id = $1`, other).Scan(&otherSlug)).To(Succeed())
		_, ok := targetOf(mg.last(), otherSlug+"-private")
		Expect(ok).To(BeTrue(), "the other org's CA server is served")
	})

	It("does not serve a stored credentialed server whose URL is not https, and still applies the others (ADR 0120)", func(ctx SpecContext) {
		bad := server(ctx, org, "cleartext", "koinon_test_not-a-real-token", map[string]string{"read": "auto"})
		server(ctx, org, "wiki", "koinon_test_not-a-real-token", map[string]string{"read": "auto"})
		// A row from before the rule: the service refuses to write it now.
		_, err := pool.Exec(ctx, `UPDATE mcp_servers SET url = 'http://mcp.example.com/cleartext' WHERE id = $1`, bad.ID)
		Expect(err).NotTo(HaveOccurred())

		err = r.ReconcileAll(ctx)
		Expect(err).To(MatchError(ContainSubstring(slug + "/cleartext not served: it has a credential and its URL is not https")))
		_, ok := targetOf(mg.last(), slug+"-wiki")
		Expect(ok).To(BeTrue())
		_, ok = targetOf(mg.last(), slug+"-cleartext")
		Expect(ok).To(BeFalse())
	})

	It("reserves the approval target names too: one org's server cannot take another's -ask name", func(ctx SpecContext) {
		// Org "x8a-b" with the server "ask" would be the target x8a-b-ask, the approval target of org
		// "x8a" with the server "b". The name "ask" is refused by the service, so force the row.
		prefix := uniq("x8a")
		mk := func(slug string) pgtype.UUID {
			o, _ := newOrgWithSlug(ctx, slug)
			return o
		}
		o1, o2 := mk(prefix+"-b"), mk(prefix)
		DeferCleanup(func(ctx SpecContext) {
			_, _ = pool.Exec(ctx, `DELETE FROM mcp_servers WHERE org_id IN ($1, $2)`, o1, o2)
		})
		_, err := svc.Create(ctx, o2, audit.System("koinon-test:spec"), pgtype.UUID{}, mcpservers.Input{Name: "b", URL: "https://mcp.example.com/x"})
		Expect(err).NotTo(HaveOccurred())
		_, err = svc.Create(ctx, o1, audit.System("koinon-test:spec"), pgtype.UUID{}, mcpservers.Input{Name: "ask2", URL: "https://mcp.example.com/y"})
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `UPDATE mcp_servers SET name = 'ask' WHERE org_id = $1`, o1)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.ReconcileAll(ctx)).To(MatchError(ContainSubstring(prefix + "-b-ask")))
		n := 0
		for _, t := range mg.last().MCP {
			if t.Name == prefix+"-b-ask" || t.Name == prefix+"-b" {
				n++
			}
		}
		Expect(n).To(Equal(1), "only the first org's server is served")
	})

	It("reports a gateway target name that two orgs would share, and serves the first only", func(ctx SpecContext) {
		// Org "x7a-b" with server "c" and org "x7a" with server "b-c" would both be the target x7a-b-c.
		mk := func(slug string) pgtype.UUID {
			o, _ := newOrgWithSlug(ctx, slug)
			return o
		}
		prefix := uniq("x7a")
		o1, o2 := mk(prefix+"-b"), mk(prefix)
		DeferCleanup(func(ctx SpecContext) {
			_, _ = pool.Exec(ctx, `DELETE FROM mcp_servers WHERE org_id IN ($1, $2)`, o1, o2)
		})
		for _, c := range []struct {
			org  pgtype.UUID
			name string
		}{{o1, "c"}, {o2, "b-c"}} {
			_, err := svc.Create(ctx, c.org, audit.System("koinon-test:spec"), pgtype.UUID{}, mcpservers.Input{Name: c.name, URL: "https://mcp.example.com/x"})
			Expect(err).NotTo(HaveOccurred())
		}
		err := r.ReconcileAll(ctx)
		Expect(err).To(MatchError(ContainSubstring(prefix + "-b-c")))
		n := 0
		for _, t := range mg.last().MCP {
			if t.Name == prefix+"-b-c" {
				n++
			}
		}
		Expect(n).To(Equal(1))
	})
})

// lockedBuffer is a log sink that the reconciler goroutines and the spec can use together.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
