// SPDX-License-Identifier: Apache-2.0

package passportmint

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/sealed"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// The table of the pairwise secret and its sealed column (ADR 0131). The names are part of the AAD binding.
const (
	PairwiseTable  = "passport_pairwise_secret"
	PairwiseColumn = "secret"
)

// ActionPairwiseRotate is the install audit action of keys passport-pairwise-rotate (P4.7).
const ActionPairwiseRotate = "passport.pairwise.rotate"

// ErrPairwiseVersion means the stored pairwise secret holds another version than its row.
var ErrPairwiseVersion = errors.New("passportmint: the stored pairwise secret has another version than its row")

// SecretLen is the length of a pairwise secret in bytes (P4.4).
const SecretLen = 32

// pairwiseLabel is the label of version 1 without its number. Version n uses "…/v<n>" (P4.5).
const pairwiseLabel = "koinon/passport/pairwise/v"

// pairwiseColumn is the declaration of the sealed column. The table has one row, so it is a platform column.
// keys forget clears the envelope and sets lost_at; the next mint makes a new secret with a new version (P4.8).
var pairwiseColumn = sealed.Column{
	Table: PairwiseTable, Column: PairwiseColumn, Platform: true,
	Lost: sealed.Lost{
		Mark: "lost_at = now()", Summary: "passportPairwise",
		Notice: "The passport pairwise secret was lost: the next passport uses a new secret, so every pairwise subject and claim ID changes; tell the receivers to map them again. (Recorded in the install audit log.)",
	},
}

// SealedColumns declares the column of this package that holds envelopes (ADR 0131).
func SealedColumns() []sealed.Column {
	return []sealed.Column{pairwiseColumn}
}

// Keys seals and opens the pairwise secret under the KEK. *secretstore.Keyring is one.
type Keys interface {
	Seal(b secretstore.Binding, plaintext []byte) (secretstore.Envelope, error)
	Open(b secretstore.Binding, env secretstore.Envelope) ([]byte, error)
}

// noKeys tells whether keys is nil, also a nil *secretstore.Keyring in the interface.
func noKeys(keys Keys) bool {
	k, ok := keys.(*secretstore.Keyring)
	return keys == nil || (ok && k == nil)
}

// Secret is one version of the install's pairwise secret (P4.4).
type Secret struct {
	version int
	key     []byte
}

// NewSecret returns the secret key of version version. The key is SecretLen bytes; the version is 1 or more.
func NewSecret(version int, key []byte) (Secret, error) {
	if version < 1 {
		return Secret{}, fmt.Errorf("passportmint: pairwise secret version %d is below 1", version)
	}
	if len(key) != SecretLen {
		return Secret{}, fmt.Errorf("passportmint: a pairwise secret is %d bytes, got %d", SecretLen, len(key))
	}
	return Secret{version: version, key: append([]byte(nil), key...)}, nil
}

// Version is the version of the secret. Its label is "koinon/passport/pairwise/v<version>".
func (s Secret) Version() int { return s.version }

// Value is the pairwise value of value in the claim claim, for the audience audience and the org org (P4.1):
// base64url(HMAC-SHA256(secret, lengthPrefixed(label, claim, audience, org, value))).
func (s Secret) Value(claim, audience, org, value string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write(secretstore.LengthPrefixed(pairwiseLabel+strconv.Itoa(s.version), claim, audience, org, value))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// stored is the plaintext in the envelope. The version is in it, so an envelope of another version in the
// row does not open as this one.
type stored struct {
	Version int    `json:"version"`
	Secret  []byte `json:"secret"`
}

// DB is the part of a pool that the token service needs. *pgxpool.Pool is one.
type DB interface {
	sealed.Querier
	audit.Beginner
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// CurrentPairwise returns the install's pairwise secret. It makes version 1 at the first call, and a new
// version when keys forget cleared the stored one. Two calls at once make one secret: the second reads the
// first one's row.
func CurrentPairwise(ctx context.Context, db DB, keys Keys) (Secret, error) {
	if noKeys(keys) {
		return Secret{}, errors.New("passportmint: no key-encryption keys are configured, so the pairwise secret cannot be read")
	}
	for range 3 {
		var version int
		var env []byte
		err := db.QueryRow(ctx, `SELECT version, `+PairwiseColumn+` FROM `+PairwiseTable+` WHERE singleton`).Scan(&version, &env)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if err := insertFirst(ctx, db, keys); err != nil {
				return Secret{}, err
			}
			continue
		case err != nil:
			return Secret{}, fmt.Errorf("passportmint: read the pairwise secret: %w", err)
		case env == nil:
			if err := replaceLost(ctx, db, keys, version); err != nil {
				return Secret{}, err
			}
			continue
		}
		return open(keys, version, env)
	}
	return Secret{}, errors.New("passportmint: the pairwise secret changed during each of 3 reads")
}

// RotatePairwise makes a new pairwise secret with the next version and writes one install audit event in the
// same transaction (P4.7). From the next mint every pairwise value changes. It returns the new version. On an
// install with no secret yet it makes version 2, so a rotate always gives a label that no value had before.
func RotatePairwise(ctx context.Context, db audit.Beginner, keys Keys, actor audit.Actor) (int, error) {
	if noKeys(keys) {
		return 0, errors.New("passportmint: no key-encryption keys are configured, so the pairwise secret cannot be made")
	}
	var next int
	_, err := audit.InPgTx(ctx, db, func(tx pgx.Tx, b audit.Batch) error {
		prev := 0
		err := tx.QueryRow(ctx, `SELECT version FROM `+PairwiseTable+` WHERE singleton FOR UPDATE`).Scan(&prev)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// The audit event names the version it replaces, and no version when the install had no secret.
		before := map[string]any{}
		if prev > 0 {
			before["version"] = prev
		}
		next = max(prev, 1) + 1
		env, err := seal(keys, next)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+PairwiseTable+` (version, `+PairwiseColumn+`) VALUES ($1, $2)
			ON CONFLICT (singleton) DO UPDATE SET version = EXCLUDED.version, `+PairwiseColumn+` = EXCLUDED.`+PairwiseColumn+`,
				lost_at = NULL, rotated_at = now()`, next, env); err != nil {
			return err
		}
		b.Install(audit.InstallEvent{
			Actor: actor, Action: ActionPairwiseRotate, TargetKind: "passport_pairwise_secret", TargetID: PairwiseTable,
			Before: before,
			After:  map[string]any{"version": next},
		})
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("passportmint: rotate the pairwise secret: %w", err)
	}
	return next, nil
}

// insertFirst stores version 1 unless a row exists.
func insertFirst(ctx context.Context, db DB, keys Keys) error {
	env, err := seal(keys, 1)
	if err != nil {
		return err
	}
	if _, err := db.Exec(ctx, `INSERT INTO `+PairwiseTable+` (version, `+PairwiseColumn+`) VALUES (1, $1)
		ON CONFLICT (singleton) DO NOTHING`, env); err != nil {
		return fmt.Errorf("passportmint: store the pairwise secret: %w", err)
	}
	return nil
}

// replaceLost stores a new secret with the next version in place of a lost one, unless another writer did.
func replaceLost(ctx context.Context, db DB, keys Keys, lost int) error {
	env, err := seal(keys, lost+1)
	if err != nil {
		return err
	}
	if _, err := db.Exec(ctx, `UPDATE `+PairwiseTable+` SET version = $1, `+PairwiseColumn+` = $2, lost_at = NULL, rotated_at = now()
		WHERE singleton AND version = $3 AND `+PairwiseColumn+` IS NULL`, lost+1, env, lost); err != nil {
		return fmt.Errorf("passportmint: replace the lost pairwise secret: %w", err)
	}
	return nil
}

// seal makes a random secret of version version and returns its envelope as JSON.
func seal(keys Keys, version int) ([]byte, error) {
	key := make([]byte, SecretLen)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	plain, err := json.Marshal(stored{Version: version, Secret: key}) //nolint:gosec // the plaintext of the KEK envelope, sealed on the next line
	clear(key)
	if err != nil {
		return nil, err
	}
	env, err := keys.Seal(pairwiseColumn.Binding("", ""), plain)
	clear(plain)
	if err != nil {
		return nil, fmt.Errorf("passportmint: seal the pairwise secret: %w", err)
	}
	return json.Marshal(env)
}

// open opens the stored envelope and checks that it holds the version of its row.
func open(keys Keys, version int, raw []byte) (Secret, error) {
	var env secretstore.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return Secret{}, errors.New("passportmint: the stored pairwise secret is unreadable")
	}
	plain, err := keys.Open(pairwiseColumn.Binding("", ""), env)
	if err != nil {
		return Secret{}, fmt.Errorf("passportmint: open the pairwise secret: %w", err)
	}
	defer clear(plain)
	var s stored
	if err := json.Unmarshal(plain, &s); err != nil {
		return Secret{}, errors.New("passportmint: the stored pairwise secret is unreadable")
	}
	defer clear(s.Secret)
	if s.Version != version {
		return Secret{}, fmt.Errorf("%w: version %d, its row says %d", ErrPairwiseVersion, s.Version, version)
	}
	return NewSecret(s.Version, s.Secret)
}
