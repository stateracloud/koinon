// SPDX-License-Identifier: Apache-2.0

package jws

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
)

// The RSA client-assertion profile (ADR 0096, amendment of 2026-12-15 for #1931): a client assertion of
// private_key_jwt signed with PS256 or RS256 (RFC 7518 sections 3.3 and 3.5) on an RSA key of MinRSABits or more.
// Each key signs with its one algorithm only (RFC 8725 section 3.1). The header names the self-signed certificate of
// the key with x5t#S256 (RFC 7515 section 4.1.8), as Microsoft Entra ID asks, and has no kid: an authorization
// server that takes an uploaded key or certificate gives it an ID of its own. Only client assertions use this
// profile: a passport is ES256 only, and a passport parser refuses any other algorithm.
const (
	// AlgPS256 is RSASSA-PSS with SHA-256 and MGF1 with SHA-256 (RFC 7518 section 3.5).
	AlgPS256 = "PS256"
	// AlgRS256 is RSASSA-PKCS1-v1_5 with SHA-256 (RFC 7518 section 3.3).
	AlgRS256 = "RS256"
	// MinRSABits is the smallest RSA modulus of a key (RFC 7518 sections 3.3 and 3.5: 2048 bits or more).
	MinRSABits = 2048

	ktyRSA = "RSA"
)

// ErrRSAKey means an RSA key or its JWK is not a usable key of this profile: a modulus of fewer than MinRSABits,
// another algorithm than PS256 or RS256, a kid that is not its RFC 7638 thumbprint, or a private member.
var ErrRSAKey = errors.New("jws: not a usable RSA key of 2048 bits or more for PS256 or RS256")

// AssertionSigner signs client assertions with one key and one algorithm. A *PassportSigner of
// NewClientAssertionSigner (ES256) and an *RSAAssertionSigner are one.
type AssertionSigner interface {
	// Alg is the one algorithm of the key.
	Alg() string
	// KeyID is the RFC 7638 thumbprint of the public key.
	KeyID() string
	// Sign signs with the typ client-authentication+jwt; SignUntyped with no typ.
	Sign(payload []byte) (string, error)
	SignUntyped(payload []byte) (string, error)
}

// RSAAlg says alg is an algorithm of the RSA profile.
func RSAAlg(alg string) bool { return alg == AlgPS256 || alg == AlgRS256 }

// RSAJWK is the public JWK of an RSA client-assertion key (RFC 7518 section 6.3.1).
type RSAJWK struct {
	Kty string `json:"kty"`
	N   string `json:"n"`
	E   string `json:"e"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use,omitempty"`
}

// UnmarshalJSON reads an RSA JWK with exact member names, and refuses a JWK with a member name twice or with a
// private member. PublicKey checks the key.
func (j *RSAJWK) UnmarshalJSON(b []byte) error {
	var m map[string]json.RawMessage
	if !uniqueObject(b) || json.Unmarshal(b, &m) != nil {
		return ErrRSAKey
	}
	for _, p := range privateMembers {
		if _, ok := m[p]; ok {
			return ErrRSAKey
		}
	}
	var out RSAJWK
	for name, dst := range map[string]*string{
		"kty": &out.Kty, "n": &out.N, "e": &out.E, "kid": &out.Kid, "alg": &out.Alg, "use": &out.Use,
	} {
		raw, ok := m[name]
		if !ok {
			continue
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return ErrRSAKey
		}
	}
	*j = out
	return nil
}

// PublicKey returns the key of j. It fails with ErrRSAKey unless kty is RSA, alg is PS256 or RS256, use is sig or
// absent, the modulus has MinRSABits or more, and kid is the RFC 7638 thumbprint of the key.
func (j RSAJWK) PublicKey() (*rsa.PublicKey, error) {
	if j.Kty != ktyRSA || !RSAAlg(j.Alg) || (j.Use != "" && j.Use != useSig) {
		return nil, ErrRSAKey
	}
	n, errN := b64.DecodeString(j.N)
	e, errE := b64.DecodeString(j.E)
	// RFC 7518 section 6.3.1: n and e are unsigned big-endian integers in the fewest octets.
	if errN != nil || errE != nil || len(n) == 0 || n[0] == 0 || len(e) == 0 || len(e) > 4 || e[0] == 0 {
		return nil, ErrRSAKey
	}
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	if pub.N.BitLen() < MinRSABits || pub.E < 3 || pub.E%2 == 0 {
		return nil, ErrRSAKey
	}
	if kid, err := RSAThumbprint(pub); err != nil || kid != j.Kid {
		return nil, ErrRSAKey
	}
	return pub, nil
}

// RSAPublicJWKOf returns the JWK of pub for the algorithm alg, with its RFC 7638 kid and use sig.
func RSAPublicJWKOf(pub *rsa.PublicKey, alg string) (RSAJWK, error) {
	if pub == nil || pub.N == nil || pub.N.BitLen() < MinRSABits || !RSAAlg(alg) {
		return RSAJWK{}, ErrRSAKey
	}
	kid, err := RSAThumbprint(pub)
	if err != nil {
		return RSAJWK{}, err
	}
	n, e := rsaMembers(pub)
	return RSAJWK{Kty: ktyRSA, N: n, E: e, Kid: kid, Alg: alg, Use: useSig}, nil
}

// RSAThumbprint returns the RFC 7638 thumbprint of pub: the base64url SHA-256 of {"e":"<e>","kty":"RSA","n":"<n>"}.
func RSAThumbprint(pub *rsa.PublicKey) (string, error) {
	if pub == nil || pub.N == nil || pub.E <= 0 {
		return "", ErrRSAKey
	}
	n, e := rsaMembers(pub)
	canon, err := json.Marshal(struct {
		E   string `json:"e"`
		Kty string `json:"kty"`
		N   string `json:"n"`
	}{e, ktyRSA, n})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return b64.EncodeToString(sum[:]), nil
}

func rsaMembers(pub *rsa.PublicKey) (n, e string) {
	return b64.EncodeToString(pub.N.Bytes()), b64.EncodeToString(big.NewInt(int64(pub.E)).Bytes())
}

// X5tS256 returns the x5t#S256 of a certificate: the base64url SHA-256 of its DER (RFC 7515 section 4.1.8).
func X5tS256(der []byte) string {
	sum := sha256.Sum256(der)
	return b64.EncodeToString(sum[:])
}

// RSAAssertionSigner signs client assertions with one RSA key and one algorithm, PS256 or RS256. It is safe for
// concurrent use.
type RSAAssertionSigner struct {
	key     *rsa.PrivateKey
	alg     string
	kid     string
	x5t     string // the x5t#S256 of the certificate of the key
	hdr     string // the base64url protected header with the typ client-authentication+jwt
	untyped string // the base64url protected header with no typ
}

// NewRSAClientAssertionSigner returns a signer of client assertions with key and alg. certDER is the certificate of
// the key: its x5t#S256 goes in each header. It fails with ErrRSAKey for a key of fewer than MinRSABits, an
// algorithm other than PS256 and RS256, or a certificate of another key.
func NewRSAClientAssertionSigner(key *rsa.PrivateKey, alg string, certDER []byte) (*RSAAssertionSigner, error) {
	if key == nil || key.N == nil || key.N.BitLen() < MinRSABits || !RSAAlg(alg) {
		return nil, ErrRSAKey
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, fmt.Errorf("%w: the certificate does not read", ErrRSAKey)
	}
	if pub, ok := cert.PublicKey.(*rsa.PublicKey); !ok || !pub.Equal(&key.PublicKey) {
		return nil, fmt.Errorf("%w: the certificate is of another key", ErrRSAKey)
	}
	kid, err := RSAThumbprint(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	x5t := X5tS256(certDER)
	hdr, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		X5t string `json:"x5t#S256"`
	}{alg, TypeClientAssertion, x5t})
	if err != nil {
		return nil, fmt.Errorf("jws: %w", err)
	}
	bare, err := json.Marshal(struct {
		Alg string `json:"alg"`
		X5t string `json:"x5t#S256"`
	}{alg, x5t})
	if err != nil {
		return nil, fmt.Errorf("jws: %w", err)
	}
	return &RSAAssertionSigner{key: key, alg: alg, kid: kid, x5t: x5t, hdr: b64.EncodeToString(hdr), untyped: b64.EncodeToString(bare)}, nil
}

// Alg returns the one algorithm of the signer: AlgPS256 or AlgRS256.
func (s *RSAAssertionSigner) Alg() string { return s.alg }

// KeyID returns the RFC 7638 thumbprint of the key. The header does not name it.
func (s *RSAAssertionSigner) KeyID() string { return s.kid }

// X5tS256 is the SHA-256 thumbprint of the certificate of the key, as each header names it (x5t#S256). It is
// public: the admin finds the key to upload by it.
func (s *RSAAssertionSigner) X5tS256() string { return s.x5t }

// Sign signs a client assertion with the typ client-authentication+jwt. payload must be one JSON object with no
// member name twice.
func (s *RSAAssertionSigner) Sign(payload []byte) (string, error) { return s.sign(s.hdr, payload) }

// SignUntyped signs a client assertion with a header that has no typ, for an authorization server that takes its
// token endpoint as the audience.
func (s *RSAAssertionSigner) SignUntyped(payload []byte) (string, error) {
	return s.sign(s.untyped, payload)
}

func (s *RSAAssertionSigner) sign(hdr string, payload []byte) (string, error) {
	if !uniqueObject(payload) {
		return "", errors.New("jws: the payload is not one JSON object with unique member names")
	}
	in := hdr + "." + b64.EncodeToString(payload)
	h := sha256.Sum256([]byte(in))
	var (
		sig []byte
		err error
	)
	switch s.alg {
	case AlgPS256:
		// RFC 7518 section 3.5: the salt is as long as the hash output.
		sig, err = rsa.SignPSS(rand.Reader, s.key, crypto.SHA256, h[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	case AlgRS256:
		sig, err = rsa.SignPKCS1v15(nil, s.key, crypto.SHA256, h[:])
	default:
		return "", ErrRSAKey
	}
	if err != nil {
		return "", fmt.Errorf("jws: sign: %w", err)
	}
	return in + "." + b64.EncodeToString(sig), nil
}
