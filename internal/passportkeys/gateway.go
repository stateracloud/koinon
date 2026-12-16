// SPDX-License-Identifier: Apache-2.0

package passportkeys

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// The errors of [Gateway.Rotate] and [Keeper.Refresh]. None of them holds key material.
var (
	// ErrNoGatewayKey means no gateway key is active, or this process does not hold the private key of the
	// active one yet (the key-admin Job activates a key only after every gateway copy loaded it). The caller
	// tries again later.
	ErrNoGatewayKey = errors.New("passportkeys: no active gateway key that this process holds to seal a passport key to")
	// ErrNoCurrentKey means no key is current. [Gateway.Rotate] changes that: it makes a published next key current,
	// or adds a key that is current at once.
	ErrNoCurrentKey = errors.New("passportkeys: no passport key is current")
	// ErrKeyMismatch means the opened private key is not the key of its row: its RFC 7638 kid is not the kid
	// of the row, or the row's public key does not have that kid (P1.5).
	ErrKeyMismatch = errors.New("passportkeys: the stored private key is not the key of its row")
)

// Keyring opens envelopes sealed to the gateway's keys; *secretstore.RecipientKeyring is one.
type Keyring interface {
	Has(id string) bool
	Open(b secretstore.Binding, env secretstore.EnvelopeV2) ([]byte, error)
}

// Gateway is koinon-gateway's side of the passport signing keys (P1.1, P1.5). DB is the gateway's database
// role: it reads the table and adds a key only through the rotate function.
type Gateway struct {
	DB store.DBTX
	// Keyring holds the gateway's private keys (gatewaykeys.Loader.Keyring).
	Keyring Keyring
	// Version is the Koinon version that the audit event of a new key names.
	Version string
	// Purpose is the purpose of the keys: PurposePassport (the zero value) or PurposeClientAssertion (ADR 0096,
	// amendment for #1806). A key of one purpose never signs a token of the other.
	Purpose Purpose
}

func (g Gateway) purpose() string {
	if g.Purpose == "" {
		return string(PurposePassport)
	}
	return string(g.Purpose)
}

// madeKey is a key pair that this gateway made: its public key and its private key sealed to a gateway key. The
// gateway keeps no other copy of the private key; it opens the envelope when the key becomes current.
type madeKey struct {
	kid           string
	jwk, envelope []byte
}

// makeKey makes a P-256 key pair and seals the private key to the gateway key to, bound to its own row (P1.1, P1.2).
func makeKey(to secretstore.RecipientPublicKey) (madeKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return madeKey{}, fmt.Errorf("passportkeys: make a key: %w", err)
	}
	jwk, err := jws.PublicJWKOf(&key.PublicKey)
	if err != nil {
		return madeKey{}, err
	}
	plain, err := key.Bytes()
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
	return madeKey{kid: jwk.Kid, jwk: jwkJSON, envelope: envJSON}, nil
}

// rotateCall is the call of the rotate function (migrations.PassportKeyRotateFunction): the purpose first.
const rotateCall = `passport_signing_key_rotate($1::text, $2::text, $3::jsonb, $4::jsonb, $5)`

// Rotate runs one step of the rotation through the rotate function (P1.7), with database times: a previous key
// retires 960 s after it stopped signing, a next key sealed to an older gateway key retires, and the next key
// becomes current after its 24 hours in the JWK set, when the current key has signed for 30 days or is sealed to
// an older gateway key. When no key is next, Rotate makes one sealed to the active gateway key and offers it; when
// no key is current either (the first key, after an emergency rotation, or only previous keys), the function makes
// the offered key current at once (P1.8), and Rotate offers a next key too. When gateway copies offer keys at the
// same time, the function keeps the key of the first. It returns the kid of the current key, or "" when none is
// current. A copy that does not hold the active gateway key yet makes no key: another copy, or its next read,
// does. With no current key, it then returns ErrNoGatewayKey, as it does when no gateway key is active.
//
// When a call of the function succeeded and a later step fails, Rotate returns the current kid of that call with
// the error. An error of an offer wraps errOffer: the table was read, and its result holds.
func (g Gateway) Rotate(ctx context.Context) (string, error) {
	cur, needs, err := g.rotate(ctx, nil)
	if err != nil {
		return "", err
	}
	for offers := 0; needs && offers < 2; offers++ {
		to, kerr := g.activeGatewayKey(ctx)
		if errors.Is(kerr, ErrNoGatewayKey) && cur != "" {
			return cur, nil
		}
		if kerr != nil {
			return cur, fmt.Errorf("%w: %w", errOffer, kerr)
		}
		nk, kerr := makeKey(to)
		if kerr != nil {
			return cur, fmt.Errorf("%w: %w", errOffer, kerr)
		}
		next, more, rerr := g.rotate(ctx, &nk)
		if rerr != nil {
			return cur, fmt.Errorf("%w: %w", errOffer, rerr)
		}
		cur, needs = next, more
	}
	if cur == "" && !needs {
		// The function asks for no key only when a key is next, which it makes current, or when no gateway key is
		// active.
		return "", ErrNoGatewayKey
	}
	return cur, nil
}

// errOffer marks an error of the offer of a next key, after a call of the rotate function succeeded.
var errOffer = errors.New("passportkeys: offer a next key")

// rotate calls the rotate function, with the key nk to add as next, or with none.
func (g Gateway) rotate(ctx context.Context, nk *madeKey) (string, bool, error) {
	var kid, jwk, env any
	if nk != nil {
		kid, jwk, env = nk.kid, nk.jwk, nk.envelope
	}
	var (
		cur   *string
		needs bool
	)
	if err := g.DB.QueryRow(ctx, `SELECT current_kid, needs_next FROM `+rotateCall, g.purpose(), kid, jwk, env, g.Version).Scan(&cur, &needs); err != nil {
		if nk != nil {
			return "", false, fmt.Errorf("passportkeys: add the next key %s: %w", nk.kid, err)
		}
		return "", false, fmt.Errorf("passportkeys: rotate the keys: %w", err)
	}
	if cur == nil {
		return "", needs, nil
	}
	return *cur, needs, nil
}

var errNoCurrent = errors.New("passportkeys: no current key")

// current opens the current key. It returns errNoCurrent when there is none.
func (g Gateway) current(ctx context.Context) (*jws.PassportSigner, error) {
	var (
		kid           string
		jwkJSON, envJ []byte
	)
	err := g.DB.QueryRow(ctx, `SELECT kid, public_jwk, envelope FROM `+KeysTable+` WHERE purpose = $1 AND state = $2`, g.purpose(), Current).Scan(&kid, &jwkJSON, &envJ)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoCurrent
	}
	if err != nil {
		return nil, fmt.Errorf("passportkeys: read the current key: %w", err)
	}
	return g.open(kid, jwkJSON, envJ)
}

// open opens the envelope of the key kid and checks the key against its row (P1.5).
func (g Gateway) open(kid string, jwkJSON, envJSON []byte) (*jws.PassportSigner, error) {
	var jwk jws.JWK
	if err := json.Unmarshal(jwkJSON, &jwk); err != nil || jwk.Kid != kid {
		return nil, fmt.Errorf("%w: the public key of %s does not read", ErrKeyMismatch, kid)
	}
	if _, err := jwk.PublicKey(); err != nil {
		return nil, fmt.Errorf("%w: the public key of %s: %w", ErrKeyMismatch, kid, err)
	}
	var env secretstore.EnvelopeV2
	if err := json.Unmarshal(envJSON, &env); err != nil {
		return nil, fmt.Errorf("passportkeys: the envelope of %s does not read: %w", kid, secretstore.ErrUnsupportedFormat)
	}
	plain, err := g.Keyring.Open(Binding(kid), env)
	if err != nil {
		return nil, fmt.Errorf("passportkeys: open the key %s: %w", kid, err)
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), plain)
	clear(plain)
	if err != nil {
		return nil, fmt.Errorf("%w: %s holds no P-256 private key", ErrKeyMismatch, kid)
	}
	if tp, err := jws.Thumbprint(&key.PublicKey); err != nil || tp != kid {
		return nil, fmt.Errorf("%w: the opened key of %s has another kid", ErrKeyMismatch, kid)
	}
	if g.Purpose == PurposeClientAssertion {
		return jws.NewClientAssertionSigner(key)
	}
	return jws.NewPassportSigner(key)
}

// activeGatewayKey returns the active gateway key, when this process holds its private key.
func (g Gateway) activeGatewayKey(ctx context.Context) (secretstore.RecipientPublicKey, error) {
	rows, err := gatewaykeys.List(ctx, g.DB)
	if err != nil {
		return secretstore.RecipientPublicKey{}, err
	}
	for _, r := range rows {
		if r.State != gatewaykeys.Active {
			continue
		}
		pub, err := r.PublicKey()
		if err != nil {
			return secretstore.RecipientPublicKey{}, err
		}
		if !g.Keyring.Has(pub.ID()) {
			return secretstore.RecipientPublicKey{}, ErrNoGatewayKey
		}
		return pub, nil
	}
	return secretstore.RecipientPublicKey{}, ErrNoGatewayKey
}
