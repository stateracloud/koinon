// SPDX-License-Identifier: Apache-2.0

package passportroute_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/passportroute"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/passportmint"
	"github.com/stateracloud/koinon/internal/tokenreview"
)

// keyHolder stands in for the keeper of the passport signing keys (passportkeys.Keeper): the current key and the
// time until which it may sign.
type keyHolder struct {
	mu    sync.Mutex
	s     *jws.PassportSigner
	until time.Time
}

func (k *keyHolder) Watch() (*jws.PassportSigner, time.Time, <-chan struct{}) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.s, k.until, make(chan struct{})
}

func (k *keyHolder) set(s *jws.PassportSigner) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.s = s
}

// swapMinter is a stand-in token service that changes the current key while it builds the payload.
type swapMinter struct {
	minter
	holder *keyHolder
	next   *jws.PassportSigner
}

func (m *swapMinter) Mint(ctx context.Context, r passportmint.MintRequest) (passportmint.Minted, error) {
	m.holder.set(m.next)
	return m.minter.Mint(ctx, r)
}

// codeServer answers every Mint with the refusal code code.
type codeServer struct{ code gwv1.MintRefusal }

func (c codeServer) Mint(context.Context, *gwv1.MintRequest) (*gwv1.MintResponse, error) {
	return &gwv1.MintResponse{Refusal: c.code}, nil
}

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
		holder *keyHolder
		keys   *published
		now    time.Time
		srvURL string
		auth   func(http.Handler) http.Handler
	)
	serve := func(m passportroute.Minter) string {
		GinkgoHelper()
		s, err := passportroute.NewServer(passportroute.ServerConfig{Mint: m, Auth: auth})
		Expect(err).NotTo(HaveOccurred())
		srv := httptest.NewServer(s.Mount()(http.NotFoundHandler()))
		DeferCleanup(srv.Close)
		return srv.URL
	}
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
		return fmt.Appendf(nil, `{"iss":%q,"sub":"koinon:o:a","aud":%q,"iat":%d,"exp":%d,"jti":"AAAAAAAAAAAAAAAAAAAAAA","koinon.dev":{"org":"o","scope":"tools/call","tool":"create_issue"}}`,
			iss, aud, iat.Unix(), exp.Unix())
	}
	var logs *bytes.Buffer
	// changed is the payload of the clock with the change of mut, made on its members.
	changed := func(mut func(top, k map[string]any)) []byte {
		GinkgoHelper()
		var top map[string]any
		Expect(json.Unmarshal(payload(issuer, aud, now, now.Add(time.Minute)), &top)).To(Succeed())
		k, _ := top["koinon.dev"].(map[string]any)
		mut(top, k)
		b, err := json.Marshal(top)
		Expect(err).NotTo(HaveOccurred())
		return b
	}
	client := func(current *jws.PassportSigner) *passportroute.Client {
		GinkgoHelper()
		holder.set(current)
		base, err := passport.NewVerifier(passport.Config{Issuer: issuer, Audience: issuer, Keys: keys, Now: func() time.Time { return now }})
		Expect(err).NotTo(HaveOccurred())
		c, err := passportroute.NewClient(passportroute.ClientConfig{
			URL: srvURL, Token: func() (string, error) { return "koinon_test_not-a-real-token", nil }, CopyID: copyID,
			Issuer: issuer, Keys: holder, Verifier: base, Now: func() time.Time { return now },
			Log: slog.New(slog.NewJSONHandler(logs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		return c
	}
	request := passportroute.Request{Org: "o", Agent: "a", Run: "r", Audience: aud, Scope: "tools/call", Tool: "create_issue"}

	BeforeEach(func() {
		logs = &bytes.Buffer{}
		f = &minter{}
		now = time.Now().Truncate(time.Second)
		signer = newSigner()
		keys = &published{keys: []jws.JWK{signer.PublicJWK()}}
		holder = &keyHolder{until: now.Add(960 * time.Second)}
		auth = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer koinon_test_not-a-real-token" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r.WithContext(podauth.WithIdentity(r.Context(), tokenreview.Identity{PodUID: podUID})))
			})
		}
		srvURL = serve(f)
	})

	It("signs the payload unchanged with the current kid, as a passport that the verifier accepts", func(ctx SpecContext) {
		body := payload(issuer, aud, now, now.Add(300*time.Second))
		f.m = passportmint.Minted{Payload: body}
		p, err := client(signer).Mint(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.got).To(Equal(passportmint.MintRequest{Org: "o", Agent: "a", Run: "r", Audience: aud, Scope: "tools/call", Tool: "create_issue"}))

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
		Entry("another issuer", passportroute.ReasonIssuer, func() []byte { return payload("https://other.example.com", aud, now, now.Add(time.Minute)) }),
		Entry("another audience", passportroute.ReasonAudience, func() []byte { return payload(issuer, "https://evil.example.com/mcp", now, now.Add(time.Minute)) }),
		Entry("an audience list", passportroute.ReasonAudience, func() []byte {
			return fmt.Appendf(nil, `{"iss":%q,"aud":[%q],"iat":%d,"exp":%d,"jti":"x"}`, issuer, aud, now.Unix(), now.Add(time.Minute).Unix())
		}),
		Entry("a lifetime over 900 s", passportroute.ReasonLifetime, func() []byte { return payload(issuer, aud, now, now.Add(901*time.Second)) }),
		Entry("an exp before iat", passportroute.ReasonLifetime, func() []byte { return payload(issuer, aud, now, now.Add(-time.Second)) }),
		Entry("no exp", passportroute.ReasonLifetime, func() []byte {
			return fmt.Appendf(nil, `{"iss":%q,"aud":%q,"iat":%d,"jti":"x"}`, issuer, aud, now.Unix())
		}),
		Entry("an iat more than 60 s ahead of the clock", passportroute.ReasonIssuedAt, func() []byte {
			return payload(issuer, aud, now.Add(61*time.Second), now.Add(120*time.Second))
		}),
		Entry("an iat more than 60 s behind the clock", passportroute.ReasonIssuedAt, func() []byte {
			return payload(issuer, aud, now.Add(-61*time.Second), now.Add(60*time.Second))
		}),
		Entry("an exp equal to iat", passportroute.ReasonLifetime, func() []byte { return payload(issuer, aud, now, now) }),
		Entry("an iat that is a string", passportroute.ReasonLifetime, func() []byte {
			return fmt.Appendf(nil, `{"iss":%q,"aud":%q,"iat":"%d","exp":%d}`, issuer, aud, now.Unix(), now.Add(time.Minute).Unix())
		}),
		Entry("an exp that is null", passportroute.ReasonLifetime, func() []byte {
			return fmt.Appendf(nil, `{"iss":%q,"aud":%q,"iat":%d,"exp":null}`, issuer, aud, now.Unix())
		}),
		Entry("a negative iat (refused for its lifetime)", passportroute.ReasonLifetime, func() []byte {
			return fmt.Appendf(nil, `{"iss":%q,"aud":%q,"iat":-1,"exp":%d}`, issuer, aud, now.Unix())
		}),
		Entry("an exp past the year 36812 (refused for its lifetime)", passportroute.ReasonLifetime, func() []byte {
			return fmt.Appendf(nil, `{"iss":%q,"aud":%q,"iat":%d,"exp":1099511627777}`, issuer, aud, now.Unix())
		}),
		Entry("no JSON object", passportroute.ReasonMalformed, func() []byte { return []byte(`[1]`) }),
		Entry("a member twice", passportroute.ReasonMalformed, func() []byte {
			return fmt.Appendf(nil, `{"iss":%q,"iss":%q,"sub":"koinon:o:a","aud":%q,"iat":%d,"exp":%d,"jti":"AAAAAAAAAAAAAAAAAAAAAA","koinon.dev":{"scope":"tools/call","tool":"create_issue"}}`,
				issuer, issuer, aud, now.Unix(), now.Add(time.Minute).Unix())
		}),
	)

	DescribeTable("accepts a payload at the limits",
		func(ctx SpecContext, body func() []byte) {
			f.m = passportmint.Minted{Payload: body()}
			_, err := client(signer).Mint(ctx, request)
			Expect(err).NotTo(HaveOccurred())
		},
		Entry("an iat 60 s ahead of the clock", func() []byte { return payload(issuer, aud, now.Add(60*time.Second), now.Add(120*time.Second)) }),
		Entry("an iat 60 s behind the clock", func() []byte { return payload(issuer, aud, now.Add(-60*time.Second), now.Add(120*time.Second)) }),
		Entry("a lifetime of 900 s", func() []byte { return payload(issuer, aud, now, now.Add(900*time.Second)) }),
	)

	// RFC 8725 section 3.8 and JWT-SVID: sub is required. The jti is the key of the mint row (P2.6). The scope and the
	// tool are known from the request, so the gateway signs only a payload that names them (D4).
	DescribeTable("signs only a payload with a sub, a jti of 22 characters, and the scope and tool of the request",
		func(ctx SpecContext, reason string, r func() passportroute.Request, mut func(top, k map[string]any)) {
			f.m = passportmint.Minted{Payload: changed(mut)}
			p, err := client(signer).Mint(ctx, r())
			Expect(err).To(MatchError(passportroute.ErrPayload))
			Expect(passportroute.Reason(err)).To(Equal(reason))
			Expect(p.Token).To(BeEmpty())
			Expect(logs.String()).NotTo(ContainSubstring("passport signed"))
		},
		Entry("no sub", passportroute.ReasonSubject, func() passportroute.Request { return request }, func(top, _ map[string]any) { delete(top, "sub") }),
		Entry("an empty sub", passportroute.ReasonSubject, func() passportroute.Request { return request }, func(top, _ map[string]any) { top["sub"] = "" }),
		Entry("a sub that is not a string", passportroute.ReasonSubject, func() passportroute.Request { return request }, func(top, _ map[string]any) { top["sub"] = 7 }),
		Entry("no jti", passportroute.ReasonID, func() passportroute.Request { return request }, func(top, _ map[string]any) { delete(top, "jti") }),
		Entry("a jti of 21 characters", passportroute.ReasonID, func() passportroute.Request { return request }, func(top, _ map[string]any) { top["jti"] = "AAAAAAAAAAAAAAAAAAAAA" }),
		Entry("a jti of 23 characters", passportroute.ReasonID, func() passportroute.Request { return request }, func(top, _ map[string]any) { top["jti"] = "AAAAAAAAAAAAAAAAAAAAAAA" }),
		Entry("a jti out of the base64url alphabet", passportroute.ReasonID, func() passportroute.Request { return request }, func(top, _ map[string]any) { top["jti"] = "AAAAAAAAAAAAAAAAAAAA+/" }),
		Entry("a jti that is not a string", passportroute.ReasonID, func() passportroute.Request { return request }, func(top, _ map[string]any) { top["jti"] = 1 }),
		Entry("another scope", passportroute.ReasonScope, func() passportroute.Request { return request }, func(_, k map[string]any) { k["scope"] = "tools/list" }),
		Entry("no scope", passportroute.ReasonScope, func() passportroute.Request { return request }, func(_, k map[string]any) { delete(k, "scope") }),
		Entry("a scope that is not a string", passportroute.ReasonScope, func() passportroute.Request { return request }, func(_, k map[string]any) { k["scope"] = []string{"tools/call"} }),
		Entry("a scope for a request with none", passportroute.ReasonScope, func() passportroute.Request {
			r := request
			r.Scope, r.Tool = "", ""
			return r
		}, func(_, k map[string]any) { delete(k, "tool") }),
		Entry("another tool", passportroute.ReasonTool, func() passportroute.Request { return request }, func(_, k map[string]any) { k["tool"] = "delete_repo" }),
		Entry("no tool", passportroute.ReasonTool, func() passportroute.Request { return request }, func(_, k map[string]any) { delete(k, "tool") }),
		Entry("a tool for a request with none", passportroute.ReasonTool, func() passportroute.Request {
			r := request
			r.Scope, r.Tool = "tools/list", ""
			return r
		}, func(_, k map[string]any) { k["scope"] = "tools/list" }),
		Entry("a tool that is not a string", passportroute.ReasonTool, func() passportroute.Request { return request }, func(_, k map[string]any) { k["tool"] = 1 }),
		Entry("no claims of Koinon", passportroute.ReasonScope, func() passportroute.Request { return request }, func(top, _ map[string]any) { delete(top, "koinon.dev") }),
		Entry("claims of Koinon that are not an object", passportroute.ReasonMalformed, func() passportroute.Request { return request }, func(top, _ map[string]any) { top["koinon.dev"] = "o" }),
	)

	It("signs a payload with no scope and no tool for a request with none", func(ctx SpecContext) {
		r := request
		r.Scope, r.Tool = "", ""
		f.m = passportmint.Minted{Payload: changed(func(_, k map[string]any) { delete(k, "scope"); delete(k, "tool") })}
		_, err := client(signer).Mint(ctx, r)
		Expect(err).NotTo(HaveOccurred())
	})

	// After a rotation, the log lists the passports that each key signed: one line with the jti and the kid for each
	// signed passport, and never the passport itself.
	It("logs the jti and the kid of each passport that it signs, and not the passport", func(ctx SpecContext) {
		f.m = passportmint.Minted{Payload: payload(issuer, aud, now, now.Add(time.Minute))}
		p, err := client(signer).Mint(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		var line map[string]any
		Expect(json.Unmarshal(logs.Bytes(), &line)).To(Succeed(), "one log line")
		Expect(line).To(HaveKeyWithValue("msg", "passport signed"))
		Expect(line).To(HaveKeyWithValue("jti", "AAAAAAAAAAAAAAAAAAAAAA"))
		Expect(line).To(HaveKeyWithValue("kid", signer.KeyID()))
		Expect(logs.String()).NotTo(ContainSubstring(p.Token))
		Expect(logs.String()).NotTo(ContainSubstring(strings.Split(p.Token, ".")[2]), "no signature")
	})

	It("refuses a payload that expires after the current key may sign, and signs one that expires at that time", func(ctx SpecContext) {
		c := client(signer)
		holder.until = now.Add(200 * time.Second)
		f.m = passportmint.Minted{Payload: payload(issuer, aud, now, now.Add(300*time.Second))}
		_, err := c.Mint(ctx, request)
		Expect(err).To(MatchError(passportroute.ErrPayload))
		Expect(passportroute.Reason(err)).To(Equal(passportroute.ReasonKeyExpiring))
		f.m = passportmint.Minted{Payload: payload(issuer, aud, now, now.Add(200*time.Second))}
		_, err = c.Mint(ctx, request)
		Expect(err).NotTo(HaveOccurred())
	})

	It("signs with the key that is current when koinon-api answers", func(ctx SpecContext) {
		next := newSigner()
		keys.keys = append(keys.keys, next.PublicJWK())
		sm := &swapMinter{holder: holder, next: next}
		sm.m = passportmint.Minted{Payload: payload(issuer, aud, now, now.Add(time.Minute))}
		srvURL = serve(sm)
		p, err := client(signer).Mint(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		parsed, err := jws.ParsePassport(p.Token)
		Expect(err).NotTo(HaveOccurred())
		Expect(parsed.KeyID()).To(Equal(next.KeyID()))
	})

	It("refuses with no_signing_key when the key is dropped while koinon-api answers", func(ctx SpecContext) {
		sm := &swapMinter{holder: holder}
		sm.m = passportmint.Minted{Payload: payload(issuer, aud, now, now.Add(time.Minute))}
		srvURL = serve(sm)
		_, err := client(signer).Mint(ctx, request)
		Expect(passportroute.Reason(err)).To(Equal(passportroute.NoSigningKey))
	})

	It("gives a refusal code that it does not know as unknown", func(ctx SpecContext) {
		srv := connect.NewServer()
		gatewayv1alpha1connect.RegisterGatewayPassportServiceHandler(srv, codeServer{code: gwv1.MintRefusal(99)})
		mux := http.NewServeMux()
		connecthttp.Mount(mux, srv)
		hs := httptest.NewServer(mux)
		DeferCleanup(hs.Close)
		srvURL = hs.URL
		_, err := client(signer).Mint(ctx, request)
		Expect(err).To(MatchError(passportroute.ErrRefused))
		Expect(passportroute.Reason(err)).To(Equal(passportroute.ReasonUnknown))
	})

	It("sends its request to koinon-api only and follows no redirect", func(ctx SpecContext) {
		f.m = passportmint.Minted{Payload: payload(issuer, aud, now, now.Add(time.Minute))}
		var other atomic.Int32
		elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			other.Add(1)
			w.WriteHeader(http.StatusNotFound)
		}))
		DeferCleanup(elsewhere.Close)
		hs := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect))
		DeferCleanup(hs.Close)
		srvURL = hs.URL
		_, err := client(signer).Mint(ctx, request)
		Expect(err).To(HaveOccurred())
		Expect(other.Load()).To(BeZero(), "no request goes to the host of the redirect")
	})

	It("refuses with no_signing_key when it holds no current key", func(ctx SpecContext) {
		f.m = passportmint.Minted{Payload: payload(issuer, aud, now, now.Add(time.Minute))}
		_, err := client(nil).Mint(ctx, request)
		Expect(err).To(MatchError(passportroute.ErrNoSigningKey))
		Expect(passportroute.Reason(err)).To(Equal(passportroute.NoSigningKey))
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
		Entry(nil, passportmint.ApprovalRefused),
	)

	// A request that koinon-api cannot serve (it names no actor of its records) does not pass on a later try: it
	// gets a fixed reason.
	It("gives a request that koinon-api rejects the fixed reason invalid_request", func(ctx SpecContext) {
		f.err = passportmint.ErrInvalidRequest
		_, err := client(signer).Mint(ctx, request)
		Expect(err).To(MatchError(passportroute.ErrRefused))
		Expect(passportroute.Reason(err)).To(Equal(passportroute.ReasonInvalidRequest))
	})

	DescribeTable("needs an issuer that is an origin, a key holder and a verifier",
		func(mut func(*passportroute.ClientConfig), text string) {
			cfg := passportroute.ClientConfig{
				URL: "http://koinon-api.koinon.svc:4318", Token: func() (string, error) { return "", nil }, CopyID: copyID,
				Issuer: issuer, Keys: &keyHolder{}, Verifier: &passport.Verifier{},
			}
			mut(&cfg)
			_, err := passportroute.NewClient(cfg)
			Expect(err).To(MatchError(ContainSubstring(text)))
		},
		Entry("no issuer", func(c *passportroute.ClientConfig) { c.Issuer = "" }, "is not an origin"),
		Entry("an issuer with a path", func(c *passportroute.ClientConfig) { c.Issuer = issuer + "/x" }, "is not an origin"),
		Entry("an issuer with a trailing slash", func(c *passportroute.ClientConfig) { c.Issuer = issuer + "/" }, "is not an origin"),
		Entry("no key holder", func(c *passportroute.ClientConfig) { c.Keys = nil }, "key holder"),
		Entry("no verifier", func(c *passportroute.ClientConfig) { c.Verifier = nil }, "verifier"),
	)

	It("reads the payload's names exactly", func(ctx SpecContext) {
		// encoding/json alone would read "ISS" as iss.
		f.m = passportmint.Minted{Payload: fmt.Appendf(nil, `{"ISS":%q,"aud":%q,"iat":%d,"exp":%d}`, issuer, aud, now.Unix(), now.Add(time.Minute).Unix())}
		_, err := client(signer).Mint(ctx, request)
		Expect(err).To(MatchError(passportroute.ErrPayload))
		Expect(passportroute.Reason(err)).To(Equal(passportroute.ReasonIssuer))
	})
})
