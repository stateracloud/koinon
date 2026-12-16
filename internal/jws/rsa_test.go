// SPDX-License-Identifier: Apache-2.0

package jws_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/jws"
)

// rsaKeyOf makes an RSA key of bits and a self-signed certificate of it.
func rsaKeyOf(bits int) (*rsa.PrivateKey, []byte) {
	GinkgoHelper()
	k, err := rsa.GenerateKey(rand.Reader, bits)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "koinon-test"}, NotBefore: time.Now().Add(-time.Minute),
		NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	Expect(err).NotTo(HaveOccurred())
	return k, der
}

// The RSA client-assertion profile (ADR 0096, amendment of 2026-12-15 for #1931).
var _ = Describe("an RSA client-assertion signer", func() {
	var (
		key  *rsa.PrivateKey
		cert []byte
	)
	BeforeEach(func() { key, cert = rsaKeyOf(2048) })
	payload := []byte(`{"iss":"koinon-client","sub":"koinon-client","aud":"https://as.example.com"}`)

	// split returns the header and the signature of a compact JWS, and its signing input.
	split := func(token string) (map[string]any, []byte, []byte) {
		p := strings.Split(token, ".")
		Expect(p).To(HaveLen(3))
		raw, err := base64.RawURLEncoding.DecodeString(p[0])
		Expect(err).NotTo(HaveOccurred())
		var hdr map[string]any
		Expect(json.Unmarshal(raw, &hdr)).To(Succeed())
		sig, err := base64.RawURLEncoding.DecodeString(p[2])
		Expect(err).NotTo(HaveOccurred())
		return hdr, sig, []byte(p[0] + "." + p[1])
	}

	DescribeTable("signs with its one algorithm, and names the certificate with x5t#S256 and no kid",
		func(alg string, verify func(pub *rsa.PublicKey, h, sig []byte) error, joseAlg jose.SignatureAlgorithm) {
			s, err := jws.NewRSAClientAssertionSigner(key, alg, cert)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.Alg()).To(Equal(alg))
			want, err := jws.RSAThumbprint(&key.PublicKey)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.KeyID()).To(Equal(want))
			token, err := s.Sign(payload)
			Expect(err).NotTo(HaveOccurred())
			hdr, sig, in := split(token)
			sum := sha256.Sum256(cert)
			Expect(hdr).To(Equal(map[string]any{
				"alg": alg, "typ": jws.TypeClientAssertion, "x5t#S256": base64.RawURLEncoding.EncodeToString(sum[:]),
			}))
			h := sha256.Sum256(in)
			Expect(verify(&key.PublicKey, h[:], sig)).To(Succeed())

			By("another JOSE library verifies it with the algorithm, and only with it")
			parsed, err := jose.ParseSignedCompact(token, []jose.SignatureAlgorithm{joseAlg})
			Expect(err).NotTo(HaveOccurred())
			got, err := parsed.Verify(&key.PublicKey)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(payload))

			By("without the typ")
			untyped, err := s.SignUntyped(payload)
			Expect(err).NotTo(HaveOccurred())
			hdr, sig, in = split(untyped)
			Expect(hdr).NotTo(HaveKey("typ"))
			Expect(hdr).To(HaveKey("x5t#S256"))
			h = sha256.Sum256(in)
			Expect(verify(&key.PublicKey, h[:], sig)).To(Succeed())

			By("a passport parser refuses it")
			_, err = jws.ParsePassport(token)
			Expect(err).To(HaveOccurred())
		},
		Entry("PS256", jws.AlgPS256, func(pub *rsa.PublicKey, h, sig []byte) error {
			return rsa.VerifyPSS(pub, crypto.SHA256, h, sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		}, jose.PS256),
		Entry("RS256", jws.AlgRS256, func(pub *rsa.PublicKey, h, sig []byte) error {
			return rsa.VerifyPKCS1v15(pub, crypto.SHA256, h, sig)
		}, jose.RS256),
	)

	It("refuses a key under 2048 bits, an algorithm that is not PS256 or RS256, and the certificate of another key", func() {
		short, shortCert := rsaKeyOf(2047)
		_, err := jws.NewRSAClientAssertionSigner(short, jws.AlgPS256, shortCert)
		Expect(err).To(MatchError(jws.ErrRSAKey))
		_, err = jws.RSAPublicJWKOf(&short.PublicKey, jws.AlgPS256)
		Expect(err).To(MatchError(jws.ErrRSAKey))
		for _, alg := range []string{jws.AlgES256, "RS384", "none", ""} {
			_, err = jws.NewRSAClientAssertionSigner(key, alg, cert)
			Expect(err).To(MatchError(jws.ErrRSAKey), alg)
		}
		_, other := rsaKeyOf(2048)
		_, err = jws.NewRSAClientAssertionSigner(key, jws.AlgPS256, other)
		Expect(err).To(MatchError(jws.ErrRSAKey))
	})

	It("writes and reads the public JWK with its RFC 7638 kid, and refuses a JWK under 2048 bits or with a private member", func() {
		j, err := jws.RSAPublicJWKOf(&key.PublicKey, jws.AlgRS256)
		Expect(err).NotTo(HaveOccurred())
		Expect(j.Kty).To(Equal("RSA"))
		Expect(j.Use).To(Equal("sig"))
		raw, err := json.Marshal(j)
		Expect(err).NotTo(HaveOccurred())
		var back jws.RSAJWK
		Expect(json.Unmarshal(raw, &back)).To(Succeed())
		pub, err := back.PublicKey()
		Expect(err).NotTo(HaveOccurred())
		Expect(pub.Equal(&key.PublicKey)).To(BeTrue())

		By("the RFC 7638 thumbprint of RFC 7638 section 3.1, as go-jose computes it")
		tp, err := (&jose.JSONWebKey{Key: &key.PublicKey}).Thumbprint(crypto.SHA256)
		Expect(err).NotTo(HaveOccurred())
		Expect(j.Kid).To(Equal(base64.RawURLEncoding.EncodeToString(tp)))

		short, _ := rsaKeyOf(2047)
		bad := j
		bad.N = base64.RawURLEncoding.EncodeToString(short.N.Bytes())
		bad.Kid, err = jws.RSAThumbprint(&short.PublicKey)
		Expect(err).NotTo(HaveOccurred())
		_, err = bad.PublicKey()
		Expect(err).To(MatchError(jws.ErrRSAKey))

		withD := strings.Replace(string(raw), `"kty"`, `"d":"AQAB","kty"`, 1)
		Expect(json.Unmarshal([]byte(withD), &back)).To(MatchError(jws.ErrRSAKey))
		es := j
		es.Alg = jws.AlgES256
		_, err = es.PublicKey()
		Expect(err).To(MatchError(jws.ErrRSAKey))
	})
})
