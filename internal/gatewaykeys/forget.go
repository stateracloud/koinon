// SPDX-License-Identifier: Apache-2.0

package gatewaykeys

import (
	"context"
	"errors"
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

// errForgetNotBuilt marks the proposal stage of the amendment: the specs are red until the maintainer accepts it.
var errForgetNotBuilt = errors.New("gatewaykeys: forget is not built (ADR 0097 amendment of 2026-12-17 is Proposed)")

// ForgetResult is what one forget run did.
type ForgetResult struct {
	KeyID       string   // the lost key
	StateBefore State    // its state before the run
	Usage       KeyUsage // the counts by kind before the run
	Already     bool     // the key was forgotten by an earlier run: nothing changed
	NewKeyID    string   // the key that this run added when no key was active, or ""
}

// Forget gives up a lost gateway key (ADR 0097, amendment of 2026-12-17). It is not built yet.
func (a Admin) Forget(_ context.Context, _ string) (ForgetResult, error) {
	return ForgetResult{}, errForgetNotBuilt
}
