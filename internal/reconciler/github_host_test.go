// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/agentconfig"
	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/connections"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/reconciler"
	"github.com/stateracloud/koinon/internal/testing/fakebackend"
	"github.com/stateracloud/koinon/pricing"
	"github.com/stateracloud/koinon/templates"
)

var _ = Describe("The repo.read grant on a connection's own host", func() {
	cfg := agentconfig.Config{
		Grants:   []templates.Grant{{Connector: "github", Scopes: []string{"repo.read"}, Preset: templates.PresetStandard}},
		Bindings: []agentconfig.Binding{{Connector: "github", ConnectionID: "00000000-0000-0000-0000-000000000001", Targets: []string{"acme/widgets"}}},
	}

	hosts := func(read reconciler.GitHubRead) []string {
		var out []string
		for _, e := range read.Endpoints {
			out = append(out, e.Host)
		}
		return out
	}

	It("renders github.com and api.github.com without a base URL", func() {
		read, ok, err := reconciler.GitHubReadAccessAt(cfg, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(hosts(read)).To(Equal([]string{"github.com", "api.github.com"}))
		Expect(read).To(Equal(mustRead(cfg)))
	})

	It("renders only the connection's host for a GitHub Enterprise Server", func() {
		read, ok, err := reconciler.GitHubReadAccessAt(cfg, "https://ghes.example.com")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(hosts(read)).To(Equal([]string{"ghes.example.com"}))
		e := read.Endpoints[0]
		Expect(e.Port).To(BeEquivalentTo(443))
		Expect(e.Protocol).To(Equal("rest"))
		Expect(e.Allow).To(ContainElements(
			execution.L7Rule{Method: "POST", Path: "/acme/widgets.git/git-upload-pack"},
			execution.L7Rule{Method: "GET", Path: "/api/v3/repos/acme/widgets"},
		))
		Expect(e.Deny).To(ContainElement(execution.L7Rule{Method: "POST", Path: "/api/v3/**"}))

	})

	It("keeps the port of the base URL", func() {
		read, _, err := reconciler.GitHubReadAccessAt(cfg, "https://ghes.example.com:8443")
		Expect(err).NotTo(HaveOccurred())
		Expect(read.Endpoints[0].Port).To(BeEquivalentTo(8443))
	})

	It("refuses a base URL that is not a bare https host", func() {
		_, _, err := reconciler.GitHubReadAccessAt(cfg, "http://ghes.example.com")
		Expect(err).To(HaveOccurred())
	})
})

func mustRead(cfg agentconfig.Config) reconciler.GitHubRead {
	read, ok, err := reconciler.GitHubReadAccess(cfg)
	Expect(err).NotTo(HaveOccurred())
	Expect(ok).To(BeTrue())
	return read
}

// fixedTokens mints the same fake token for any connection, so no request leaves the test for
// a connection's own host. Like the real client, which caches a token until it nears expiry, it
// returns the same expiry on every call: the reconciler names a token by its expiry, to the second
// (tokenRevision), so a new expiry on each call resealed the token whenever two passes fell in
// different seconds, and a spec that compares two passes failed at random.
type fixedTokens struct{}

var fixedTokenExpiry = time.Now().Add(24 * time.Hour)

func (fixedTokens) ReadToken(_ context.Context, _ store.Connection, scope codehost.Scope) (codehost.Token, error) {
	return codehost.NewToken("koinon_test_not-a-real-token", fixedTokenExpiry, scope.Repositories), nil
}

var _ = Describe("The repo.read grant of a stored GitHub Enterprise Server connection", func() {
	DescribeTable("renders nothing for a connection whose host is a private address or a short name (#1054)", func(ctx SpecContext, baseURL string) {
		osg := fakebackend.New()
		org, user := newOrg(ctx)
		id := pgtype.UUID{Bytes: uuid.New(), Valid: true}
		envelope, err := connections.SealFields(ring, org, id, map[string][]byte{connections.GitHubPrivateKeyField: []byte("unused")})
		Expect(err).NotTo(HaveOccurred())
		config, err := json.Marshal(map[string]any{"appId": 1, "installationId": 2, "baseUrl": baseURL})
		Expect(err).NotTo(HaveOccurred())
		conn, err := q.CreateConnectionWithEnvelope(ctx, store.CreateConnectionWithEnvelopeParams{
			OrgID: org, ID: id, Connector: "github", DisplayName: "internal", Config: config,
			SecretEnvelope: envelope, Source: store.ConfigSourceUi, CreatedBy: user,
		})
		Expect(err).NotTo(HaveOccurred())
		raw, err := agentconfig.Config{
			Instructions: "help",
			Grants:       []templates.Grant{{Connector: "github", Scopes: []string{"repo.read"}, Preset: templates.PresetStandard}},
			Bindings:     []agentconfig.Binding{{Connector: "github", ConnectionID: uuidOf(conn.ID), Targets: []string{"acme/widgets"}}},
		}.Marshal()
		Expect(err).NotTo(HaveOccurred())
		agent, err := q.CreateAgent(ctx, store.CreateAgentParams{OrgID: org, DisplayName: "Internal helper", Harness: harness.OpenCode, CreatedBy: user})
		Expect(err).NotTo(HaveOccurred())
		version, err := q.CreateAgentVersion(ctx, store.CreateAgentVersionParams{OrgID: org, AgentID: agent.ID, Config: raw, CreatedBy: user})
		Expect(err).NotTo(HaveOccurred())
		agent, err = q.ActivateAgent(ctx, store.ActivateAgentParams{OrgID: org, ID: agent.ID, VersionID: version.ID, ActivatedBy: user})
		Expect(err).NotTo(HaveOccurred())
		keepWarm(ctx, org, agent.ID)
		r, err := reconciler.New(pool, osg, &fakeModelGateway{}, reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace}, reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080},
			Harnesses: map[string]reconciler.Harness{
				harness.OpenCode: {Image: image},
			},
			GitHub: fixedTokens{}, URLPolicy: testPolicy,
			Logger: slog.New(slog.NewTextHandler(&syncBuffer{}, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		_ = r.ReconcileAll(ctx)
		Expect(osg.Calls("CreateSandbox")).To(BeZero(), "no egress to a private host")
	},
		Entry("a private address", "https://10.0.0.1"),
		Entry("a search-path Service name", "https://gitea.ns.svc"),
		Entry("a single-label name", "https://intranet"),
	)
})

func uuidOf(u pgtype.UUID) string { return uuid.UUID(u.Bytes).String() }
