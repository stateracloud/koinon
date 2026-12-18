// SPDX-License-Identifier: Apache-2.0

package passport_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/keycache"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/passport/passporttest"
)

const (
	issuer   = "https://koinon.example.com"
	audience = "https://mcp.example.com/mcp"
)

func b64(v any) string {
	j, err := json.Marshal(v)
	Expect(err).NotTo(HaveOccurred())
	return base64.RawURLEncoding.EncodeToString(j)
}

// sign makes a token with any header and claims, ES256 as RFC 7518 section 3.4 says.
func sign(key *ecdsa.PrivateKey, header, claims any) string {
	in := b64(header) + "." + b64(claims)
	h := sha256.Sum256([]byte(in))
	r, s, err := ecdsa.Sign(rand.Reader, key, h[:])
	Expect(err).NotTo(HaveOccurred())
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newKey() (*ecdsa.PrivateKey, *jws.PassportSigner) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	s, err := jws.NewPassportSigner(k)
	Expect(err).NotTo(HaveOccurred())
	return k, s
}

var _ = Describe("Verifier", func() {
	var (
		ctx  context.Context
		clk  *clock
		key  *ecdsa.PrivateKey
		sig  *jws.PassportSigner
		keys *passporttest.Keys
		v    *passport.Verifier
	)

	claims := func() map[string]any {
		now := clk.Now().Unix()
		return map[string]any{
			"iss": issuer, "sub": "Zb4c", "aud": audience, "iat": now, "exp": now + 300, "jti": "qH3wqH3wqH3wqH3wqH3w-_",
			"koinon.dev": map[string]any{"org": "u7Kd", "agent_version": 7},
		}
	}
	header := func(kid string) map[string]any {
		return map[string]any{"alg": "ES256", "typ": jws.TypePassport, "kid": kid}
	}
	mint := func(c map[string]any) string {
		raw, err := json.Marshal(c)
		Expect(err).NotTo(HaveOccurred())
		tok, err := sig.Sign(raw)
		Expect(err).NotTo(HaveOccurred())
		return tok
	}
	verify := func(tok string) error {
		_, err := v.Verify(ctx, tok)
		return err
	}

	BeforeEach(func() {
		ctx = context.Background()
		clk = &clock{t: time.Unix(1765360800, 0)}
		key, sig = newKey()
		keys = passporttest.NewKeys(sig.PublicJWK())
		var err error
		v, err = passport.NewVerifier(passport.Config{Issuer: issuer, Audience: audience, Keys: keys, Now: clk.Now})
		Expect(err).NotTo(HaveOccurred())
	})

	It("accepts a good passport and returns its claims", func() {
		c := claims()
		got, err := v.Verify(ctx, mint(c))
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Issuer).To(Equal(issuer))
		Expect(got.Subject).To(Equal("Zb4c"))
		Expect(got.Audience).To(Equal(audience))
		Expect(got.ID).To(Equal("qH3wqH3wqH3wqH3wqH3w-_"))
		Expect(got.IssuedAt).To(Equal(clk.Now()))
		Expect(got.Expiry).To(Equal(clk.Now().Add(300 * time.Second)))
		Expect(got.KeyID).To(Equal(sig.KeyID()))
		raw, _ := json.Marshal(c)
		Expect(got.Payload).To(MatchJSON(raw))
		Expect(keys.Reads()).To(Equal(1))
	})

	Describe("the algorithm", func() {
		It("refuses alg none, and reads no key for it", func() {
			tok := b64(map[string]any{"alg": "none", "typ": jws.TypePassport, "kid": sig.KeyID()}) + "." + b64(claims()) + "."
			Expect(verify(tok)).To(MatchError(passport.ErrAlgorithm))
			Expect(keys.Reads()).To(Equal(0))
		})

		It("refuses HS256 with the public key as the HMAC secret", func() {
			pub, _ := key.PublicKey.Bytes()
			jwk, _ := json.Marshal(sig.PublicJWK())
			for _, secret := range [][]byte{pub, jwk, []byte(sig.PublicJWK().X)} {
				in := b64(map[string]any{"alg": "HS256", "typ": jws.TypePassport, "kid": sig.KeyID()}) + "." + b64(claims())
				m := hmac.New(sha256.New, secret)
				m.Write([]byte(in))
				Expect(verify(in + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil)))).To(MatchError(passport.ErrAlgorithm))
			}
		})

		It("refuses every other alg", func() {
			for _, alg := range []string{"ES384", "ES512", "RS256", "PS256", "EdDSA", "es256"} {
				h := header(sig.KeyID())
				h["alg"] = alg
				Expect(verify(sign(key, h, claims()))).To(MatchError(passport.ErrAlgorithm), alg)
			}
		})

		It("refuses a guest API token of the Ed25519 profile", func() {
			es, err := jws.NewSigner(sig.KeyID(), ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)))
			Expect(err).NotTo(HaveOccurred())
			tok, err := es.Sign(claims())
			Expect(err).NotTo(HaveOccurred())
			Expect(verify(tok)).To(MatchError(passport.ErrAlgorithm))
		})
	})

	Describe("the header", func() {
		It("requires the exact passport typ", func() {
			for _, typ := range []string{"JWT", "at+jwt", "application/koinon-passport+jwt", ""} {
				h := header(sig.KeyID())
				h["typ"] = typ
				Expect(verify(sign(key, h, claims()))).To(MatchError(passport.ErrType), typ)
			}
		})

		It("never fetches or uses a key from jku, x5u or jwk", func() {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			DeferCleanup(srv.Close)

			attacker, asig := newKey()
			for _, kid := range []string{asig.KeyID(), sig.KeyID()} {
				h := header(kid)
				h["jwk"] = asig.PublicJWK()
				h["jku"] = srv.URL + "/jwks.json"
				h["x5u"] = srv.URL + "/cert.pem"
				err := verify(sign(attacker, h, claims()))
				if kid == sig.KeyID() {
					Expect(err).To(MatchError(passport.ErrSignature))
				} else {
					Expect(err).To(MatchError(passport.ErrUnknownKey))
				}
			}
			// The keys of the key set still sign with these header members, which are ignored.
			h := header(sig.KeyID())
			h["jku"] = srv.URL + "/jwks.json"
			Expect(verify(sign(key, h, claims()))).To(Succeed())
			Expect(hits.Load()).To(BeZero())
		})

		It("refuses a passport with no kid", func() {
			Expect(verify(sign(key, header(""), claims()))).To(MatchError(passport.ErrHeader))
			Expect(keys.Reads()).To(Equal(0))
		})

		It("refuses a passport that is too long, and a token that is not a JWS", func() {
			c := claims()
			c["pad"] = strings.Repeat("a", jws.MaxPassportLen)
			Expect(verify(sign(key, header(sig.KeyID()), c))).To(MatchError(passport.ErrTooLong))
			Expect(verify("not.a.passport")).To(MatchError(passport.ErrMalformed))
		})
	})

	Describe("the key set", func() {
		It("uses no JWK of another curve, alg or kty", func() {
			for name, mut := range map[string]func(*jws.JWK){
				"crv P-384":        func(j *jws.JWK) { j.Crv = "P-384" },
				"alg ES384":        func(j *jws.JWK) { j.Alg = "ES384" },
				"alg RS256":        func(j *jws.JWK) { j.Alg = "RS256" },
				"kty OKP":          func(j *jws.JWK) { j.Kty = "OKP" },
				"kid not its hash": func(j *jws.JWK) { j.Kid = "k1" },
			} {
				j := sig.PublicJWK()
				mut(&j)
				keys.Set(j)
				clk.Add(passport.KeyMaxAge)
				h := header(j.Kid)
				Expect(verify(sign(key, h, claims()))).To(MatchError(passport.ErrUnknownKey), name)
			}
		})

		It("uses no key of another curve that claims to be P-256", func() {
			k384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
			Expect(err).NotTo(HaveOccurred())
			_, err = jws.PublicJWKOf(&k384.PublicKey)
			Expect(err).To(MatchError(jws.ErrKey))
			pt, _ := k384.PublicKey.Bytes()
			j := sig.PublicJWK()
			j.X = base64.RawURLEncoding.EncodeToString(pt[1:49])
			j.Y = base64.RawURLEncoding.EncodeToString(pt[49:])
			keys.Set(j)
			clk.Add(passport.KeyMaxAge)
			Expect(verify(mint(claims()))).To(MatchError(passport.ErrUnknownKey))
		})

		It("refuses a passport of a key that is not in the set", func() {
			_, other := newKey()
			sig = other
			Expect(verify(mint(claims()))).To(MatchError(passport.ErrUnknownKey))
		})

		It("reads the keys again for an unknown kid at most once a minute", func() {
			Expect(verify(mint(claims()))).To(Succeed())
			Expect(keys.Reads()).To(Equal(1))

			_, next := newKey()
			keys.Set(sig.PublicJWK(), next.PublicJWK())
			sig = next

			clk.Add(30 * time.Second)
			Expect(verify(mint(claims()))).To(MatchError(passport.ErrUnknownKey))
			Expect(verify(mint(claims()))).To(MatchError(passport.ErrUnknownKey))
			Expect(keys.Reads()).To(Equal(1), "no second read within the minute")

			clk.Add(30 * time.Second)
			Expect(verify(mint(claims()))).To(Succeed())
			Expect(keys.Reads()).To(Equal(2), "one read after the minute")
			Expect(verify(mint(claims()))).To(Succeed())
			Expect(keys.Reads()).To(Equal(2))
		})

		It("lets a request that waits for the read in flight leave when its context ends", func() {
			Expect(verify(mint(claims()))).To(Succeed())
			clk.Add(passport.KeyMaxAge)
			keys.Block()
			DeferCleanup(keys.Unblock)
			tok := mint(claims())
			go func() { _ = verify(tok) }()
			Eventually(keys.Waiting).Should(Equal(1))
			ended, cancel := context.WithCancel(context.Background())
			cancel()
			_, err := v.Verify(ended, tok)
			Expect(err).To(MatchError(passport.ErrUnavailable))
			Expect(err).To(MatchError(context.Canceled))
		})

		It("stops using a key that left the set after KeyMaxAge", func() {
			tok := mint(claims())
			Expect(verify(tok)).To(Succeed())
			keys.Set()
			clk.Add(passport.KeyMaxAge - time.Second)
			Expect(verify(tok)).To(Succeed())
			clk.Add(time.Second)
			Expect(verify(tok)).To(MatchError(passport.ErrUnknownKey))
			Expect(keys.Reads()).To(Equal(2))
		})

		It("refuses with ErrUnavailable when the keys cannot be read, and reads again after the minute", func() {
			keys.Fail(errors.New("database is down"))
			tok := mint(claims())
			err := verify(tok)
			Expect(err).To(MatchError(passport.ErrUnavailable))
			Expect(err).To(MatchError(ContainSubstring("database is down")), "the error of the read is kept")
			Expect(errors.Is(err, passport.ErrInvalid)).To(BeFalse())
			Expect(passport.Reason(err)).To(Equal("unavailable"))
			Expect(verify(tok)).To(MatchError(passport.ErrUnavailable))
			Expect(keys.Reads()).To(Equal(1))

			keys.Fail(nil)
			clk.Add(passport.KeyRefetchInterval)
			Expect(verify(tok)).To(Succeed())
			Expect(keys.Reads()).To(Equal(2))
		})

		It("takes a read error that wraps the cache's unknown-key error as unavailable, not as an unknown key", func() {
			keys.Fail(fmt.Errorf("koinon test: %w", keycache.ErrUnknownKey))
			err := verify(mint(claims()))
			Expect(err).To(MatchError(passport.ErrUnavailable))
			Expect(err).NotTo(MatchError(passport.ErrUnknownKey))
		})

		It("refuses with ErrUnavailable when the keys are stale and a read fails", func() {
			tok := mint(claims())
			Expect(verify(tok)).To(Succeed())
			keys.Fail(errors.New("database is down"))
			clk.Add(passport.KeyMaxAge)
			Expect(verify(tok)).To(MatchError(passport.ErrUnavailable))
		})
	})

	Describe("the claims", func() {
		It("refuses another iss", func() {
			for _, iss := range []any{"https://other.example.com", issuer + "/", nil, 1} {
				c := claims()
				c["iss"] = iss
				Expect(verify(mint(c))).To(MatchError(passport.ErrIssuer), "%v", iss)
			}
		})

		It("refuses an aud that is not exactly the one expected audience", func() {
			for _, aud := range []any{"https://other.example.com/mcp", []string{audience}, []string{audience, "https://x"}, "*", nil} {
				c := claims()
				c["aud"] = aud
				Expect(verify(mint(c))).To(MatchError(passport.ErrAudience), "%v", aud)
			}
		})

		It("checks another audience with WithAudience, on the same keys", func() {
			other, err := v.WithAudience("https://koinon.example.com/tools")
			Expect(err).NotTo(HaveOccurred())
			c := claims()
			c["aud"] = "https://koinon.example.com/tools"
			_, err = other.Verify(ctx, mint(c))
			Expect(err).NotTo(HaveOccurred())
			Expect(verify(mint(c))).To(MatchError(passport.ErrAudience))
			Expect(keys.Reads()).To(Equal(1))
		})

		It("accepts exp up to 60 s in the past, and refuses it beyond", func() {
			c := claims()
			c["iat"] = clk.Now().Add(-300 * time.Second).Unix()
			c["exp"] = clk.Now().Add(-59 * time.Second).Unix()
			Expect(verify(mint(c))).To(Succeed())
			c["exp"] = clk.Now().Add(-60 * time.Second).Unix()
			Expect(verify(mint(c))).To(MatchError(passport.ErrExpired))
			c["exp"] = clk.Now().Add(-61 * time.Second).Unix()
			Expect(verify(mint(c))).To(MatchError(passport.ErrExpired))
		})

		It("accepts iat and nbf up to 60 s in the future, and refuses them beyond", func() {
			for _, name := range []string{"iat", "nbf"} {
				c := claims()
				c[name] = clk.Now().Add(60 * time.Second).Unix()
				Expect(verify(mint(c))).To(Succeed(), name)
				c[name] = clk.Now().Add(61 * time.Second).Unix()
				Expect(verify(mint(c))).To(MatchError(passport.ErrNotYetValid), name)
			}
		})

		It("refuses a passport with no exp or iat, or a lifetime over 900 s", func() {
			for _, name := range []string{"exp", "iat"} {
				c := claims()
				delete(c, name)
				Expect(verify(mint(c))).To(MatchError(passport.ErrLifetime), name)
			}
			c := claims()
			c["exp"] = clk.Now().Add(901 * time.Second).Unix()
			Expect(verify(mint(c))).To(MatchError(passport.ErrLifetime))
			c["exp"] = clk.Now().Add(900 * time.Second).Unix()
			Expect(verify(mint(c))).To(Succeed())
			c["exp"] = c["iat"]
			Expect(verify(mint(c))).To(MatchError(passport.ErrLifetime))
			for _, bad := range []any{"1765360800", -1, 1e300, true, nil} {
				c := claims()
				c["exp"] = bad
				Expect(verify(mint(c))).To(MatchError(passport.ErrLifetime), "%v", bad)
			}
		})

		// RFC 8725 section 3.8 and JWT-SVID: sub is required. jti is the key of the mint row (P2.6, P5.2).
		It("refuses a passport with no sub, or a sub that is not a string or is empty", func() {
			c := claims()
			delete(c, "sub")
			Expect(verify(mint(c))).To(MatchError(passport.ErrSubject))
			for _, bad := range []any{"", 7, true, nil, []string{"Zb4c"}, map[string]any{}} {
				c := claims()
				c["sub"] = bad
				Expect(verify(mint(c))).To(MatchError(passport.ErrSubject), "%v", bad)
			}
		})

		It("refuses a passport whose jti is not 22 characters of base64url", func() {
			c := claims()
			delete(c, "jti")
			Expect(verify(mint(c))).To(MatchError(passport.ErrID))
			for _, bad := range []any{
				"", "qH3w", "qH3wqH3wqH3wqH3wqH3w-", "qH3wqH3wqH3wqH3wqH3w-_A", "qH3wqH3wqH3wqH3wqH3w+/",
				"qH3wqH3wqH3wqH3wqH3w=_", "qH3wqH3wqH3wqH3wqH3w é", 7, nil, true,
			} {
				c := claims()
				c["jti"] = bad
				Expect(verify(mint(c))).To(MatchError(passport.ErrID), "%v", bad)
			}
		})

		It("refuses a payload with a member name twice", func() {
			raw := `{"iss":"` + issuer + `","aud":"https://evil.example.com","aud":"` + audience + `",` +
				`"iat":` + itoa(clk.Now().Unix()) + `,"exp":` + itoa(clk.Now().Unix()+300) + `}`
			in := b64(header(sig.KeyID())) + "." + base64.RawURLEncoding.EncodeToString([]byte(raw))
			h := sha256.Sum256([]byte(in))
			r, s, err := ecdsa.Sign(rand.Reader, key, h[:])
			Expect(err).NotTo(HaveOccurred())
			sg := make([]byte, 64)
			r.FillBytes(sg[:32])
			s.FillBytes(sg[32:])
			Expect(verify(in + "." + base64.RawURLEncoding.EncodeToString(sg))).To(MatchError(passport.ErrMalformed))
			_, err = sig.Sign([]byte(raw))
			Expect(err).To(HaveOccurred())
		})

		It("reads claim names with their exact case only", func() {
			c := claims()
			delete(c, "iss")
			c["ISS"] = issuer
			Expect(verify(mint(c))).To(MatchError(passport.ErrIssuer))
		})
	})

	It("gives each refusal a fixed reason that matches ErrInvalid", func() {
		for err, reason := range map[error]string{
			passport.ErrTooLong: "too_long", passport.ErrMalformed: "malformed", passport.ErrAlgorithm: "alg",
			passport.ErrType: "typ", passport.ErrHeader: "header", passport.ErrUnknownKey: "unknown_key",
			passport.ErrSignature: "signature", passport.ErrIssuer: "issuer", passport.ErrAudience: "audience",
			passport.ErrExpired: "expired", passport.ErrNotYetValid: "not_yet_valid", passport.ErrLifetime: "lifetime",
			passport.ErrSubject: "subject", passport.ErrID: "jti",
		} {
			Expect(errors.Is(err, passport.ErrInvalid)).To(BeTrue(), reason)
			Expect(passport.Reason(err)).To(Equal(reason))
		}
		Expect(passport.Reason(nil)).To(BeEmpty())
		Expect(passport.Reason(errors.New("x"))).To(Equal("invalid"))
	})

	It("refuses a config with no issuer, an issuer that is not an origin, no audience or no key source", func() {
		for name, cfg := range map[string]passport.Config{
			"no issuer":   {Audience: audience, Keys: keys},
			"issuer path": {Issuer: issuer + "/x", Audience: audience, Keys: keys},
			"issuer ftp":  {Issuer: "ftp://koinon.example.com", Audience: audience, Keys: keys},
			"no audience": {Issuer: issuer, Keys: keys},
			"no keys":     {Issuer: issuer, Audience: audience},
		} {
			_, err := passport.NewVerifier(cfg)
			Expect(err).To(HaveOccurred(), name)
		}
		_, err := v.WithAudience("")
		Expect(err).To(HaveOccurred())
	})
})

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
