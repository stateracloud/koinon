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

// The errors of [Gateway.Ensure]. None of them holds key material.
var (
	// ErrNoGatewayKey means no gateway key is active, or this process does not hold the private key of the
	// active one yet (the key-admin Job activates a key only after every gateway copy loaded it). The caller
	// tries again later.
	ErrNoGatewayKey = errors.New("passportkeys: no active gateway key that this process holds to seal a passport key to")
	// ErrNoCurrentKey means a key is published but none is current. Only the rotate function (#1845) can
	// change that.
	ErrNoCurrentKey = errors.New("passportkeys: a passport key is published, but none is current")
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
// role: it reads the table and adds a key only through the store function.
type Gateway struct {
	DB store.DBTX
	// Keyring holds the gateway's private keys (gatewaykeys.Loader.Keyring).
	Keyring Keyring
	// Version is the Koinon version that the audit event of a new key names.
	Version string
}

// Ensure returns a signer for the current key. When no key is published (the first key of an install), it makes
// a P-256 key pair, seals the private key to the active gateway key, and stores it through the store function,
// which makes it current at once (P1.8). When two gateway copies do this at the same time, the store function
// keeps the key of the first and each copy gets that key. The returned key is checked against its row (P1.5).
func (g Gateway) Ensure(ctx context.Context) (*jws.PassportSigner, error) {
	s, err := g.current(ctx)
	if !errors.Is(err, errNoCurrent) {
		return s, err
	}
	to, err := g.activeGatewayKey(ctx)
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("passportkeys: make a key: %w", err)
	}
	jwk, err := jws.PublicJWKOf(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	plain, err := key.Bytes()
	if err != nil {
		return nil, fmt.Errorf("passportkeys: encode the key: %w", err)
	}
	env, err := secretstore.SealV2(to, Binding(jwk.Kid), plain)
	clear(plain)
	if err != nil {
		return nil, fmt.Errorf("passportkeys: seal the key %s: %w", jwk.Kid, err)
	}
	jwkJSON, err := json.Marshal(jwk)
	if err != nil {
		return nil, err
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	var stored *string
	if err := g.DB.QueryRow(ctx, `SELECT `+storeCall, jwk.Kid, jwkJSON, envJSON, g.Version).Scan(&stored); err != nil {
		return nil, fmt.Errorf("passportkeys: store the key %s: %w", jwk.Kid, err)
	}
	switch {
	case stored == nil:
		return nil, ErrNoCurrentKey
	case *stored == jwk.Kid:
		return jws.NewPassportSigner(key)
	}
	// Another gateway copy stored its key first.
	s, err = g.current(ctx)
	if errors.Is(err, errNoCurrent) {
		return nil, ErrNoCurrentKey
	}
	return s, err
}

// storeCall is the call of the store function (migration 00139, migrations.PassportKeyStoreFunction).
const storeCall = `passport_signing_key_store($1, $2::jsonb, $3::jsonb, $4)`

var errNoCurrent = errors.New("passportkeys: no current key")

// current opens the current key. It returns errNoCurrent when there is none.
func (g Gateway) current(ctx context.Context) (*jws.PassportSigner, error) {
	var (
		kid           string
		jwkJSON, envJ []byte
	)
	err := g.DB.QueryRow(ctx, `SELECT kid, public_jwk, envelope FROM `+KeysTable+` WHERE state = $1`, Current).Scan(&kid, &jwkJSON, &envJ)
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
