// SPDX-License-Identifier: Apache-2.0

package jws_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"strings"

	"github.com/go-jose/go-jose/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/credkind"
	"github.com/stateracloud/koinon/internal/jws"
)

func ecKey(c elliptic.Curve) *ecdsa.PrivateKey {
	k, err := ecdsa.GenerateKey(c, rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	return k
}

// es256 signs header and payload with key as RFC 7518 section 3.4 says: R and S, each 32 bytes, big-endian.
func es256(key *ecdsa.PrivateKey, header, payload any) string {
	in := b64(header) + "." + b64(payload)
	h := sha256.Sum256([]byte(in))
	r, s, err := ecdsa.Sign(rand.Reader, key, h[:])
	Expect(err).NotTo(HaveOccurred())
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// thumbprint is the RFC 7638 thumbprint of a P-256 JWK with coordinates x and y, made here from the RFC
// text so that it needs no point on the curve.
func thumbprint(x, y string) string {
	sum := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + x + `","y":"` + y + `"}`))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func passportHeader(kid string) map[string]any {
	return map[string]any{"alg": "ES256", "typ": jws.TypePassport, "kid": kid}
}

var _ = Describe("the passport profile", func() {
	var (
		k   *ecdsa.PrivateKey
		s   *jws.PassportSigner
		pay = []byte(`{"iss":"https://koinon.example.com","sub":"s"}`)
	)
	BeforeEach(func() {
		k = ecKey(elliptic.P256())
		var err error
		s, err = jws.NewPassportSigner(k)
		Expect(err).NotTo(HaveOccurred())
	})

	parse := func(tok string) ([]byte, error) {
		p, err := jws.ParsePassport(tok)
		if err != nil {
			return nil, err
		}
		return p.Verify(&k.PublicKey)
	}

	It("signs a payload unchanged and verifies it", func() {
		tok, err := s.Sign(pay)
		Expect(err).NotTo(HaveOccurred())
		p, err := jws.ParsePassport(tok)
		Expect(err).NotTo(HaveOccurred())
		Expect(p.KeyID()).To(Equal(s.KeyID()))
		got, err := p.Verify(&k.PublicKey)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(pay))

		hdr, _ := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[0])
		Expect(hdr).To(MatchJSON(`{"alg":"ES256","typ":"koinon-passport+jwt","kid":"` + s.KeyID() + `"}`))
	})

	It("signs a client assertion with its own typ, which the passport parser refuses (ADR 0096, #1806)", func() {
		a, err := jws.NewClientAssertionSigner(k)
		Expect(err).NotTo(HaveOccurred())
		tok, err := a.Sign(pay)
		Expect(err).NotTo(HaveOccurred())
		hdr, _ := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[0])
		Expect(hdr).To(MatchJSON(`{"alg":"ES256","typ":"client-authentication+jwt","kid":"` + a.KeyID() + `"}`))
		_, err = jws.ParsePassport(tok)
		Expect(err).To(MatchError(jws.ErrType))
		Expect(credkind.IsPassport(tok)).To(BeFalse())
	})

	It("signs a client assertion with no typ for an AS that wants the token endpoint as its audience, which the passport parser refuses too", func() {
		a, err := jws.NewClientAssertionSigner(k)
		Expect(err).NotTo(HaveOccurred())
		tok, err := a.SignUntyped(pay)
		Expect(err).NotTo(HaveOccurred())
		hdr, _ := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[0])
		Expect(hdr).To(MatchJSON(`{"alg":"ES256","kid":"` + a.KeyID() + `"}`))
		_, err = jws.ParsePassport(tok)
		Expect(err).To(MatchError(jws.ErrType))
		Expect(credkind.IsPassport(tok)).To(BeFalse())

		_, err = s.SignUntyped(pay)
		Expect(err).To(HaveOccurred(), "a passport signer never signs without its typ")
	})

	It("uses the typ that the scrub by shape finds", func() {
		Expect(jws.TypePassport).To(Equal(credkind.PassportType))
		tok, _ := s.Sign(pay)
		Expect(credkind.IsPassport(tok)).To(BeTrue())
	})

	It("writes the signature as R||S of 64 bytes, which go-jose reads, and reads what go-jose writes", func() {
		tok, _ := s.Sign(pay)
		sig, err := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[2])
		Expect(err).NotTo(HaveOccurred())
		Expect(sig).To(HaveLen(64))
		js, err := jose.ParseSignedCompact(tok, []jose.SignatureAlgorithm{jose.ES256})
		Expect(err).NotTo(HaveOccurred())
		Expect(js.Verify(&k.PublicKey)).To(Equal(pay))

		gs, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: k},
			(&jose.SignerOptions{}).WithType(jws.TypePassport).WithHeader("kid", s.KeyID()))
		Expect(err).NotTo(HaveOccurred())
		obj, err := gs.Sign(pay)
		Expect(err).NotTo(HaveOccurred())
		gtok, err := obj.CompactSerialize()
		Expect(err).NotTo(HaveOccurred())
		Expect(parse(gtok)).To(Equal(pay))
	})

	It("refuses an ASN.1 signature", func() {
		in := b64(passportHeader(s.KeyID())) + "." + base64.RawURLEncoding.EncodeToString(pay)
		h := sha256.Sum256([]byte(in))
		der, err := ecdsa.SignASN1(rand.Reader, k, h[:])
		Expect(err).NotTo(HaveOccurred())
		_, err = parse(in + "." + base64.RawURLEncoding.EncodeToString(der))
		Expect(err).To(MatchError(jws.ErrSignature))
	})

	It("refuses a signature of another key and a changed payload", func() {
		other, _ := jws.NewPassportSigner(ecKey(elliptic.P256()))
		tok, _ := other.Sign(pay)
		_, err := parse(tok)
		Expect(err).To(MatchError(jws.ErrSignature))

		tok, _ = s.Sign(pay)
		parts := strings.Split(tok, ".")
		parts[1] = b64(map[string]string{"iss": "x"})
		_, err = parse(strings.Join(parts, "."))
		Expect(err).To(MatchError(jws.ErrSignature))
	})

	It("refuses every alg but ES256, none and HMAC with the public key as the secret included", func() {
		pub, _ := k.PublicKey.Bytes()
		jwk, _ := json.Marshal(s.PublicJWK())
		for _, secret := range [][]byte{pub, jwk} {
			in := b64(map[string]any{"alg": "HS256", "typ": jws.TypePassport, "kid": s.KeyID()}) + "." + b64(map[string]string{})
			m := hmac.New(sha256.New, secret)
			m.Write([]byte(in))
			_, err := parse(in + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil)))
			Expect(err).To(MatchError(jws.ErrAlgorithm))
		}
		for _, alg := range []any{"none", "None", "es256", "ES384", "ES512", "RS256", "PS256", "EdDSA", "", 256, nil} {
			h := passportHeader(s.KeyID())
			h["alg"] = alg
			tok := es256(k, h, map[string]string{})
			if alg == "none" {
				tok = tok[:strings.LastIndexByte(tok, '.')+1]
			}
			_, err := parse(tok)
			Expect(err).To(MatchError(jws.ErrAlgorithm), "alg %v", alg)
		}
		h := passportHeader(s.KeyID())
		delete(h, "alg")
		_, err := parse(es256(k, h, map[string]string{}))
		Expect(err).To(MatchError(jws.ErrAlgorithm))
	})

	It("requires the exact passport typ", func() {
		for _, typ := range []any{"JWT", "jwt", "Koinon-Passport+JWT", "application/koinon-passport+jwt", "at+jwt", "", 1} {
			h := passportHeader(s.KeyID())
			h["typ"] = typ
			_, err := parse(es256(k, h, map[string]string{}))
			Expect(err).To(MatchError(jws.ErrType), "typ %v", typ)
		}
		h := passportHeader(s.KeyID())
		delete(h, "typ")
		_, err := parse(es256(k, h, map[string]string{}))
		Expect(err).To(MatchError(jws.ErrType))
	})

	It("refuses a header or a payload with a member name twice, at any depth", func() {
		in := func(hdr, pay string) string {
			return base64.RawURLEncoding.EncodeToString([]byte(hdr)) + "." + base64.RawURLEncoding.EncodeToString([]byte(pay))
		}
		signRaw := func(hdr, pay string) string {
			i := in(hdr, pay)
			h := sha256.Sum256([]byte(i))
			r, sv, err := ecdsa.Sign(rand.Reader, k, h[:])
			Expect(err).NotTo(HaveOccurred())
			sig := make([]byte, 64)
			r.FillBytes(sig[:32])
			sv.FillBytes(sig[32:])
			return i + "." + base64.RawURLEncoding.EncodeToString(sig)
		}
		good := `{"alg":"ES256","typ":"koinon-passport+jwt","kid":"` + s.KeyID() + `"}`
		Expect(parse(signRaw(good, `{"aud":"good"}`))).To(MatchJSON(`{"aud":"good"}`))
		for _, hdr := range []string{
			`{"alg":"none","alg":"ES256","typ":"koinon-passport+jwt","kid":"` + s.KeyID() + `"}`,
			`{"alg":"ES256","typ":"koinon-passport+jwt","kid":"a","kid":"` + s.KeyID() + `"}`,
			`{"alg":"ES256","\u0061lg":"ES256","typ":"koinon-passport+jwt","kid":"` + s.KeyID() + `"}`,
		} {
			_, err := parse(signRaw(hdr, `{"aud":"good"}`))
			Expect(err).To(MatchError(jws.ErrMalformed), hdr)
		}
		for _, pay := range []string{
			`{"aud":"evil","aud":"good"}`, `{"koinon.dev":{"org":"a","org":"b"}}`, `{"act":[{"sub":"a","sub":"b"}]}`,
			`{"a":` + strings.Repeat("[", 70) + strings.Repeat("]", 70) + `}`,
		} {
			_, err := parse(signRaw(good, pay))
			Expect(err).To(MatchError(jws.ErrMalformed), pay)
		}
	})

	It("refuses a line break or any other byte outside base64url and the dots", func() {
		tok, _ := s.Sign(pay)
		Expect(parse(tok)).To(Equal(pay))
		cut := strings.Index(tok, ".") + 5
		for _, c := range []string{"\n", "\r", "\r\n", " ", "\t", "+", "/", "=", "\x00"} {
			_, err := parse(tok[:cut] + c + tok[cut:])
			Expect(err).To(MatchError(jws.ErrMalformed), "%q", c)
		}
	})

	It("reads header names with their exact case only", func() {
		h := map[string]any{"ALG": "ES256", "TYP": jws.TypePassport, "KID": s.KeyID()}
		_, err := parse(es256(k, h, map[string]string{}))
		Expect(err).To(MatchError(jws.ErrAlgorithm))
	})

	It("refuses a header with no kid, a crit or a header that is not a JSON object", func() {
		h := passportHeader("")
		_, err := parse(es256(k, h, map[string]string{}))
		Expect(err).To(MatchError(jws.ErrHeader))
		h = passportHeader(s.KeyID())
		h["kid"] = 7
		_, err = parse(es256(k, h, map[string]string{}))
		Expect(err).To(MatchError(jws.ErrHeader))
		h = passportHeader(s.KeyID())
		h["crit"] = []string{"exp"}
		_, err = parse(es256(k, h, map[string]string{}))
		Expect(err).To(MatchError(jws.ErrHeader))
		_, err = parse(es256(k, []string{"ES256"}, map[string]string{}))
		Expect(err).To(MatchError(jws.ErrMalformed))
	})

	It("never uses a key from the jku, x5u or jwk header, and ignores them", func() {
		attacker := ecKey(elliptic.P256())
		ajwk, err := jws.PublicJWKOf(&attacker.PublicKey)
		Expect(err).NotTo(HaveOccurred())
		h := passportHeader(s.KeyID())
		h["jwk"] = ajwk
		h["jku"] = "https://attacker.example.com/jwks.json"
		h["x5u"] = "https://attacker.example.com/cert.pem"
		_, err = parse(es256(attacker, h, map[string]string{}))
		Expect(err).To(MatchError(jws.ErrSignature))
		Expect(parse(es256(k, h, map[string]string{"sub": "s"}))).To(MatchJSON(`{"sub":"s"}`))
	})

	It("refuses a token that is too long, and does not sign one", func() {
		long := map[string]string{"x": strings.Repeat("a", jws.MaxPassportLen)}
		_, err := jws.ParsePassport(es256(k, passportHeader(s.KeyID()), long))
		Expect(err).To(MatchError(jws.ErrTooLong))
		raw, _ := json.Marshal(long)
		_, err = s.Sign(raw)
		Expect(err).To(MatchError(jws.ErrTooLong))
	})

	It("refuses a token that is not three base64url parts, or whose payload is not a JSON object", func() {
		tok, _ := s.Sign(pay)
		p := strings.Split(tok, ".")
		for bad, want := range map[string]error{
			"":                                      jws.ErrMalformed,
			"a.b":                                   jws.ErrMalformed,
			tok + ".x":                              jws.ErrMalformed,
			p[0] + "==." + p[1] + "." + p[2]:        jws.ErrMalformed,
			p[0] + "." + p[1] + "." + p[2] + "=":    jws.ErrMalformed,
			p[0] + "." + p[1] + ".!!":               jws.ErrMalformed,
			p[0] + "." + b64("x") + "." + p[2]:      jws.ErrMalformed,
			p[0] + "." + b64([]int{1}) + "." + p[2]: jws.ErrMalformed,
			// A signature that is not 64 bytes fails validation (RFC 7518 section 3.4).
			p[0] + "." + p[1] + "." + p[2][:len(p[2])-2]: jws.ErrSignature,
		} {
			_, err := parse(bad)
			Expect(err).To(MatchError(want), bad)
		}
	})

	It("refuses to sign a payload that is not a JSON object, or that has a member name twice", func() {
		for _, p := range []string{
			"", "[]", `"x"`, "{", `{"a":1} {}`, "null",
			`{"aud":"evil","aud":"good"}`, `{"aud":"evil","\u0061ud":"good"}`, `{"koinon.dev":{"org":"a","org":"b"}}`,
			`{"act":[{"sub":"a","sub":"b"}]}`,
		} {
			_, err := s.Sign([]byte(p))
			Expect(err).To(HaveOccurred(), p)
		}
	})

	Describe("keys", func() {
		It("makes the kid as RFC 7638 says, the same as go-jose", func() {
			want, err := (&jose.JSONWebKey{Key: &k.PublicKey}).Thumbprint(crypto.SHA256)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.KeyID()).To(Equal(base64.RawURLEncoding.EncodeToString(want)))
			got, err := jws.Thumbprint(&k.PublicKey)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(s.KeyID()))
		})

		It("publishes the public JWK only, and reads it back", func() {
			j := s.PublicJWK()
			raw, err := json.Marshal(j)
			Expect(err).NotTo(HaveOccurred())
			var m map[string]any
			Expect(json.Unmarshal(raw, &m)).To(Succeed())
			Expect(m).To(HaveLen(7))
			Expect(m).To(HaveKeyWithValue("kty", "EC"))
			Expect(m).To(HaveKeyWithValue("crv", "P-256"))
			Expect(m).To(HaveKeyWithValue("alg", "ES256"))
			Expect(m).To(HaveKeyWithValue("use", "sig"))
			Expect(m).To(HaveKeyWithValue("kid", s.KeyID()))
			Expect(m).NotTo(HaveKey("d"))

			var back jws.JWK
			Expect(json.Unmarshal(raw, &back)).To(Succeed())
			pub, err := back.PublicKey()
			Expect(err).NotTo(HaveOccurred())
			Expect(pub.Equal(&k.PublicKey)).To(BeTrue())
		})

		It("refuses a JWK of another kty, crv, alg or use, a private JWK, and a kid that is not the thumbprint", func() {
			good := s.PublicJWK()
			for name, mut := range map[string]func(*jws.JWK){
				"kty":    func(j *jws.JWK) { j.Kty = "RSA" },
				"crv":    func(j *jws.JWK) { j.Crv = "P-384" },
				"alg":    func(j *jws.JWK) { j.Alg = "RS256" },
				"no alg": func(j *jws.JWK) { j.Alg = "" },
				"use":    func(j *jws.JWK) { j.Use = "enc" },
				"kid":    func(j *jws.JWK) { j.Kid = "k1" },
				"x":      func(j *jws.JWK) { j.X = j.X[:20] },
				// The kid stays the thumbprint of x and y, so only the curve check refuses it.
				"off curve": func(j *jws.JWK) { j.Y = j.X; j.Kid = thumbprint(j.X, j.Y) },
			} {
				j := good
				mut(&j)
				_, err := j.PublicKey()
				Expect(err).To(MatchError(jws.ErrKey), name)
			}
			raw, _ := json.Marshal(good)
			d, _ := k.Bytes()
			priv := strings.Replace(string(raw), `{`, `{"d":"`+base64.RawURLEncoding.EncodeToString(d)+`",`, 1)
			var j jws.JWK
			Expect(json.Unmarshal([]byte(priv), &j)).To(MatchError(jws.ErrKey))
			dup := strings.Replace(string(raw), `{`, `{"crv":"P-384",`, 1)
			Expect(json.Unmarshal([]byte(dup), &j)).To(MatchError(jws.ErrKey))
			Expect(json.Unmarshal([]byte(strings.Replace(string(raw), `"crv"`, `"CRV"`, 1)), &j)).To(Succeed())
			_, err := j.PublicKey()
			Expect(err).To(MatchError(jws.ErrKey))
		})

		It("refuses to sign with a key that is not on P-256", func() {
			for _, c := range []elliptic.Curve{elliptic.P384(), elliptic.P521(), elliptic.P224()} {
				_, err := jws.NewPassportSigner(ecKey(c))
				Expect(err).To(HaveOccurred(), c.Params().Name)
				_, err = jws.Thumbprint(&ecKey(c).PublicKey)
				Expect(err).To(HaveOccurred(), c.Params().Name)
			}
			_, err := jws.NewPassportSigner(nil)
			Expect(err).To(HaveOccurred())
		})

		It("refuses a signature with R or S out of range", func() {
			in := b64(passportHeader(s.KeyID())) + "." + b64(map[string]string{})
			n := elliptic.P256().Params().N
			for _, rs := range [][2]*big.Int{{big.NewInt(0), big.NewInt(1)}, {big.NewInt(1), big.NewInt(0)}, {n, big.NewInt(1)}} {
				sig := make([]byte, 64)
				rs[0].FillBytes(sig[:32])
				rs[1].FillBytes(sig[32:])
				_, err := parse(in + "." + base64.RawURLEncoding.EncodeToString(sig))
				Expect(err).To(MatchError(jws.ErrSignature))
			}
		})
	})
})
