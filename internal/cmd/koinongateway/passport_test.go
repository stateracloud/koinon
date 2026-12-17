// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/passportroute"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/stateclient"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/passportmint"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/secretstore/wrapping"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/internal/tokenreview"
)

// The gateway's start-up path with its key mount (ADR 0073 P1.1, P1.5, P1.9): the copy loads its gateway keys,
// makes the first passport key and its next key with them, as its own database role, and reads the key table every
// 10 s. A change of the current key raises the "current key changed" signal.
// stubMinter stands in for koinon-api's token service, whose checks the specs of package passportmint cover.
type stubMinter struct{ m passportmint.Minted }

func (s *stubMinter) Mint(context.Context, passportmint.MintRequest) (passportmint.Minted, error) {
	return s.m, nil
}

// gaugeValue returns the value of the gauge name in reg.
func gaugeValue(reg *prometheus.Registry, name string) float64 {
	GinkgoHelper()
	mfs, err := reg.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() == name {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	Fail("no metric " + name)
	return 0
}

var _ = Describe("the passport signer without an issuer", func() {
	It("builds no client", func() {
		c, err := newPassportMinter(config{}, "gw-a-0123456789abcdef", nil, nil, slog.New(slog.NewTextHandler(GinkgoWriter, nil)))
		Expect(err).NotTo(HaveOccurred())
		Expect(c).To(BeNil())
	})

	It("reports not ready with no issuer, with no keeper, and with a keeper that holds no current key", func() {
		reg := prometheus.NewRegistry()
		newSignerReady("", reg)
		Expect(gaugeValue(reg, "koinon_gateway_passport_signer_ready")).To(BeNumerically("==", 0), "no issuer")
		reg = prometheus.NewRegistry()
		r := newSignerReady("https://koinon.example.com", reg)
		Expect(gaugeValue(reg, "koinon_gateway_passport_signer_ready")).To(BeNumerically("==", 0), "no keeper")
		r.keeper.Store(passportkeys.NewKeeper(passportkeys.Gateway{}, slog.New(slog.NewTextHandler(GinkgoWriter, nil))))
		Expect(gaugeValue(reg, "koinon_gateway_passport_signer_ready")).To(BeNumerically("==", 0), "a keeper with no current key")
	})

	It("logs one error at start when the MCP path has no passport signer, and none when it has one (ADR 0073 D6)", func() {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		noteSigner(log, nil)
		Expect(strings.Count(buf.String(), "level=ERROR")).To(Equal(1))
		Expect(buf.String()).To(ContainSubstring("passport_unavailable"))
		buf.Reset()
		noteSigner(log, passportSource{})
		Expect(buf.String()).To(BeEmpty())
	})

	It("refuses a --passport-issuer that is not an origin", func() {
		for _, bad := range []string{"https://koinon.example.com/", "https://koinon.example.com/path", "koinon.example.com", "ftp://koinon.example.com"} {
			c := config{stateURL: "http://koinon-api.koinon.svc:4318", stateTokenFile: "/t", podUID: "gw-a", passportIssuer: bad}
			Expect(c.validate()).To(MatchError(ContainSubstring("--passport-issuer")), bad)
		}
	})
})

var _ = Describe("startRecipientKeys", func() {
	It("loads the active gateway key, makes the current passport key and signals a change of it", func(ctx SpecContext) {
		owner := pgtest.Start(ctx)
		db := stdlib.OpenDBFromPool(owner)
		DeferCleanup(func() { _ = db.Close() })
		Expect(pgtest.EnsureRole(ctx, db, migrations.GatewayRole)).To(Succeed())
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		_, err = migrations.GrantGatewayKeyRoles(ctx, db)
		Expect(err).NotTo(HaveOccurred())

		By("the key-admin Job adds and activates a gateway key, and the Secret mount holds it")
		ws, err := secretstore.NewKeyAdminWrappers(secretstore.StaticBoundOnly(secretstore.BoundOnly{}), secretstore.Local{})
		Expect(err).NotTo(HaveOccurred())
		sec := gatewaykeys.SecretStore{Client: fake.NewClientset(), Namespace: "koinon", Name: "rel-gateway-recipient-key"}
		admin := gatewaykeys.Admin{DB: owner, Secrets: sec, Wrap: ws, Replicas: 1, Now: time.Now}
		id, err := admin.Add(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(gatewaykeys.ReportLoaded(ctx, owner, id, "gw-a")).To(Succeed())
		_, err = admin.Activate(ctx)
		Expect(err).NotTo(HaveOccurred())
		entries, _, err := sec.Read(ctx)
		Expect(err).NotTo(HaveOccurred())
		enc, err := entries[id].Encode()
		Expect(err).NotTo(HaveOccurred())
		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, id), enc, 0o600)).To(Succeed())

		By("the gateway starts on its own database role")
		pcfg, err := pgxpool.ParseConfig(owner.Config().ConnString())
		Expect(err).NotTo(HaveOccurred())
		pcfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, `SET ROLE `+migrations.GatewayRole)
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, pcfg)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
		run, stop := context.WithCancel(ctx)
		DeferCleanup(stop)
		cfg := config{recipientKeyDir: dir, podUID: "gw-a", wrapping: wrapping.Config{Backend: wrapping.BackendLocal}}
		log := slog.New(slog.NewTextHandler(GinkgoWriter, nil))
		keys, passports, err := startRecipientKeys(run, cfg, pool, prometheus.NewRegistry(), log)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool { return keys.Keyring.Has(id) }).WithTimeout(racescale.D(10 * time.Second)).Should(BeTrue())

		published := func() (n int) {
			Expect(owner.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys WHERE state IN ('current', 'next')`).Scan(&n)).To(Succeed())
			return n
		}
		Eventually(published).WithTimeout(racescale.D(2 * passportkeys.Interval)).WithPolling(100 * time.Millisecond).Should(Equal(2))
		Eventually(passports.Current).WithTimeout(racescale.D(2 * passportkeys.Interval)).ShouldNot(BeNil())
		first := passports.Current().KeyID()

		By("the mint client signs with the current key, checked against the key table on the gateway's own role")
		const issuer, aud = "https://koinon.example.com", "https://mcp.example.com/mcp"
		tm := &stubMinter{}
		auth := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(podauth.WithIdentity(r.Context(), tokenreview.Identity{PodUID: "gw-a"})))
			})
		}
		route, err := passportroute.NewServer(passportroute.ServerConfig{Mint: tm, Auth: auth})
		Expect(err).NotTo(HaveOccurred())
		api := httptest.NewServer(route.Mount()(http.NotFoundHandler()))
		DeferCleanup(api.Close)
		tokenFile := filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(tokenFile, []byte("koinon_test_not-a-real-token\n"), 0o600)).To(Succeed())
		copyID, err := stateclient.NewCopyID("gw-a")
		Expect(err).NotTo(HaveOccurred())
		reg := prometheus.NewRegistry()
		mcfg := cfg
		mcfg.passportIssuer, mcfg.stateURL, mcfg.stateTokenFile = issuer, api.URL, tokenFile
		ready := newSignerReady(issuer, reg)
		ready.keeper.Store(passports)
		minter, err := newPassportMinter(mcfg, copyID, pool, passports, log)
		Expect(err).NotTo(HaveOccurred())
		Expect(minter).NotTo(BeNil())
		Expect(gaugeValue(reg, "koinon_gateway_passport_signer_ready")).To(BeNumerically("==", 1))
		noIssuer := prometheus.NewRegistry()
		newSignerReady("", noIssuer).keeper.Store(passports)
		Expect(gaugeValue(noIssuer, "koinon_gateway_passport_signer_ready")).To(BeNumerically("==", 0), "a current key but no issuer")
		now := time.Now()
		tm.m = passportmint.Minted{Payload: fmt.Appendf(nil, `{"iss":%q,"sub":"koinon:o:a","aud":%q,"iat":%d,"exp":%d,"jti":"AAAAAAAAAAAAAAAAAAAAAA"}`,
			issuer, aud, now.Unix(), now.Add(5*time.Minute).Unix())}
		p, err := minter.Mint(ctx, passportroute.Request{Org: "o", Agent: "a", Audience: aud})
		Expect(err).NotTo(HaveOccurred())
		parsed, err := jws.ParsePassport(p.Token)
		Expect(err).NotTo(HaveOccurred())
		Expect(parsed.KeyID()).To(Equal(first), "signed with the current kid")

		By("an emergency rotation revokes every published key; the next read signals it and signs with a new key")
		_, _, changed := passports.Watch()
		_, err = owner.Exec(ctx, `UPDATE passport_signing_keys SET state = 'revoked'`)
		Expect(err).NotTo(HaveOccurred())
		Eventually(changed).WithTimeout(racescale.D(2 * passportkeys.Interval)).Should(BeClosed())
		Eventually(func() string {
			if s := passports.Current(); s != nil {
				return s.KeyID()
			}
			return first
		}).WithTimeout(racescale.D(2 * passportkeys.Interval)).ShouldNot(Equal(first))
	})
})

// fakeActorToken is the actor token of runActorHook: not a gateway key, so the MCP path checks it as an actor JWT.
const fakeActorToken = "koinon_test_not-a-real-actor-jwt"

// runActorHook makes the MCP path of a spec's gateway serve agent by fakeActorToken, with a run, and give every
// request a passport (ADR 0073 amendment 2026-12-14): a gateway key names no run, so a call with one to Koinon's own
// tool server is refused. The spec's own subject (tracing, the drain) is not the passport.
func runActorHook(agent gateway.AgentRef) func(*mcpgateway.Options) {
	actor := actortoken.Actor{Org: agent.Org, OrgID: "0b5d3c1e-6a3f-4c3e-9a51-6f1d2b7c8e90", Agent: agent.Name, Run: "run-test"}
	return func(o *mcpgateway.Options) {
		o.Actors = oneActor{actor: actor}
		o.Passports = staticPassports{}
	}
}

type oneActor struct{ actor actortoken.Actor }

func (a oneActor) Identify(token string) (actortoken.Actor, error) {
	if token != fakeActorToken {
		return actortoken.Actor{}, actortoken.ErrSignature
	}
	return a.actor, nil
}

type staticPassports struct{}

func (staticPassports) Passport(context.Context, mcpgateway.PassportRequest) (mcpgateway.Passport, error) {
	return mcpgateway.Passport{Token: "koinon_test_not-a-real-passport", ID: "jti-test"}, nil
}
