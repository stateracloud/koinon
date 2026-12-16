// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/mcpsignin"
)

// A client assertion of private_key_jwt (RFC 7523 section 3; ADR 0096, amendment of 2026-12-14, item 4).
var _ = Describe("a client assertion", func() {
	var signer *jws.PassportSigner
	now := time.Unix(1_800_000_000, 0)
	in := func() mcpsignin.ClientAssertionInput {
		return mcpsignin.ClientAssertionInput{ClientID: "koinon-client", Audience: "https://as.example.com", Alg: jws.AlgES256, Now: now}
	}
	BeforeEach(func() {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		signer, err = jws.NewClientAssertionSigner(key)
		Expect(err).NotTo(HaveOccurred())
	})

	// parts decodes the header and the claims of a compact JWS and checks its ES256 signature with the signer's key.
	parts := func(token string) (map[string]any, map[string]any) {
		p := strings.Split(token, ".")
		Expect(p).To(HaveLen(3))
		dec := func(s string) map[string]any {
			raw, err := base64.RawURLEncoding.DecodeString(s)
			Expect(err).NotTo(HaveOccurred())
			var m map[string]any
			Expect(json.Unmarshal(raw, &m)).To(Succeed())
			return m
		}
		sig, err := base64.RawURLEncoding.DecodeString(p[2])
		Expect(err).NotTo(HaveOccurred())
		Expect(sig).To(HaveLen(64))
		pub, err := signer.PublicJWK().PublicKey()
		Expect(err).NotTo(HaveOccurred())
		h := sha256.Sum256([]byte(p[0] + "." + p[1]))
		Expect(ecdsa.Verify(pub, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))).To(BeTrue())
		return dec(p[0]), dec(p[1])
	}

	It("has the client as iss and sub, the audience, a jti, iat and an exp 60 s later, signed with the assertion typ", func() {
		token, err := mcpsignin.BuildClientAssertion(signer, in())
		Expect(err).NotTo(HaveOccurred())
		hdr, claims := parts(token)
		Expect(hdr).To(Equal(map[string]any{"alg": "ES256", "typ": jws.TypeClientAssertion, "kid": signer.KeyID()}))
		Expect(claims).To(HaveKeyWithValue("iss", "koinon-client"))
		Expect(claims).To(HaveKeyWithValue("sub", "koinon-client"))
		Expect(claims).To(HaveKeyWithValue("aud", "https://as.example.com"))
		Expect(claims).To(HaveKeyWithValue("iat", BeNumerically("==", now.Unix())))
		Expect(claims).To(HaveKeyWithValue("exp", BeNumerically("==", now.Unix()+60)))
		Expect(claims).To(HaveKeyWithValue("jti", MatchRegexp(`^[A-Za-z0-9_-]{22}$`)))
		Expect(claims).To(HaveLen(6))
	})

	It("uses the audience and the lifetime that it gets", func() {
		i := in()
		i.Audience = "https://as.example.com/oauth/token"
		i.Lifetime = 30 * time.Second
		token, err := mcpsignin.BuildClientAssertion(signer, i)
		Expect(err).NotTo(HaveOccurred())
		_, claims := parts(token)
		Expect(claims).To(HaveKeyWithValue("aud", "https://as.example.com/oauth/token"))
		Expect(claims).To(HaveKeyWithValue("exp", BeNumerically("==", now.Unix()+30)))
	})

	It("leaves the typ out with NoType", func() {
		i := in()
		i.NoType = true
		token, err := mcpsignin.BuildClientAssertion(signer, i)
		Expect(err).NotTo(HaveOccurred())
		hdr, _ := parts(token)
		Expect(hdr).To(Equal(map[string]any{"alg": "ES256", "kid": signer.KeyID()}))
	})

	It("has a new jti each time", func() {
		a, err := mcpsignin.BuildClientAssertion(signer, in())
		Expect(err).NotTo(HaveOccurred())
		b, err := mcpsignin.BuildClientAssertion(signer, in())
		Expect(err).NotTo(HaveOccurred())
		_, ca := parts(a)
		_, cb := parts(b)
		Expect(ca["jti"]).NotTo(Equal(cb["jti"]))
	})

	DescribeTable("refuses",
		func(change func(*mcpsignin.ClientAssertionInput)) {
			i := in()
			change(&i)
			_, err := mcpsignin.BuildClientAssertion(signer, i)
			Expect(err).To(HaveOccurred())
		},
		Entry("an algorithm that the key does not sign", func(i *mcpsignin.ClientAssertionInput) { i.Alg = "RS256" }),
		Entry("no client ID", func(i *mcpsignin.ClientAssertionInput) { i.ClientID = "" }),
		Entry("no audience", func(i *mcpsignin.ClientAssertionInput) { i.Audience = "" }),
		Entry("no time", func(i *mcpsignin.ClientAssertionInput) { i.Now = time.Time{} }),
		Entry("a lifetime over 5 minutes", func(i *mcpsignin.ClientAssertionInput) { i.Lifetime = 6 * time.Minute }),
	)

	Describe("for a client at an authorization server", func() {
		meta := func() *oauthex.AuthServerMeta {
			return &oauthex.AuthServerMeta{Issuer: "https://as.example.com", TokenEndpoint: "https://as.example.com/oauth2/v1/token"}
		}

		It("sends the issuer as one string, with the typ client-authentication+jwt, by default", func() {
			for _, mode := range []string{mcpsignin.AudienceIssuer, ""} {
				token, err := mcpsignin.ClientAssertionFor(signer, "koinon-client", mode, meta(), now)
				Expect(err).NotTo(HaveOccurred())
				hdr, claims := parts(token)
				Expect(hdr).To(HaveKeyWithValue("typ", jws.TypeClientAssertion))
				Expect(claims).To(HaveKeyWithValue("aud", "https://as.example.com"), "a string, never an array")
			}
		})

		It("sends the token endpoint with no typ in the token_endpoint mode", func() {
			token, err := mcpsignin.ClientAssertionFor(signer, "koinon-client", mcpsignin.AudienceTokenEndpoint, meta(), now)
			Expect(err).NotTo(HaveOccurred())
			hdr, claims := parts(token)
			Expect(hdr).NotTo(HaveKey("typ"))
			Expect(claims).To(HaveKeyWithValue("aud", "https://as.example.com/oauth2/v1/token"))
		})

		DescribeTable("refuses the token_endpoint mode when the token endpoint is not on the origin of the issuer",
			func(endpoint string) {
				m := meta()
				m.TokenEndpoint = endpoint
				_, err := mcpsignin.ClientAssertionFor(signer, "koinon-client", mcpsignin.AudienceTokenEndpoint, m, now)
				Expect(err).To(MatchError(mcpsignin.ErrAudienceOrigin))
			},
			Entry("another host", "https://login.example.com/token"),
			Entry("another port", "https://as.example.com:8443/token"),
			Entry("another scheme", "http://as.example.com/token"),
		)

		It("takes the default port of the scheme as that port", func() {
			m := meta()
			m.TokenEndpoint = "https://as.example.com:443/token"
			_, err := mcpsignin.ClientAssertionFor(signer, "koinon-client", mcpsignin.AudienceTokenEndpoint, m, now)
			Expect(err).NotTo(HaveOccurred())
		})

		It("refuses a server whose signing algorithms do not include ES256, and takes a server that lists none", func() {
			m := meta()
			m.TokenEndpointAuthSigningAlgValuesSupported = []string{"RS256", "PS256"}
			_, err := mcpsignin.ClientAssertionFor(signer, "koinon-client", mcpsignin.AudienceIssuer, m, now)
			Expect(err).To(MatchError(mcpsignin.ErrAssertionAlg))
			m.TokenEndpointAuthSigningAlgValuesSupported = []string{"RS256", "ES256"}
			_, err = mcpsignin.ClientAssertionFor(signer, "koinon-client", mcpsignin.AudienceIssuer, m, now)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	It("refuses with no current key", func() {
		_, err := mcpsignin.BuildClientAssertion(nil, in())
		Expect(err).To(MatchError(mcpsignin.ErrNoAssertionKey))
	})
})
