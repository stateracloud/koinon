// SPDX-License-Identifier: Apache-2.0

package jws_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/jws"
)

type claims struct {
	Sub string `json:"sub"`
}

func key(b byte) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed([]byte(strings.Repeat(string(rune('a'+b)), ed25519.SeedSize)))
}

func b64(v any) string {
	j, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(j)
}

var _ = Describe("jws", func() {
	var (
		k   ed25519.PrivateKey
		s   *jws.Signer
		ver *jws.Verifier
	)
	BeforeEach(func() {
		k = key(1)
		var err error
		s, err = jws.NewSigner("k1", k)
		Expect(err).NotTo(HaveOccurred())
		ver, err = jws.NewVerifier(map[string]ed25519.PublicKey{"k1": s.PublicKey()}, 0)
		Expect(err).NotTo(HaveOccurred())
	})

	It("signs and verifies a token", func() {
		tok, err := s.Sign(claims{Sub: "x"})
		Expect(err).NotTo(HaveOccurred())
		var c claims
		Expect(ver.Verify(tok, &c)).To(Succeed())
		Expect(c.Sub).To(Equal("x"))
		Expect(s.KeyID()).To(Equal("k1"))
	})

	It("refuses a key id that is not in the set", func() {
		other, _ := jws.NewSigner("k2", key(2))
		tok, _ := other.Sign(claims{})
		Expect(ver.Verify(tok, &claims{})).To(MatchError(jws.ErrUnknownKey))
	})

	It("refuses a token that another key signed under a known kid", func() {
		other, _ := jws.NewSigner("k1", key(2))
		tok, _ := other.Sign(claims{})
		Expect(ver.Verify(tok, &claims{})).To(MatchError(jws.ErrSignature))
	})

	It("verifies with any key of the set", func() {
		o, _ := jws.NewSigner("k2", key(2))
		v, err := jws.NewVerifier(map[string]ed25519.PublicKey{"k1": s.PublicKey(), "k2": o.PublicKey()}, 0)
		Expect(err).NotTo(HaveOccurred())
		t1, _ := s.Sign(claims{})
		t2, _ := o.Sign(claims{})
		Expect(v.Verify(t1, &claims{})).To(Succeed())
		Expect(v.Verify(t2, &claims{})).To(Succeed())
	})

	It("refuses alg none and HMAC", func() {
		for _, alg := range []string{"none", "HS256"} {
			tok := b64(map[string]string{"alg": alg, "kid": "k1", "typ": "JWT"}) + "." + b64(claims{}) + "."
			if alg == "HS256" {
				tok += "AAAA"
			}
			Expect(ver.Verify(tok, &claims{})).To(MatchError(jws.ErrMalformed), alg)
		}
	})

	It("refuses a typ that is present and is not JWT", func() {
		hdr := b64(map[string]string{"alg": "EdDSA", "kid": "k1", "typ": "at+jwt"})
		pay := b64(claims{})
		sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(k, []byte(hdr+"."+pay)))
		Expect(ver.Verify(hdr+"."+pay+"."+sig, &claims{})).To(MatchError(jws.ErrHeader))
	})

	It("accepts a token with no typ", func() {
		hdr := b64(map[string]string{"alg": "EdDSA", "kid": "k1"})
		pay := b64(claims{Sub: "y"})
		sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(k, []byte(hdr+"."+pay)))
		var c claims
		Expect(ver.Verify(hdr+"."+pay+"."+sig, &c)).To(Succeed())
		Expect(c.Sub).To(Equal("y"))
	})

	It("refuses a token of more than one signature", func() {
		hdr := b64(map[string]string{"alg": "EdDSA", "kid": "k1"})
		pay := b64(claims{})
		sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(k, []byte(hdr+"."+pay)))
		one := map[string]string{"protected": hdr, "signature": sig}
		j, _ := json.Marshal(map[string]any{"payload": pay, "signatures": []any{one, one}})
		Expect(ver.Verify(string(j), &claims{})).To(HaveOccurred())
	})

	It("refuses a token that is too long and a token that is garbage", func() {
		v, _ := jws.NewVerifier(map[string]ed25519.PublicKey{"k1": s.PublicKey()}, 50)
		tok, _ := s.Sign(claims{Sub: strings.Repeat("a", 100)})
		Expect(v.Verify(tok, &claims{})).To(MatchError(jws.ErrTooLong))
		Expect(ver.Verify("not.a.token", &claims{})).To(MatchError(jws.ErrMalformed))
	})

	It("refuses a bad signer and a bad verifier", func() {
		_, err := jws.NewSigner("", k)
		Expect(err).To(HaveOccurred())
		_, err = jws.NewSigner("k", ed25519.PrivateKey("short"))
		Expect(err).To(HaveOccurred())
		_, err = jws.NewVerifier(nil, 0)
		Expect(err).To(HaveOccurred())
		_, err = jws.NewVerifier(map[string]ed25519.PublicKey{"k": {1}}, 0)
		Expect(err).To(HaveOccurred())
	})

	Describe("CheckTimes", func() {
		now := time.Unix(1000, 0)
		It("applies the clock rule", func() {
			skew := 5 * time.Second
			Expect(jws.CheckTimes(now, now, now.Add(time.Minute), skew)).To(Succeed())
			Expect(jws.CheckTimes(now, now, now.Add(-skew), skew)).To(MatchError(jws.ErrExpired))
			Expect(jws.CheckTimes(now, now, now.Add(-skew+time.Second), skew)).To(Succeed())
			Expect(jws.CheckTimes(now, now.Add(skew+time.Second), now.Add(time.Minute), skew)).To(MatchError(jws.ErrNotYet))
			Expect(jws.CheckTimes(now, now.Add(skew), now.Add(time.Minute), skew)).To(Succeed())
		})
	})

	Describe("parsers", func() {
		It("reads a seed and refuses a bad one", func() {
			seed := strings.Repeat("ab", 32)
			got, err := jws.ParseSeed(" " + seed + "\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(HaveLen(ed25519.PrivateKeySize))
			for _, bad := range []string{"", "zz", seed[:62], seed + "00"} {
				_, err := jws.ParseSeed(bad)
				Expect(err).To(HaveOccurred(), bad)
				if len(bad) > 3 {
					Expect(err.Error()).NotTo(ContainSubstring(bad))
				}
			}
		})
		It("round-trips a PEM public key and refuses other text", func() {
			pem, err := jws.MarshalPublicKey(s.PublicKey())
			Expect(err).NotTo(HaveOccurred())
			got, err := jws.ParsePublicKey(pem)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Equal(s.PublicKey())).To(BeTrue())
			_, err = jws.ParsePublicKey(append(pem, []byte("extra")...))
			Expect(err).To(HaveOccurred())
			_, err = jws.ParsePublicKey([]byte("junk"))
			Expect(err).To(HaveOccurred())
		})
	})
})
