// SPDX-License-Identifier: Apache-2.0

// Package jws holds the one compact-JWS code of Koinon (issue #1362): sign, verify with a key set, the
// header rules, the length limit, the clock rule, and the parsers for keys. Each token type keeps its own
// claims, audiences, lifetimes and key IDs, and calls this package for everything about the token
// format. A fix of a format bug goes in one place.
//
// A profile is the algorithm and the typ of one token type (ADR 0073, amendment of 2026-12-10, P3.2).
// There are two, and a verifier of one never accepts a token of the other:
//
//   - The Ed25519 profile (Signer, Verifier), for the guest API token (package guestauth) and the actor
//     identity token (package gateway/actortoken): a compact JWS with header
//     {"alg":"EdDSA","typ":"JWT","kid":"<kid>"}. A verifier accepts alg EdDSA only (never "none" and
//     never an HMAC), one signature, a typ that is JWT or absent, and a kid that is in its key set.
//   - The passport profile (PassportSigner, ParsePassport), for the agent passport: ES256 on P-256, typ
//     koinon-passport+jwt exactly, and an RFC 7638 kid. See passport.go.
package jws

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// TypeJWT is the typ header of every token.
const TypeJWT = "JWT"

// DefaultMaxTokenLen is the longest token a verifier parses when the caller names no other limit.
const DefaultMaxTokenLen = 4096

// The reasons that a verifier refuses a token. A caller maps them to its own error; none of them holds
// the token.
var (
	ErrTooLong    = errors.New("jws: token too long")
	ErrMalformed  = errors.New("jws: malformed token")
	ErrHeader     = errors.New("jws: bad header")
	ErrUnknownKey = errors.New("jws: unknown key id")
	ErrSignature  = errors.New("jws: bad signature")
	ErrExpired    = errors.New("jws: expired")
	ErrNotYet     = errors.New("jws: not valid yet")
)

// Signer makes compact JWS with one key. It is safe for concurrent use.
type Signer struct {
	signer jose.Signer
	kid    string
	pub    ed25519.PublicKey
}

// NewSigner returns a Signer for key. kid is the key ID that goes in the header of every token.
func NewSigner(kid string, key ed25519.PrivateKey) (*Signer, error) {
	if kid == "" {
		return nil, errors.New("jws: a signer needs a key id")
	}
	if len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("jws: not an Ed25519 private key")
	}
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key},
		(&jose.SignerOptions{}).WithType(TypeJWT).WithHeader("kid", kid))
	if err != nil {
		return nil, fmt.Errorf("jws: %w", err)
	}
	pub, _ := key.Public().(ed25519.PublicKey)
	return &Signer{signer: s, kid: kid, pub: pub}, nil
}

// KeyID returns the kid of the Signer's tokens.
func (s *Signer) KeyID() string { return s.kid }

// PublicKey returns the key that verifies the Signer's tokens.
func (s *Signer) PublicKey() ed25519.PublicKey { return s.pub }

// Sign returns a token with claims as its payload. claims is any value that encodes to a JSON object.
func (s *Signer) Sign(claims any) (string, error) {
	tok, err := jwt.Signed(s.signer).Claims(claims).Serialize()
	if err != nil {
		return "", fmt.Errorf("jws: sign: %w", err)
	}
	return tok, nil
}

// Verifier checks compact JWS against a key set. It holds no private key and is safe for concurrent
// use.
type Verifier struct {
	keys   map[string]ed25519.PublicKey
	maxLen int
}

// NewVerifier returns a Verifier for keys, by key ID. maxTokenLen bounds a token before it is parsed;
// zero means DefaultMaxTokenLen. It fails without a key or with a key that is not an Ed25519 public key.
func NewVerifier(keys map[string]ed25519.PublicKey, maxTokenLen int) (*Verifier, error) {
	if len(keys) == 0 {
		return nil, errors.New("jws: a verifier needs at least one key")
	}
	cp := make(map[string]ed25519.PublicKey, len(keys))
	for kid, k := range keys {
		if kid == "" || len(k) != ed25519.PublicKeySize {
			return nil, errors.New("jws: a verifier key needs an id and an Ed25519 public key")
		}
		cp[kid] = k
	}
	if maxTokenLen <= 0 {
		maxTokenLen = DefaultMaxTokenLen
	}
	return &Verifier{keys: cp, maxLen: maxTokenLen}, nil
}

// Verify checks the header and the signature of token and decodes the payload into claims. The error
// is one of the Err values above; it never holds the token.
func (v *Verifier) Verify(token string, claims any) error {
	if len(token) > v.maxLen {
		return ErrTooLong
	}
	tok, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.EdDSA})
	if err != nil {
		return ErrMalformed
	}
	if len(tok.Headers) != 1 {
		return ErrHeader
	}
	h := tok.Headers[0]
	// A token of an older signer or of a test may carry no typ; a typ that is present must be JWT.
	if typ, ok := h.ExtraHeaders[jose.HeaderType]; ok && typ != TypeJWT {
		return ErrHeader
	}
	key, ok := v.keys[h.KeyID]
	if !ok {
		return ErrUnknownKey
	}
	if err := tok.Claims(key, claims); err != nil {
		return ErrSignature
	}
	return nil
}

// CheckTimes applies the clock rule to a token with issued-at iat and expiry exp, read at now. skew is
// how far the clocks of the signer and the verifier may differ. A token is expired when now is at or
// after exp + skew, and not valid yet when iat is after now + skew. It does not check the lifetime
// exp - iat: each token type has its own rule for that.
func CheckTimes(now, iat, exp time.Time, skew time.Duration) error {
	switch {
	case !now.Before(exp.Add(skew)):
		return ErrExpired
	case iat.After(now.Add(skew)):
		return ErrNotYet
	}
	return nil
}

// SeedHexLen is the length of a seed written as hex.
const SeedHexLen = 2 * ed25519.SeedSize

// ParseSeed reads an Ed25519 private key from its 32-byte seed as 64 hex characters, the form of an
// ensure-secrets "ed25519-key" Secret. Space around the seed is ignored. The error never holds the
// text.
func ParseSeed(s string) (ed25519.PrivateKey, error) {
	s = strings.TrimSpace(s)
	b, err := hex.DecodeString(s)
	if err != nil || len(s) != SeedHexLen {
		return nil, fmt.Errorf("jws: the signing key is not %d hex characters", SeedHexLen)
	}
	return ed25519.NewKeyFromSeed(b), nil
}

// ParsePublicKey reads one PEM "PUBLIC KEY" block that holds an Ed25519 key. Text after the block is
// refused, and so is a private key.
func ParsePublicKey(b []byte) (ed25519.PublicKey, error) {
	blk, rest := pem.Decode(b)
	if blk == nil || blk.Type != "PUBLIC KEY" {
		return nil, errors.New("no PEM PUBLIC KEY block (a private key is never accepted here)")
	}
	if len(strings.TrimSpace(string(rest))) != 0 {
		return nil, errors.New("text after the PEM block")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, errors.New("the PEM block is not a PKIX public key")
	}
	ed, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("the key is not an Ed25519 key")
	}
	return ed, nil
}

// MarshalPublicKey returns the PEM form that ParsePublicKey reads.
func MarshalPublicKey(k ed25519.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}
