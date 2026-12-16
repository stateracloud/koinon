// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/stateracloud/koinon/internal/jws"
)

// ClientAssertionType is the client_assertion_type of private_key_jwt (RFC 7523 section 2.2).
const ClientAssertionType = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"

const (
	// AssertionLifetime is the lifetime of a client assertion when ClientAssertionInput gives none.
	AssertionLifetime = 60 * time.Second
	// maxAssertionLifetime is the longest lifetime that BuildClientAssertion accepts.
	maxAssertionLifetime = 5 * time.Minute
)

// ErrNoAssertionKey: no client assertion key is current. The gateway makes one; until then a token request
// of a private_key_jwt client is refused.
var ErrNoAssertionKey = errors.New("no client assertion key is current")

// AssertionSigner signs a client assertion. Each jws.AssertionSigner is one: a *jws.PassportSigner made by
// jws.NewClientAssertionSigner (ES256), or a *jws.RSAAssertionSigner (PS256 or RS256).
type AssertionSigner interface {
	Alg() string
	// Sign signs with the typ client-authentication+jwt; SignUntyped with no typ.
	Sign(payload []byte) (string, error)
	SignUntyped(payload []byte) (string, error)
}

// ClientAssertionInput is the input of a client assertion. The audience, the typ and the algorithm are inputs, not
// constants: the audience and the typ depend on the client (ADR 0096, amendment of 2026-12-14, item 4).
type ClientAssertionInput struct {
	// ClientID is the client ID: the iss and the sub.
	ClientID string
	// Audience is the aud.
	Audience string
	// Alg is the signing algorithm that the authorization server accepts. The signer must sign with it.
	Alg string
	// Now is the iat.
	Now time.Time
	// Lifetime is exp minus iat. Zero is AssertionLifetime; it is at most 5 minutes.
	Lifetime time.Duration
	// NoType leaves the typ out of the header, for an authorization server that takes the token endpoint as the
	// audience. Without it the typ is client-authentication+jwt.
	NoType bool
}

// BuildClientAssertion makes a client assertion of private_key_jwt (RFC 7523 section 3): iss and sub are the client
// ID, aud is the audience, jti is 128 random bits, iat is Now and exp is Now plus the lifetime. Each call makes a new
// jti. A nil signer is ErrNoAssertionKey.
func BuildClientAssertion(s AssertionSigner, in ClientAssertionInput) (string, error) {
	lifetime := in.Lifetime
	if lifetime == 0 {
		lifetime = AssertionLifetime
	}
	switch {
	case s == nil:
		return "", ErrNoAssertionKey
	case in.ClientID == "" || in.Audience == "" || in.Now.IsZero():
		return "", errors.New("a client assertion needs the client ID, the audience and the time")
	case lifetime < 0 || lifetime > maxAssertionLifetime:
		return "", errors.New("the lifetime of a client assertion is more than 0 and at most 5 minutes")
	case s.Alg() != in.Alg:
		return "", fmt.Errorf("the client assertion key does not sign with %q", in.Alg)
	}
	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		return "", err
	}
	payload, err := json.Marshal(struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		Aud string `json:"aud"`
		Jti string `json:"jti"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}{in.ClientID, in.ClientID, in.Audience, base64.RawURLEncoding.EncodeToString(jti), in.Now.Unix(), in.Now.Add(lifetime).Unix()})
	if err != nil {
		return "", err
	}
	if in.NoType {
		return s.SignUntyped(payload)
	}
	return s.Sign(payload)
}

// ErrAssertionAlg: the authorization server lists its signing algorithms of private_key_jwt, and none of them is an
// algorithm of the client-assertion key of the client (AssertionAlgFor). The wrapping error names the key type.
var ErrAssertionAlg = errors.New("the authorization server lists no algorithm in token_endpoint_auth_signing_alg_values_supported " +
	"that the client-assertion key of this client signs")

// ErrAudienceOrigin: the client sends the token endpoint as the audience, and the token endpoint is not on the origin
// of the issuer.
var ErrAudienceOrigin = errors.New("the token endpoint does not have the origin (scheme, host and port) of the issuer, " +
	"so Koinon does not send it as the audience of a client assertion")

// ClientAssertionFor makes the client assertion of the client clientID at the authorization server meta, with the
// current key of keys for the algorithm that AssertionAlgFor chooses for the key type of the client (ADR 0096,
// amendment of 2026-12-15 for #1931), and with the audience mode of the client (AudienceIssuer or
// AudienceTokenEndpoint; ADR 0096, amendment of 2026-12-14, item 4):
//
//   - AudienceIssuer: aud is the issuer, one string, and the typ is client-authentication+jwt.
//   - AudienceTokenEndpoint: aud is the token endpoint URL and the header has no typ. The token endpoint must have
//     the origin of the issuer.
//
// When the server lists no algorithm of the key type, it is ErrAssertionAlg; with no current key of the algorithm,
// ErrNoAssertionKey.
func ClientAssertionFor(keys AssertionKeys, keyType, clientID, audience string, meta *oauthex.AuthServerMeta, now time.Time) (string, error) {
	alg, err := AssertionAlgFor(meta, keyType)
	if err != nil {
		return "", err
	}
	var s AssertionSigner
	if keys != nil {
		if signer := keys.Signer(alg); signer != nil {
			s = signer
		}
	}
	in := ClientAssertionInput{ClientID: clientID, Audience: meta.Issuer, Alg: alg, Now: now}
	switch audience {
	case AudienceIssuer, "":
	case AudienceTokenEndpoint:
		if !sameOrigin(meta.TokenEndpoint, meta.Issuer) {
			return "", ErrAudienceOrigin
		}
		in.Audience, in.NoType = meta.TokenEndpoint, true
	default:
		return "", fmt.Errorf("unknown audience mode %q of a client assertion", audience)
	}
	return BuildClientAssertion(s, in)
}

// AssertionAlgFor chooses the algorithm of the client assertions of a client with the key type keyType at the
// authorization server as (ADR 0096, amendment of 2026-12-15 for #1931). It reads
// token_endpoint_auth_signing_alg_values_supported (RFC 8414 section 2), where a missing list limits nothing:
//
//   - AssertionKeyEC (also when empty): ES256.
//   - AssertionKeyRSA: PS256; RS256 only when the server lists RS256 and not PS256. With no list it is PS256, the
//     algorithm that Microsoft Entra ID asks for.
//
// When the list has no algorithm of the key type, it is ErrAssertionAlg, with a message that names the key type.
func AssertionAlgFor(as *oauthex.AuthServerMeta, keyType string) (string, error) {
	algs := as.TokenEndpointAuthSigningAlgValuesSupported
	switch keyType {
	case AssertionKeyEC, "":
		if len(algs) == 0 || slices.Contains(algs, jws.AlgES256) {
			return jws.AlgES256, nil
		}
		return "", fmt.Errorf("%w: the client signs with an EC key (ES256); an RSA key signs PS256 or RS256", ErrAssertionAlg)
	case AssertionKeyRSA:
		switch {
		case len(algs) == 0 || slices.Contains(algs, jws.AlgPS256):
			return jws.AlgPS256, nil
		case slices.Contains(algs, jws.AlgRS256):
			return jws.AlgRS256, nil
		}
		return "", fmt.Errorf("%w: the client signs with an RSA key (PS256 or RS256); an EC key signs ES256", ErrAssertionAlg)
	}
	return "", fmt.Errorf("unknown key type %q of a client assertion", keyType)
}

// sameOrigin says a and b are URLs of the same origin: scheme, host and port, with the default port of the scheme
// when a URL names none.
func sameOrigin(a, b string) bool {
	ua, erra := url.Parse(a)
	ub, errb := url.Parse(b)
	if erra != nil || errb != nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "http") {
			return "80"
		}
		return "443"
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Hostname(), ub.Hostname()) && port(ua) == port(ub)
}
