// SPDX-License-Identifier: Apache-2.0

package jws

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
)

// The passport profile (ADR 0073, amendment of 2026-12-10, P3): a compact JWS with the header
// {"alg":"ES256","typ":"koinon-passport+jwt","kid":"<kid>"} on a P-256 key. The kid is the RFC 7638
// thumbprint of the key. A parser accepts alg ES256 only, the exact passport typ, one kid, no crit,
// and a token of at most MaxPassportLen bytes. It never takes a key from the token: it ignores the
// jku, x5u, jwk and x5c header parameters, and the caller gives the key for the kid.
//
// The profile uses crypto/ecdsa directly, not go-jose: the format is one algorithm, one typ and one
// serialization, and the header rules stay in this file.
const (
	// AlgES256 is the one algorithm of the passport profile.
	AlgES256 = "ES256"
	// TypePassport is the typ header of every passport. A parser requires it exactly.
	TypePassport = "koinon-passport+jwt"
	// TypeClientAssertion is the typ header of a client assertion of private_key_jwt (RFC 7523, and the update of
	// its audience rules): the client-assertion profile signs with it, and the passport parser refuses it.
	TypeClientAssertion = "client-authentication+jwt"
	// MaxPassportLen is the longest passport that a parser reads, and that a signer makes (8 KiB).
	MaxPassportLen = 8 << 10
)

// The reasons of the passport profile that the Ed25519 profile does not have. A caller maps them to its
// own error; none of them holds the token or a key.
var (
	// ErrAlgorithm means the alg header is not ES256, or is absent.
	ErrAlgorithm = errors.New("jws: algorithm not allowed")
	// ErrType means the typ header is not exactly the passport typ, or is absent.
	ErrType = errors.New("jws: wrong token type")
	// ErrKey means a JWK is not a public ES256 key on P-256 with its RFC 7638 kid.
	ErrKey = errors.New("jws: not a usable ES256 key")
)

const (
	es256Size = 32 // the length of R, of S and of each coordinate on P-256
	crvP256   = "P-256"
	ktyEC     = "EC"
	useSig    = "sig"
)

// b64 is base64url with no padding, strict about the bits after the last character (RFC 7515
// section 2). It still skips '\r' and '\n' in its input, so ParsePassport refuses any byte outside the
// base64url alphabet and '.' before it decodes (isCompact).
var b64 = base64.RawURLEncoding.Strict()

// maxDepth bounds the nesting of a header, a payload or a JWK that uniqueObject walks.
const maxDepth = 64

// JWK is the public JWK of a passport key, as the JWK set publishes it (P3.5).
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use,omitempty"`
}

// privateMembers are the JWK members of private key material (RFC 7518 section 6). A JWK that has one
// is refused before it is read.
var privateMembers = []string{"d", "p", "q", "dp", "dq", "qi", "k", "oth"}

// UnmarshalJSON reads a JWK with exact member names (encoding/json alone also matches "KTY" to kty),
// and refuses a JWK with a member name twice or with a private member. It does not check the key: PublicKey does that.
func (j *JWK) UnmarshalJSON(b []byte) error {
	var m map[string]json.RawMessage
	if !uniqueObject(b) || json.Unmarshal(b, &m) != nil {
		return ErrKey
	}
	for _, p := range privateMembers {
		if _, ok := m[p]; ok {
			return ErrKey
		}
	}
	var out JWK
	for name, dst := range map[string]*string{
		"kty": &out.Kty, "crv": &out.Crv, "x": &out.X, "y": &out.Y, "kid": &out.Kid, "alg": &out.Alg, "use": &out.Use,
	} {
		raw, ok := m[name]
		if !ok {
			continue
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return ErrKey
		}
	}
	*j = out
	return nil
}

// PublicKey returns the key of j. It fails with ErrKey unless kty is EC, crv is P-256, alg is ES256, use
// is sig or absent, x and y are a point on the curve, and kid is the RFC 7638 thumbprint of that key.
func (j JWK) PublicKey() (*ecdsa.PublicKey, error) {
	if j.Kty != ktyEC || j.Crv != crvP256 || j.Alg != AlgES256 || (j.Use != "" && j.Use != useSig) {
		return nil, ErrKey
	}
	x, errX := b64.DecodeString(j.X)
	y, errY := b64.DecodeString(j.Y)
	if errX != nil || errY != nil || len(x) != es256Size || len(y) != es256Size {
		return nil, ErrKey
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	if err != nil {
		return nil, ErrKey
	}
	if kid, err := Thumbprint(pub); err != nil || kid != j.Kid {
		return nil, ErrKey
	}
	return pub, nil
}

// PublicJWKOf returns the JWK of pub, with its RFC 7638 kid, alg ES256 and use sig. pub must be on
// P-256.
func PublicJWKOf(pub *ecdsa.PublicKey) (JWK, error) {
	x, y, err := coordinates(pub)
	if err != nil {
		return JWK{}, err
	}
	kid, err := thumbprint(x, y)
	if err != nil {
		return JWK{}, err
	}
	return JWK{Kty: ktyEC, Crv: crvP256, X: x, Y: y, Kid: kid, Alg: AlgES256, Use: useSig}, nil
}

// Thumbprint returns the RFC 7638 JWK thumbprint of pub: the base64url SHA-256 of
// {"crv":"P-256","kty":"EC","x":"<x>","y":"<y>"}, the required members in lexicographic order and with
// no white space. It is the kid of a passport key (P3.3). pub must be on P-256.
func Thumbprint(pub *ecdsa.PublicKey) (string, error) {
	x, y, err := coordinates(pub)
	if err != nil {
		return "", err
	}
	return thumbprint(x, y)
}

func thumbprint(x, y string) (string, error) {
	// json.Marshal of a string escapes nothing in base64url text, so this is the exact form of RFC 7638
	// section 3.2.
	canon, err := json.Marshal(struct {
		Crv string `json:"crv"`
		Kty string `json:"kty"`
		X   string `json:"x"`
		Y   string `json:"y"`
	}{crvP256, ktyEC, x, y})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return b64.EncodeToString(sum[:]), nil
}

// coordinates returns x and y of a P-256 key, each 32 bytes in base64url (RFC 7518 section 6.2.1).
func coordinates(pub *ecdsa.PublicKey) (x, y string, err error) {
	if pub == nil || pub.Curve != elliptic.P256() {
		return "", "", ErrKey
	}
	pt, err := pub.Bytes()
	if err != nil || len(pt) != 1+2*es256Size {
		return "", "", ErrKey
	}
	return b64.EncodeToString(pt[1 : 1+es256Size]), b64.EncodeToString(pt[1+es256Size:]), nil
}

// PassportSigner makes passports with one P-256 key. It is safe for concurrent use.
type PassportSigner struct {
	key *ecdsa.PrivateKey
	jwk JWK
	hdr string // the base64url protected header
	// untyped is the base64url protected header with no typ, of a client-assertion signer only; else "".
	untyped string
}

// NewPassportSigner returns a PassportSigner for key. The kid of its passports is the RFC 7638 thumbprint
// of the public key. It fails for a key that is not on P-256.
func NewPassportSigner(key *ecdsa.PrivateKey) (*PassportSigner, error) {
	return newSigner(key, TypePassport)
}

// NewClientAssertionSigner returns a signer of client assertions (ADR 0096, amendment of 2026-12-14 for #1806): the
// same ES256 form on a P-256 key, with the typ TypeClientAssertion. A passport parser refuses what it signs.
func NewClientAssertionSigner(key *ecdsa.PrivateKey) (*PassportSigner, error) {
	return newSigner(key, TypeClientAssertion)
}

func newSigner(key *ecdsa.PrivateKey, typ string) (*PassportSigner, error) {
	if key == nil {
		return nil, ErrKey
	}
	jwk, err := PublicJWKOf(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	hdr, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid"`
	}{AlgES256, typ, jwk.Kid})
	if err != nil {
		return nil, fmt.Errorf("jws: %w", err)
	}
	s := &PassportSigner{key: key, jwk: jwk, hdr: b64.EncodeToString(hdr)}
	if typ == TypeClientAssertion {
		bare, err := json.Marshal(struct {
			Alg string `json:"alg"`
			Kid string `json:"kid"`
		}{AlgES256, jwk.Kid})
		if err != nil {
			return nil, fmt.Errorf("jws: %w", err)
		}
		s.untyped = b64.EncodeToString(bare)
	}
	return s, nil
}

// Alg returns the algorithm of the signer: AlgES256.
func (s *PassportSigner) Alg() string { return AlgES256 }

// KeyID returns the kid of the signer's passports.
func (s *PassportSigner) KeyID() string { return s.jwk.Kid }

// PublicJWK returns the public JWK that verifies the signer's passports.
func (s *PassportSigner) PublicJWK() JWK { return s.jwk }

// Sign returns a passport with payload as its payload, unchanged (ADR 0073 P2.4). payload must be one
// JSON object with no member name twice at any depth. It fails with ErrTooLong when the passport would be longer than MaxPassportLen.
func (s *PassportSigner) Sign(payload []byte) (string, error) {
	return s.sign(s.hdr, payload)
}

// SignUntyped signs a client assertion with a header that has no typ, for an authorization server that takes its
// token endpoint as the audience and refuses an explicit typ (ADR 0096, amendment of 2026-12-14 for #1806). Only a
// signer of NewClientAssertionSigner signs so: a passport always has its typ.
func (s *PassportSigner) SignUntyped(payload []byte) (string, error) {
	if s.untyped == "" {
		return "", errors.New("jws: only a client-assertion signer signs without a typ")
	}
	return s.sign(s.untyped, payload)
}

func (s *PassportSigner) sign(hdr string, payload []byte) (string, error) {
	if !uniqueObject(payload) {
		return "", errors.New("jws: the payload is not one JSON object with unique member names")
	}
	in := hdr + "." + b64.EncodeToString(payload)
	if len(in)+1+b64.EncodedLen(2*es256Size) > MaxPassportLen {
		return "", ErrTooLong
	}
	h := sha256.Sum256([]byte(in))
	r, sv, err := ecdsa.Sign(rand.Reader, s.key, h[:])
	if err != nil {
		return "", fmt.Errorf("jws: sign: %w", err)
	}
	// RFC 7518 section 3.4: the signature is R || S, each a 32-byte big-endian integer, not ASN.1.
	sig := make([]byte, 2*es256Size)
	r.FillBytes(sig[:es256Size])
	sv.FillBytes(sig[es256Size:])
	return in + "." + b64.EncodeToString(sig), nil
}

// ParsedPassport is a passport whose form and header passed the profile, and whose signature is not
// checked yet. Its payload is not readable before Verify.
type ParsedPassport struct {
	kid     string
	input   []byte // the JWS signing input: header "." payload, as in the token
	payload []byte
	sig     []byte
}

// ParsePassport checks the form and the header of token. The header and the payload must each be one
// JSON object with no member name twice at any depth. The error is ErrTooLong, ErrMalformed,
// ErrAlgorithm, ErrType or ErrHeader; it never holds the token.
func ParsePassport(token string) (*ParsedPassport, error) {
	if len(token) > MaxPassportLen {
		return nil, ErrTooLong
	}
	if !isCompact(token) {
		return nil, ErrMalformed
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, ErrMalformed
	}
	hdr, err1 := b64.DecodeString(parts[0])
	payload, err2 := b64.DecodeString(parts[1])
	sig, err3 := b64.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, ErrMalformed
	}
	// RFC 7515 section 4 lets a parser refuse a header name that is there twice, and this one does: with
	// "last one wins", {"alg":"none","alg":"ES256"} means one thing here and another to a parser that
	// keeps the first. The payload gets the same rule. A map keeps the exact member names.
	if !uniqueObject(hdr) || !uniqueObject(payload) {
		return nil, ErrMalformed
	}
	var h map[string]json.RawMessage
	if err := json.Unmarshal(hdr, &h); err != nil {
		return nil, ErrMalformed
	}
	if str(h["alg"]) != AlgES256 {
		return nil, ErrAlgorithm
	}
	if str(h["typ"]) != TypePassport {
		return nil, ErrType
	}
	// No extension is understood, so a crit is refused (RFC 7515 section 4.1.11). jku, x5u, jwk and x5c
	// are not read: the key comes from the caller's key set only.
	if _, ok := h["crit"]; ok {
		return nil, ErrHeader
	}
	kid := str(h["kid"])
	if kid == "" {
		return nil, ErrHeader
	}
	return &ParsedPassport{
		kid:     kid,
		input:   []byte(token[:len(parts[0])+1+len(parts[1])]),
		payload: payload,
		sig:     sig,
	}, nil
}

// KeyID returns the kid of the header.
func (p *ParsedPassport) KeyID() string { return p.kid }

// Verify checks the signature with key and returns the payload. It fails with ErrSignature for a
// signature that is not 64 bytes (RFC 7518 section 3.4), that does not verify, or for a key that is not
// on P-256.
//
// An ECDSA signature is malleable: when (r, s) verifies, (r, n-s) verifies too, so one passport has
// two valid token texts. A caller that needs an ID for a passport (a mint row, a deny list, a cache key)
// must use the jti claim, never the token text or a hash of it.
func (p *ParsedPassport) Verify(key *ecdsa.PublicKey) ([]byte, error) {
	if key == nil || key.Curve != elliptic.P256() || len(p.sig) != 2*es256Size {
		return nil, ErrSignature
	}
	h := sha256.Sum256(p.input)
	r := new(big.Int).SetBytes(p.sig[:es256Size])
	s := new(big.Int).SetBytes(p.sig[es256Size:])
	// ecdsa.Verify refuses an R or S that is zero or not below the order of the curve.
	if !ecdsa.Verify(key, h[:], r, s) {
		return nil, ErrSignature
	}
	return bytes.Clone(p.payload), nil
}

// str returns raw as a JSON string, or "" when raw is absent or not a string.
func str(raw json.RawMessage) string {
	var s string
	if raw == nil || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// isCompact reports whether token has only base64url characters and '.'.
func isCompact(token string) bool {
	for i := 0; i < len(token); i++ {
		if !compactByte(token[i]) {
			return false
		}
	}
	return true
}

// compactByte reports whether c is a base64url character or '.'.
func compactByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.'
}

// uniqueObject reports whether b is one JSON object and nothing else, with no member name twice in any
// object at any depth (names compare after unescaping, so "a" and "\u0061" are the same name), and
// with at most maxDepth levels of nesting.
func uniqueObject(b []byte) bool {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	if !walkObject(d, 1) {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

// walkObject reads the members of an object whose '{' was read, and its '}'.
func walkObject(d *json.Decoder, depth int) bool {
	if depth > maxDepth {
		return false
	}
	seen := make(map[string]struct{})
	for d.More() {
		t, err := d.Token()
		name, ok := t.(string)
		if err != nil || !ok {
			return false
		}
		if _, dup := seen[name]; dup {
			return false
		}
		seen[name] = struct{}{}
		if !walkValue(d, depth) {
			return false
		}
	}
	t, err := d.Token()
	return err == nil && t == json.Delim('}')
}

// walkValue reads one value; depth is the nesting of the object or array that holds it.
func walkValue(d *json.Decoder, depth int) bool {
	t, err := d.Token()
	if err != nil {
		return false
	}
	switch t {
	case json.Delim('{'):
		return walkObject(d, depth+1)
	case json.Delim('['):
		if depth+1 > maxDepth {
			return false
		}
		for d.More() {
			if !walkValue(d, depth+1) {
				return false
			}
		}
		t, err := d.Token()
		return err == nil && t == json.Delim(']')
	}
	return true
}
