// SPDX-License-Identifier: Apache-2.0

package passportroute_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/passportroute"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/passportmint"
	"github.com/stateracloud/koinon/internal/tokenreview"
)

// keyHolder stands in for the keeper of the passport signing keys (passportkeys.Keeper).
type keyHolder struct{ s *jws.PassportSigner }

func (k keyHolder) Current() *jws.PassportSigner { return k.s }

// published stands in for the key table: the public keys that the verifier may use.
type published struct{ keys []jws.JWK }

func (p *published) PassportKeys(context.Context) ([]jws.JWK, error) { return p.keys, nil }

// The mint client of koinon-gateway (ADR 0073, amendment of 2026-12-10, P2.4; issue #1848): it asks koinon-api for
// the payload, checks iss, aud, the lifetime and iat, and signs it unchanged with the current key.
var _ = Describe("the mint client", func() {
	const (
		issuer = "https://koinon.example.com"
		aud    = "https://mcp.example.com/mcp"
		podUID = "pod-uid-1"
		copyID = podUID + "-0123456789abcdef"
	)
	var (
		f      *minter
		signer *jws.PassportSigner
		keys   *published
		now    time.Time
		srvURL string
	)
	newSigner := func() *jws.PassportSigner {
		GinkgoHelper()
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		s, err := jws.NewPassportSigner(k)
		Expect(err).NotTo(HaveOccurred())
		return s
	}
	// payload is a payload as the token service builds it, at the clock of the test.
	payload := func(iss, aud string, iat, exp time.Time) []byte {
		return fmt.Appendf(nil, `{"iss":%q,"sub":"koinon:o:a","aud":%q,"iat":%d,"exp":%d,"jti":"AAAAAAAAAAAAAAAAAAAAAA","koinon.dev":{"org":"o"}}`,
			iss, aud, iat.Unix(), exp.Unix())
	}
	client := func(current *jws.PassportSigner) *passportroute.Client {
		GinkgoHelper()
		base, err := passport.NewVerifier(passport.Config{Issuer: issuer, Audience: issuer, Keys: keys, Now: func() time.Time { return now }})
		Expect(err).NotTo(HaveOccurred())
		c, err := passportroute.NewClient(passportroute.ClientConfig{
			URL: srvURL, Token: func() (string, error) { return "koinon_test_not-a-real-token", nil }, CopyID: copyID,
			Issuer: issuer, Keys: keyHolder{current}, Verifier: base, Now: func() time.Time { return now },
		})
		Expect(err).NotTo(HaveOccurred())
		return c
	}
	request := passportroute.Request{Org: "o", Agent: "a", Run: "r", Audience: aud, Scope: "s"}

	BeforeEach(func() {
		f = &minter{}
		now = time.Now().Truncate(time.Second)
		signer = newSigner()
		keys = &published{keys: []jws.JWK{signer.PublicJWK()}}
		auth := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer koinon_test_not-a-real-token" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r.WithContext(podauth.WithIdentity(r.Context(), tokenreview.Identity{PodUID: podUID})))
			})
		}
		s, err := passportroute.NewServer(passportroute.ServerConfig{Mint: f, Auth: auth})
		Expect(err).NotTo(HaveOccurred())
		srv := httptest.NewServer(s.Mount()(http.NotFoundHandler()))
		DeferCleanup(srv.Close)
		srvURL = srv.URL
	})

	It("signs the payload unchanged with the current kid, as a passport that the verifier accepts", func(ctx SpecContext) {
		body := payload(issuer, aud, now, now.Add(300*time.Second))
		f.m = passportmint.Minted{Payload: body}
		p, err := client(signer).Mint(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.got).To(Equal(passportmint.MintRequest{Org: "o", Agent: "a", Run: "r", Audience: aud, Scope: "s"}))

		parts := strings.Split(p.Token, ".")
		Expect(parts).To(HaveLen(3))
		hdr, err := base64.RawURLEncoding.DecodeString(parts[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(hdr).To(MatchJSON(fmt.Sprintf(`{"alg":"ES256","typ":"koinon-passport+jwt","kid":%q}`, signer.KeyID())))
		got, err := base64.RawURLEncoding.DecodeString(parts[1])
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(body), "the payload is signed byte for byte")
		Expect(p.ID).To(Equal("AAAAAAAAAAAAAAAAAAAAAA"))
		Expect(p.Expiry).To(BeTemporally("==", now.Add(300*time.Second)))

		v, err := passport.NewVerifier(passport.Config{Issuer: issuer, Audience: aud, Keys: keys, Now: func() time.Time { return now }})
		Expect(err).NotTo(HaveOccurred())
		_, err = v.Verify(ctx, p.Token)
		Expect(err).NotTo(HaveOccurred())
	})

	DescribeTable("refuses to sign a payload that the token service should not have built",
		func(ctx SpecContext, reason string, body func() []byte) {
			f.m = passportmint.Minted{Payload: body()}
			p, err := client(signer).Mint(ctx, request)
			Expect(err).To(MatchError(passportroute.ErrPayload))
			Expect(passportroute.Reason(err)).To(Equal(reason))
			Expect(p.Token).To(BeEmpty())
		},
		Entry("another issuer", "issuer", func() []byte { return payload("https://other.example.com", aud, now, now.Add(time.Minute)) }),
		Entry("another audience", "audience", func() []byte { return payload(issuer, "https://evil.example.com/mcp", now, now.Add(time.Minute)) }),
		Entry("an audience list", "audience", func() []byte {
			return fmt.Appendf(nil, `{"iss":%q,"aud":[%q],"iat":%d,"exp":%d,"jti":"x"}`, issuer, aud, now.Unix(), now.Add(time.Minute).Unix())
		}),
		Entry("a lifetime over 900 s", "lifetime", func() []byte { return payload(issuer, aud, now, now.Add(901*time.Second)) }),
		Entry("an exp before iat", "lifetime", func() []byte { return payload(issuer, aud, now, now.Add(-time.Second)) }),
		Entry("no exp", "lifetime", func() []byte {
			return fmt.Appendf(nil, `{"iss":%q,"aud":%q,"iat":%d,"jti":"x"}`, issuer, aud, now.Unix())
		}),
		Entry("an iat more than 60 s ahead of the clock", "issued_at", func() []byte {
			return payload(issuer, aud, now.Add(61*time.Second), now.Add(120*time.Second))
		}),
		Entry("an iat more than 60 s behind the clock", "issued_at", func() []byte {
			return payload(issuer, aud, now.Add(-61*time.Second), now.Add(60*time.Second))
		}),
		Entry("no JSON object", "malformed", func() []byte { return []byte(`[1]`) }),
		Entry("a member twice", "malformed", func() []byte {
			return fmt.Appendf(nil, `{"iss":%q,"iss":%q,"aud":%q,"iat":%d,"exp":%d}`, issuer, issuer, aud, now.Unix(), now.Add(time.Minute).Unix())
		}),
	)

	It("accepts an iat 60 s off its clock", func(ctx SpecContext) {
		f.m = passportmint.Minted{Payload: payload(issuer, aud, now.Add(60*time.Second), now.Add(120*time.Second))}
		_, err := client(signer).Mint(ctx, request)
		Expect(err).NotTo(HaveOccurred())
	})

	It("refuses with no_signing_key when it holds no current key", func(ctx SpecContext) {
		f.m = passportmint.Minted{Payload: payload(issuer, aud, now, now.Add(time.Minute))}
		_, err := client(nil).Mint(ctx, request)
		Expect(err).To(MatchError(passportroute.ErrNoSigningKey))
		Expect(passportroute.Reason(err)).To(Equal("no_signing_key"))
		Expect(f.got).To(BeZero(), "it asks koinon-api for nothing it cannot sign")
	})

	It("gives no passport whose key the key table does not publish", func(ctx SpecContext) {
		f.m = passportmint.Minted{Payload: payload(issuer, aud, now, now.Add(time.Minute))}
		keys.keys = []jws.JWK{newSigner().PublicJWK()}
		p, err := client(signer).Mint(ctx, request)
		Expect(err).To(MatchError(passport.ErrUnknownKey))
		Expect(p.Token).To(BeEmpty())
	})

	DescribeTable("gives the refusal of koinon-api with its reason",
		func(ctx SpecContext, reason string) {
			f.err = passportmint.Refused(reason)
			_, err := client(signer).Mint(ctx, request)
			Expect(err).To(MatchError(passportroute.ErrRefused))
			Expect(passportroute.Reason(err)).To(Equal(reason))
		},
		Entry(nil, passportmint.AgentArchived),
		Entry(nil, passportmint.AgentPaused),
		Entry(nil, passportmint.OverBudget),
		Entry(nil, passportmint.RunEnded),
		Entry(nil, passportmint.ScopeRevoked),
		Entry(nil, passportmint.AudienceRefused),
	)

	It("needs an issuer, a key holder and a verifier", func() {
		base := passportroute.ClientConfig{URL: srvURL, Token: func() (string, error) { return "", nil }, CopyID: copyID}
		for _, mut := range []func(*passportroute.ClientConfig){
			func(c *passportroute.ClientConfig) { c.Keys, c.Verifier = keyHolder{signer}, &passport.Verifier{} },
			func(c *passportroute.ClientConfig) { c.Issuer, c.Verifier = issuer, &passport.Verifier{} },
			func(c *passportroute.ClientConfig) { c.Issuer, c.Keys = issuer, keyHolder{signer} },
		} {
			cfg := base
			mut(&cfg)
			_, err := passportroute.NewClient(cfg)
			Expect(err).To(HaveOccurred())
		}
	})

	It("reads the payload's names exactly", func(ctx SpecContext) {
		// encoding/json alone would read "ISS" as iss.
		f.m = passportmint.Minted{Payload: fmt.Appendf(nil, `{"ISS":%q,"aud":%q,"iat":%d,"exp":%d}`, issuer, aud, now.Unix(), now.Add(time.Minute).Unix())}
		_, err := client(signer).Mint(ctx, request)
		Expect(passportroute.Reason(err)).To(Equal("issuer"))
		var m map[string]any
		Expect(json.Unmarshal(f.m.Payload, &m)).To(Succeed())
	})
})
