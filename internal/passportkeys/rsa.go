// SPDX-License-Identifier: Apache-2.0

package passportkeys

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// The RSA client-assertion keys (ADR 0096, amendment of 2026-12-15 for #1931). An authorization server such as
// Auth0 or Microsoft Entra ID takes only an RSA key that an admin uploads, as a public key (PEM) or as a
// certificate. The gateway makes the key, as it makes the other keys, and a self-signed certificate of it in the
// same step: only the gateway holds the private key, so only it can sign the certificate. The certificate is
// public, and never changes: its x5t#S256 names the key in each client assertion.
const (
	// RSABits is the size of the RSA keys that the gateway makes: the size that Microsoft Entra ID recommends, and
	// the floor of RFC 7518 sections 3.3 and 3.5 (jws.MinRSABits).
	RSABits = 2048
	// CertificateLifetime is how long the certificate of an RSA key is valid. A key signs for about 30 days (P1.7),
	// so the certificate outlives it with a wide margin.
	CertificateLifetime = 365 * 24 * time.Hour
	// certificateSkew is how far before its creation a certificate is valid, for the clock of the authorization
	// server.
	certificateSkew = 5 * time.Minute
)

// makeRSAKey makes an RSA key of RSABits for alg (PS256 or RS256), its self-signed certificate, and seals the
// private key (PKCS #8) to the gateway key to, bound to its own row (P1.1, P1.2).
func makeRSAKey(to secretstore.RecipientPublicKey, alg string, now time.Time) (madeKey, error) {
	key, err := rsa.GenerateKey(rand.Reader, RSABits)
	if err != nil {
		return madeKey{}, fmt.Errorf("passportkeys: make an RSA key: %w", err)
	}
	jwk, err := jws.RSAPublicJWKOf(&key.PublicKey, alg)
	if err != nil {
		return madeKey{}, err
	}
	cert, err := selfSignedCertificate(key, alg, jwk.Kid, now)
	if err != nil {
		return madeKey{}, err
	}
	plain, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return madeKey{}, fmt.Errorf("passportkeys: encode the key: %w", err)
	}
	env, err := secretstore.SealV2(to, Binding(jwk.Kid), plain)
	clear(plain)
	if err != nil {
		return madeKey{}, fmt.Errorf("passportkeys: seal the key %s: %w", jwk.Kid, err)
	}
	jwkJSON, err := json.Marshal(jwk)
	if err != nil {
		return madeKey{}, err
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return madeKey{}, err
	}
	return madeKey{kid: jwk.Kid, jwk: jwkJSON, envelope: envJSON, cert: cert}, nil
}

// selfSignedCertificate makes the certificate of key (DER): subject and issuer O=Koinon, CN=<kid>; valid from 5
// minutes before now for CertificateLifetime; key usage digital signature and extended key usage client
// authentication; not a CA. It is signed with the one algorithm of the key: RSASSA-PSS with SHA-256 for a PS256 key,
// RSASSA-PKCS1-v1_5 with SHA-256 for an RS256 key (RFC 8725 section 3.1).
func selfSignedCertificate(key *rsa.PrivateKey, alg, kid string, now time.Time) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("passportkeys: make a certificate serial: %w", err)
	}
	sigAlg := x509.SHA256WithRSA
	if alg == jws.AlgPS256 {
		sigAlg = x509.SHA256WithRSAPSS
	}
	name := pkix.Name{Organization: []string{"Koinon"}, CommonName: kid}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               name,
		Issuer:                name,
		NotBefore:             now.Add(-certificateSkew).UTC(),
		NotAfter:              now.Add(CertificateLifetime).UTC(),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		SignatureAlgorithm:    sigAlg,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("passportkeys: make the certificate of %s: %w", kid, err)
	}
	return der, nil
}

// openRSA opens the envelope of the RSA key kid and checks the key against its row (P1.5): its public key, its
// thumbprint and its certificate.
func (g Gateway) openRSA(kid string, jwkJSON, envJSON, cert []byte) (jws.AssertionSigner, error) {
	pub, err := rsaRowKey(kid, g.alg(), jwkJSON, cert)
	if err != nil {
		return nil, err
	}
	plain, err := g.openEnvelope(kid, envJSON)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(plain)
	clear(plain)
	key, ok := parsed.(*rsa.PrivateKey)
	if err != nil || !ok {
		return nil, fmt.Errorf("%w: %s holds no RSA private key", ErrKeyMismatch, kid)
	}
	if !key.PublicKey.Equal(pub) {
		return nil, fmt.Errorf("%w: the opened key of %s has another kid", ErrKeyMismatch, kid)
	}
	return jws.NewRSAClientAssertionSigner(key, g.alg(), cert)
}

// rsaRowKey reads the public key of an RSA key row and checks it: the JWK of the algorithm alg with the kid of the
// row, and a certificate of the same key.
func rsaRowKey(kid, alg string, jwkJSON, cert []byte) (*rsa.PublicKey, error) {
	var jwk jws.RSAJWK
	if err := json.Unmarshal(jwkJSON, &jwk); err != nil || jwk.Kid != kid || jwk.Alg != alg {
		return nil, fmt.Errorf("%w: the public key of %s does not read", ErrKeyMismatch, kid)
	}
	pub, err := jwk.PublicKey()
	if err != nil {
		return nil, fmt.Errorf("%w: the public key of %s: %w", ErrKeyMismatch, kid, err)
	}
	c, err := x509.ParseCertificate(cert)
	if err != nil {
		return nil, fmt.Errorf("%w: the certificate of %s does not read", ErrKeyMismatch, kid)
	}
	if cp, ok := c.PublicKey.(*rsa.PublicKey); !ok || !cp.Equal(pub) {
		return nil, fmt.Errorf("%w: the certificate of %s is of another key", ErrKeyMismatch, kid)
	}
	return pub, nil
}

// UploadKey is a published RSA client-assertion key in the forms that an admin uploads to an authorization server:
// the public key as a PEM (Auth0) and the self-signed certificate as a PEM (Microsoft Entra ID). It holds no private
// key.
type UploadKey struct {
	Kid string
	// Alg is the one algorithm of the key, which is jws.AlgPS256 or jws.AlgRS256.
	Alg string
	// State is Next, Current or Previous.
	State string
	// PublicKeyPEM is the public key, a PEM block "PUBLIC KEY" (SubjectPublicKeyInfo).
	PublicKeyPEM string
	// CertificatePEM is the self-signed certificate, a PEM block "CERTIFICATE".
	CertificatePEM string
	// X5tS256 is the SHA-256 thumbprint of the certificate, as the header of each client assertion names it.
	X5tS256  string
	NotAfter time.Time
	// CreatedAt is when the gateway made the key (database time).
	CreatedAt time.Time
	// EarliestCurrentAt is, for the next key, the earliest time at which it becomes current, by the rule of the
	// rotation (passport_signing_key_next_due, database time). The admin uploads the key before then. It is zero for
	// the other states.
	EarliestCurrentAt time.Time
}

// UploadKeys returns the published RSA client-assertion keys (next, current and previous), by algorithm and oldest
// first. A row whose public key or certificate does not pass the checks of openRSA is left out. It reads the public
// columns only, which koinon_app may read.
func (t Table) UploadKeys(ctx context.Context) ([]UploadKey, error) {
	rows, err := t.DB.Query(ctx, `SELECT kid, alg, state, public_jwk, x509_certificate, created_at,
			CASE WHEN state = $4 THEN passport_signing_key_next_due(purpose, alg) END
		FROM `+KeysTable+`
		WHERE purpose = $1 AND alg IN ($2, $3) AND state IN ($4, $5, $6) ORDER BY alg, created_at, kid`,
		string(PurposeClientAssertion), jws.AlgPS256, jws.AlgRS256, Next, Current, Previous)
	if err != nil {
		return nil, fmt.Errorf("passportkeys: read the RSA keys: %w", err)
	}
	defer rows.Close()
	out := []UploadKey{}
	for rows.Next() {
		var (
			k         UploadKey
			jwk, cert []byte
			due       pgtype.Timestamptz
		)
		if err := rows.Scan(&k.Kid, &k.Alg, &k.State, &jwk, &cert, &k.CreatedAt, &due); err != nil {
			return nil, fmt.Errorf("passportkeys: read an RSA key: %w", err)
		}
		pub, err := rsaRowKey(k.Kid, k.Alg, jwk, cert)
		if err != nil {
			continue
		}
		spki, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			continue
		}
		c, err := x509.ParseCertificate(cert)
		if err != nil {
			continue
		}
		k.PublicKeyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}))
		k.CertificatePEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}))
		k.X5tS256, k.NotAfter = jws.X5tS256(cert), c.NotAfter
		if due.Valid {
			k.EarliestCurrentAt = due.Time
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("passportkeys: read the RSA keys: %w", err)
	}
	return out, nil
}
