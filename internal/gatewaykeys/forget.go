// SPDX-License-Identifier: Apache-2.0

package gatewaykeys

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrNotLost refuses a key whose wrapped private key is still in the Secret, whatever the KMS answers (ADR 0097,
// amendment of 2026-12-17, item 2; the rule of ADR 0085 decision 13).
var ErrNotLost = errors.New("gatewaykeys: the key is not lost: its wrapped private key is still in the Secret. " +
	"Correct the access to the KMS, or, when the KMS key is really gone, back up the entry, remove it from the Secret, and run the Job again")

// ErrSecretUnreadable refuses a forget when the Job cannot read the Secret (not found, denied, an error): a read
// that fails is not a missing entry.
var ErrSecretUnreadable = errors.New("gatewaykeys: the gateway key Secret cannot be read; a read that fails is not a missing entry. " +
	"When the Secret is really gone, make it again with the entries that a backup still has, or empty, then run the Job again")

// ErrUnknownKey refuses a key ID that names no key row.
var ErrUnknownKey = errors.New("gatewaykeys: no gateway key has this ID")

// ErrPendingNotLost refuses a pending key: init and rotate retire a pending key that has no entry.
var ErrPendingNotLost = errors.New("gatewaykeys: a pending key is not forgotten; init and rotate retire it")

// ErrRetiredNotLost refuses a key that retired after a rotation: no value names it, so there is nothing to forget.
var ErrRetiredNotLost = errors.New("gatewaykeys: the key is retired after a rotation; there is nothing to forget")

// ForgetResult is what one forget run did.
type ForgetResult struct {
	KeyID       string   // the lost key
	StateBefore State    // its state before the run
	Usage       KeyUsage // the counts by kind that the run cleared
	Already     bool     // the key was forgotten by an earlier run: nothing changed
	NewKeyID    string   // the key that this run added when no key was active, or ""
}

// Forget gives up a lost gateway key (ADR 0097, amendment of 2026-12-17). It refuses a key whose entry is still in
// the Secret, whatever the KMS answers, and a Secret that it cannot read. Then one database function retires the
// key with lost_at, clears each value that only that key opens, and writes the audit events. When no key is active
// after that, Forget adds a new key and activates it as init does: it returns ErrNotLoaded with the new key in the
// result until every gateway process has loaded the new key, and the Job runs it again. A run for a key that is
// forgotten already changes nothing.
func (a Admin) Forget(ctx context.Context, keyID string) (ForgetResult, error) {
	res := ForgetResult{KeyID: keyID}
	rows, err := List(ctx, a.DB)
	if err != nil {
		return res, err
	}
	var row *Row
	for i := range rows {
		if rows[i].KeyID == keyID {
			row = &rows[i]
		}
	}
	switch {
	case row == nil:
		return res, fmt.Errorf("%w: %s", ErrUnknownKey, keyID)
	case row.State == Retired && row.LostAt != nil:
		res.StateBefore, res.Already = Retired, true
		a.logf("gateway key %s is forgotten already: nothing changes", keyID)
	case row.State == Pending:
		return res, fmt.Errorf("%w: %s", ErrPendingNotLost, keyID)
	case row.State == Retired:
		return res, fmt.Errorf("%w: %s", ErrRetiredNotLost, keyID)
	default:
		entries, ok, err := a.Secrets.Read(ctx)
		if err != nil {
			return res, fmt.Errorf("%w: %w", ErrSecretUnreadable, err)
		}
		if !ok {
			return res, fmt.Errorf("%w: the Secret %s/%s is not found", ErrSecretUnreadable, a.Secrets.Namespace, a.Secrets.Name)
		}
		if _, present := entries[keyID]; present {
			return res, fmt.Errorf("%w: %s", ErrNotLost, keyID)
		}
		var before string
		var u KeyUsage
		if err := a.DB.QueryRow(ctx, `SELECT state_before, already, mcp_credentials, state_envelopes, sign_ins,
				revoked_sign_ins, oauth_clients, passport_keys, registry_logins FROM gateway_recipient_key_forget($1, $2)`, keyID, a.Version).
			Scan(&before, &res.Already, &u.MCPCredentials, &u.StateEnvelopes, &u.SignIns, &u.RevokedSignIns,
				&u.OAuthClients, &u.PassportKeys, &u.RegistryLogins); err != nil {
			return res, forgetError(keyID, err)
		}
		res.StateBefore, res.Usage = State(before), u
		if !res.Already {
			a.logf("gateway key %s (%s) is forgotten: %d MCP credentials and %d sign-ins lost (%d revoked sign-ins kept), "+
				"%d OAuth clients cleared, %d passport keys revoked, %d registry logins lost, %d State envelopes left to retention",
				keyID, before, u.MCPCredentials, u.SignIns-u.RevokedSignIns, u.RevokedSignIns, u.OAuthClients, u.PassportKeys,
				u.RegistryLogins, u.StateEnvelopes)
		}
	}
	return a.ensureActive(ctx, res)
}

// The SQLSTATE codes of the refusals of gateway_recipient_key_forget (migration 00161). The Job checks the same
// states first; the codes map a change between that check and the function to the same errors.
const (
	codeUnknownKey = "KG001"
	codePending    = "KG002"
	codeRetired    = "KG003"
)

// forgetError maps a refusal of the database function to the error of the same check in Forget.
func forgetError(keyID string, err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case codeUnknownKey:
			return fmt.Errorf("%w: %s", ErrUnknownKey, keyID)
		case codePending:
			return fmt.Errorf("%w: %s", ErrPendingNotLost, keyID)
		case codeRetired:
			return fmt.Errorf("%w: %s", ErrRetiredNotLost, keyID)
		}
	}
	return fmt.Errorf("gatewaykeys: forget %s: %w", keyID, err)
}

// ensureActive adds and activates a new key when no key is active, as init does (item 9 of the amendment).
func (a Admin) ensureActive(ctx context.Context, res ForgetResult) (ForgetResult, error) {
	rows, err := List(ctx, a.DB)
	if err != nil {
		return res, err
	}
	if find(rows, Active) != nil {
		return res, nil
	}
	id, err := a.Add(ctx)
	if err != nil {
		return res, err
	}
	res.NewKeyID = id
	if _, err := a.Activate(ctx); err != nil {
		return res, err
	}
	return res, nil
}
