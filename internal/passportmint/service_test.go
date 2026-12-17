// SPDX-License-Identifier: Apache-2.0

package passportmint_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/passportmint"
	"github.com/stateracloud/koinon/internal/project"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The claims of a passport as the token service builds them (ADR 0073, amendment of 2026-12-10, P2.3, P4, P5;
// issue #1846).
var _ = Describe("the token service claims", func() {
	const (
		issuer     = "https://koinon.example.com"
		serverURL  = "https://mcp.example.com/mcp"
		ghTools    = "http://github-tools.koinon.svc:8080/mcp"
		koinonTool = "http://koinon-api.koinon.svc:8081/tools/mcp"
		askBase    = "http://koinon-api.koinon.svc:8081/mcp-ask/"
		agent      = "0193f6a0-0000-7000-8000-0000000000aa"
		run        = "0193f6a0-0000-7000-8000-0000000000bb"
		task       = "0193f6a0-0000-7000-8000-0000000000cc"
		user       = "0193f6a0-0000-7000-8000-0000000000dd"
	)
	var (
		pool       *pgxpool.Pool
		keys       *secretstore.Keyring
		org, other string
		now        time.Time
	)
	newOrg := func(ctx context.Context) string {
		GinkgoHelper()
		id, _, _ := pgtest.NewOrg(ctx, pool)
		return uuid.UUID(id.Bytes).String()
	}
	service := func(mut ...func(*passportmint.Config)) *passportmint.Service {
		GinkgoHelper()
		cfg := passportmint.Config{
			DB: pool, Keys: keys, Issuer: issuer,
			Audiences: passportmint.Audiences{GitHubTools: ghTools, KoinonTools: koinonTool, MCPAsk: askBase},
			Now:       func() time.Time { return now },
		}
		for _, m := range mut {
			m(&cfg)
		}
		s, err := passportmint.New(cfg)
		Expect(err).NotTo(HaveOccurred())
		return s
	}
	request := func(aud string) passportmint.Request {
		return passportmint.Request{
			Org: org, Agent: agent, AgentVersion: 7, Run: run, Task: task,
			RequestedBy: passportmint.Principal{Kind: "user", ID: user},
			Audience:    aud, Scope: "tools/call wiki.search",
		}
	}
	// decode reads the payload as JSON, the way a receiver does.
	decode := func(m passportmint.Minted) (map[string]any, map[string]any) {
		GinkgoHelper()
		var top map[string]any
		Expect(json.Unmarshal(m.Payload, &top)).To(Succeed())
		k, ok := top[project.Domain].(map[string]any)
		Expect(ok).To(BeTrue(), "the Koinon claims are one object named %s", project.Domain)
		return top, k
	}

	BeforeEach(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		kek := make([]byte, 32)
		_, _ = rand.Read(kek)
		var err error
		keys, err = secretstore.NewKeyring(map[string][]byte{"kek-test": kek}, "kek-test")
		Expect(err).NotTo(HaveOccurred())
		org = newOrg(ctx)
		other = newOrg(ctx)
		_, err = pool.Exec(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, 'wiki', $2)`, org, serverURL)
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `INSERT INTO mcp_servers (org_id, name, url, removed_at) VALUES ($1, 'old', 'https://old.example.com/mcp', now())`, org)
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, 'files', 'https://files.example.com/mcp')`, other)
		Expect(err).NotTo(HaveOccurred())
		now = time.Unix(1765360800, 0)
	})

	Context("for an org's server", func() {
		It("puts the pairwise IDs in the claims and no agent ID", func(ctx SpecContext) {
			m, err := service().Claims(ctx, request(serverURL))
			Expect(err).NotTo(HaveOccurred())
			Expect(m.Kind).To(Equal(passportmint.OrgServer))
			top, k := decode(m)

			Expect(top).To(HaveKeyWithValue("iss", issuer))
			Expect(top).To(HaveKeyWithValue("aud", serverURL), "aud is one string, not an array")
			Expect(top).To(HaveKeyWithValue("iat", BeNumerically("==", 1765360800)))
			Expect(top).To(HaveKeyWithValue("exp", BeNumerically("==", 1765360800+300)), "300 s by default")
			Expect(top).NotTo(HaveKey("nbf"))
			jti, _ := top["jti"].(string)
			raw, err := base64.RawURLEncoding.DecodeString(jti)
			Expect(err).NotTo(HaveOccurred())
			Expect(raw).To(HaveLen(16), "128 random bits")
			Expect(m.ID).To(Equal(jti))

			sub, _ := top["sub"].(string)
			for _, internal := range []string{agent, org, run, task, user} {
				Expect(string(m.Payload)).NotTo(ContainSubstring(internal), "no internal ID leaves for an org's server")
			}
			Expect(sub).To(MatchRegexp(`^[A-Za-z0-9_-]{43}$`), "the HMAC-SHA256 in base64url")
			Expect(k).NotTo(HaveKey("agent"), "sub stands for the agent")
			Expect(k).To(HaveKeyWithValue("agent_version", BeNumerically("==", 7)))
			Expect(k).To(HaveKeyWithValue("scope", "tools/call wiki.search"))
			by, _ := k["requested_by"].(map[string]any)
			Expect(by).To(HaveKeyWithValue("kind", "user"), "the kind stays clear")
			ids := []any{sub, k["org"], k["run"], k["task"], by["id"]}
			for i, a := range ids {
				Expect(a).To(MatchRegexp(`^[A-Za-z0-9_-]{43}$`))
				for _, b := range ids[i+1:] {
					Expect(a).NotTo(Equal(b), "each claim has its own pairwise value")
				}
			}
		})

		It("gives the same pairwise values on each mint, and new ones after the rotate", func(ctx SpecContext) {
			s := service()
			first, err := s.Claims(ctx, request(serverURL))
			Expect(err).NotTo(HaveOccurred())
			again, err := service().Claims(ctx, request(serverURL))
			Expect(err).NotTo(HaveOccurred())
			t1, k1 := decode(first)
			t2, k2 := decode(again)
			Expect(t2["sub"]).To(Equal(t1["sub"]))
			Expect(k2["run"]).To(Equal(k1["run"]))
			Expect(t2["jti"]).NotTo(Equal(t1["jti"]), "each passport has its own jti")

			version, err := passportmint.RotatePairwise(ctx, pool, keys, audit.CLI("keys passport-pairwise-rotate"))
			Expect(err).NotTo(HaveOccurred())
			Expect(version).To(Equal(2))

			after, err := s.Claims(ctx, request(serverURL))
			Expect(err).NotTo(HaveOccurred())
			t3, k3 := decode(after)
			Expect(t3["sub"]).NotTo(Equal(t1["sub"]))
			Expect(k3["org"]).NotTo(Equal(k1["org"]))
			Expect(k3["run"]).NotTo(Equal(k1["run"]))
		})

		It("uses the v2 label after the rotate, and the secret is stored under the KEK", func(ctx SpecContext) {
			_, err := service().Claims(ctx, request(serverURL))
			Expect(err).NotTo(HaveOccurred())
			var version int
			var env []byte
			Expect(pool.QueryRow(ctx, `SELECT version, secret FROM passport_pairwise_secret`).Scan(&version, &env)).To(Succeed())
			Expect(version).To(Equal(1))
			var e secretstore.Envelope
			Expect(json.Unmarshal(env, &e)).To(Succeed())
			Expect(e.KEKID).To(Equal("kek-test"))

			_, err = passportmint.RotatePairwise(ctx, pool, keys, audit.CLI("keys passport-pairwise-rotate"))
			Expect(err).NotTo(HaveOccurred())
			secret, err := passportmint.CurrentPairwise(ctx, pool, keys)
			Expect(err).NotTo(HaveOccurred())
			Expect(secret.Version()).To(Equal(2))

			var actorID string
			var summary map[string]any
			Expect(pool.QueryRow(ctx, `SELECT actor_id, summary FROM install_audit_events
				WHERE action = 'passport.pairwise.rotate' ORDER BY chain_seq DESC LIMIT 1`).Scan(&actorID, &summary)).To(Succeed())
			Expect(actorID).To(Equal("keys passport-pairwise-rotate"))
			Expect(summary).To(HaveKeyWithValue("before", HaveKeyWithValue("version", BeNumerically("==", 1))))
			Expect(summary).To(HaveKeyWithValue("after", HaveKeyWithValue("version", BeNumerically("==", 2))))
		})

		It("refuses a stored secret whose version is not the version of its row", func(ctx SpecContext) {
			_, err := service().Claims(ctx, request(serverURL))
			Expect(err).NotTo(HaveOccurred())
			var v1 []byte
			Expect(pool.QueryRow(ctx, `SELECT secret FROM passport_pairwise_secret`).Scan(&v1)).To(Succeed())
			_, err = passportmint.RotatePairwise(ctx, pool, keys, audit.CLI("keys passport-pairwise-rotate"))
			Expect(err).NotTo(HaveOccurred())
			// The envelope of v1 opens with the same binding, but the row now says version 2.
			_, err = pool.Exec(ctx, `UPDATE passport_pairwise_secret SET secret = $1`, v1)
			Expect(err).NotTo(HaveOccurred())
			_, err = passportmint.CurrentPairwise(ctx, pool, keys)
			Expect(err).To(MatchError(passportmint.ErrPairwiseVersion))
			_, err = service().Claims(ctx, request(serverURL))
			Expect(err).To(MatchError(passportmint.ErrPairwiseVersion))
		})

		It("refuses an org's server without KEKs, also with a nil keyring", func(ctx SpecContext) {
			var none *secretstore.Keyring
			_, err := service(func(c *passportmint.Config) { c.Keys = none }).Claims(ctx, request(serverURL))
			Expect(err).To(MatchError(ContainSubstring("no key-encryption keys")))
			_, err = service(func(c *passportmint.Config) { c.Keys = none }).Claims(ctx, request(ghTools))
			Expect(err).NotTo(HaveOccurred(), "Koinon's own audiences need no pairwise secret")
		})

		It("makes v2 on an install with no secret, and its audit event names no version before", func(ctx SpecContext) {
			version, err := passportmint.RotatePairwise(ctx, pool, keys, audit.CLI("keys passport-pairwise-rotate"))
			Expect(err).NotTo(HaveOccurred())
			Expect(version).To(Equal(2))
			var summary map[string]any
			Expect(pool.QueryRow(ctx, `SELECT summary FROM install_audit_events WHERE action = 'passport.pairwise.rotate'`).Scan(&summary)).To(Succeed())
			Expect(summary["before"]).NotTo(HaveKey("version"), "no secret existed")
			Expect(summary).To(HaveKeyWithValue("after", HaveKeyWithValue("version", BeNumerically("==", 2))))
		})

		It("makes a new secret with a new label when the stored one was lost", func(ctx SpecContext) {
			first, err := service().Claims(ctx, request(serverURL))
			Expect(err).NotTo(HaveOccurred())
			// keys forget clears the envelope and marks the row lost (sealed.Column.Lost).
			_, err = pool.Exec(ctx, `UPDATE passport_pairwise_secret SET secret = NULL, lost_at = now()`)
			Expect(err).NotTo(HaveOccurred())
			after, err := service().Claims(ctx, request(serverURL))
			Expect(err).NotTo(HaveOccurred())
			t1, _ := decode(first)
			t2, _ := decode(after)
			Expect(t2["sub"]).NotTo(Equal(t1["sub"]))
			secret, err := passportmint.CurrentPairwise(ctx, pool, keys)
			Expect(err).NotTo(HaveOccurred())
			Expect(secret.Version()).To(Equal(2))
		})

		It("makes one secret when two mints start at once", func(ctx SpecContext) {
			type result struct {
				m   passportmint.Minted
				err error
			}
			done := make(chan result, 2)
			for _, s := range []*passportmint.Service{service(), service()} {
				go func() {
					m, err := s.Claims(ctx, request(serverURL))
					done <- result{m, err}
				}()
			}
			var r1, r2 result
			Eventually(done, racescale.D(30*time.Second)).Should(Receive(&r1))
			Eventually(done, racescale.D(30*time.Second)).Should(Receive(&r2))
			Expect(r1.err).NotTo(HaveOccurred())
			Expect(r2.err).NotTo(HaveOccurred())
			t1, _ := decode(r1.m)
			t2, _ := decode(r2.m)
			Expect(t1["sub"]).To(Equal(t2["sub"]))
		})

		It("leaves out a claim with no value", func(ctx SpecContext) {
			r := request(serverURL)
			r.Task, r.RequestedBy, r.Scope = "", passportmint.Principal{}, ""
			m, err := service().Claims(ctx, r)
			Expect(err).NotTo(HaveOccurred())
			_, k := decode(m)
			Expect(k).NotTo(HaveKey("task"))
			Expect(k).NotTo(HaveKey("requested_by"))
			Expect(k).NotTo(HaveKey("scope"))
			Expect(string(m.Payload)).NotTo(ContainSubstring("null"))
			Expect(string(m.Payload)).NotTo(ContainSubstring(`""`))
		})
	})

	Context("for Koinon's own tool servers", func() {
		DescribeTable("uses the subject koinon:<org>:<agent> and the internal IDs",
			func(ctx SpecContext, aud string) {
				m, err := service().Claims(ctx, request(aud))
				Expect(err).NotTo(HaveOccurred())
				Expect(m.Kind).To(Equal(passportmint.KoinonOwn))
				top, k := decode(m)
				Expect(top).To(HaveKeyWithValue("sub", "koinon:"+org+":"+agent))
				Expect(top).To(HaveKeyWithValue("aud", aud))
				Expect(k).To(HaveKeyWithValue("org", org))
				Expect(k).To(HaveKeyWithValue("agent", agent))
				Expect(k).To(HaveKeyWithValue("run", run))
				Expect(k).To(HaveKeyWithValue("task", task))
				Expect(k).To(HaveKeyWithValue("requested_by", map[string]any{"kind": "user", "id": user}))
			},
			Entry("the GitHub tools server", ghTools),
			Entry("Koinon's agent tools", koinonTool),
			Entry("the approval-gated proxy of the org's server", "http://koinon-api.koinon.svc:8081/mcp-ask/wiki"),
		)

		It("reads no pairwise secret for them", func(ctx SpecContext) {
			_, err := service().Claims(ctx, request(ghTools))
			Expect(err).NotTo(HaveOccurred())
			var n int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_pairwise_secret`).Scan(&n)).To(Succeed())
			Expect(n).To(BeZero())
		})
	})

	DescribeTable("refuses an audience that is not one known audience of the org",
		func(ctx SpecContext, aud string) {
			_, err := service().Claims(ctx, request(aud))
			Expect(err).To(MatchError(passportmint.ErrAudienceRefused))
		},
		Entry("no audience", ""),
		Entry("a wildcard", "*"),
		Entry("a wildcard in a URL", "https://*.example.com/mcp"),
		Entry("two audiences", serverURL+" "+ghTools),
		Entry("two audiences with a comma", serverURL+","+ghTools),
		Entry("a URL that is close to the server's", serverURL+"/"),
		Entry("a removed server", "https://old.example.com/mcp"),
		Entry("a server of another org", "https://files.example.com/mcp"),
		Entry("the proxy of a server of another org", "http://koinon-api.koinon.svc:8081/mcp-ask/files"),
		Entry("the proxy of a removed server", "http://koinon-api.koinon.svc:8081/mcp-ask/old"),
		Entry("the proxy base alone", "http://koinon-api.koinon.svc:8081/mcp-ask"),
		Entry("an unknown URL", "https://evil.example.com/mcp"),
	)

	It("refuses Koinon's own audiences that are not configured", func(ctx SpecContext) {
		s := service(func(c *passportmint.Config) { c.Audiences = passportmint.Audiences{} })
		_, err := s.Claims(ctx, request(""))
		Expect(err).To(MatchError(passportmint.ErrAudienceRefused))
		_, err = s.Claims(ctx, request("/wiki"))
		Expect(err).To(MatchError(passportmint.ErrAudienceRefused))
		_, err = s.Claims(ctx, request(ghTools))
		Expect(err).To(MatchError(passportmint.ErrAudienceRefused))
		_, err = s.Claims(ctx, request(askBase+"wiki"))
		Expect(err).To(MatchError(passportmint.ErrAudienceRefused))
	})

	DescribeTable("refuses an org or an agent that is not a UUID",
		func(ctx SpecContext, org, agent string) {
			r := request(serverURL)
			if org != "" {
				r.Org = org
			}
			if agent != "" {
				r.Agent = agent
			}
			_, err := service().Claims(ctx, r)
			Expect(err).To(MatchError(passportmint.ErrInvalidRequest))
		},
		Entry("an org slug", "acme", ""),
		Entry("an agent name", "", "reviewer"),
		Entry("an org with a colon", "a:b", ""),
	)

	It("takes a tool only for a tools/call passport, and at most 128 bytes of it", func(ctx SpecContext) {
		r := request(serverURL)
		r.Tool = "create_issue"
		_, err := service().Claims(ctx, r)
		Expect(err).To(MatchError(passportmint.ErrInvalidRequest), "a tool with no tools/call scope")
		r.Scope = "tools/list"
		_, err = service().Claims(ctx, r)
		Expect(err).To(MatchError(passportmint.ErrInvalidRequest), "a tool on a list")
		r.Scope = "tools/call"
		r.Tool = strings.Repeat("t", 129)
		_, err = service().Claims(ctx, r)
		Expect(err).To(MatchError(passportmint.ErrInvalidRequest), "a tool over 128 bytes")
		r.Tool = strings.Repeat("t", 128)
		m, err := service().Claims(ctx, r)
		Expect(err).NotTo(HaveOccurred())
		var top map[string]any
		Expect(json.Unmarshal(m.Payload, &top)).To(Succeed())
		Expect(top[project.Domain]).To(HaveKeyWithValue("tool", r.Tool))
	})

	It("refuses a scope over 1 KiB", func(ctx SpecContext) {
		r := request(serverURL)
		big := make([]byte, 1025)
		for i := range big {
			big[i] = 'a'
		}
		r.Scope = string(big)
		_, err := service().Claims(ctx, r)
		Expect(err).To(MatchError(passportmint.ErrScopeTooLong))
		r.Scope = string(big[:1024])
		_, err = service().Claims(ctx, r)
		Expect(err).NotTo(HaveOccurred())
	})

	Context("the lifetime", func() {
		It("is the configured one, up to 900 s", func(ctx SpecContext) {
			m, err := service(func(c *passportmint.Config) { c.Lifetime = 900 * time.Second }).Claims(ctx, request(serverURL))
			Expect(err).NotTo(HaveOccurred())
			top, _ := decode(m)
			Expect(top).To(HaveKeyWithValue("exp", BeNumerically("==", 1765360800+900)))
			Expect(m.Expiry.Sub(m.IssuedAt)).To(Equal(900 * time.Second))
		})

		DescribeTable("refuses a lifetime that is not 1 s to 900 s in whole seconds",
			func(d time.Duration) {
				_, err := passportmint.New(passportmint.Config{DB: pool, Keys: keys, Issuer: issuer, Lifetime: d})
				Expect(err).To(HaveOccurred())
			},
			Entry("over 900 s", 901*time.Second),
			Entry("negative", -time.Second),
			Entry("a part of a second", 1500*time.Millisecond),
		)
	})

	It("refuses an issuer that is not an origin", func() {
		_, err := passportmint.New(passportmint.Config{DB: pool, Keys: keys, Issuer: "https://koinon.example.com/path"})
		Expect(err).To(HaveOccurred())
	})
})
