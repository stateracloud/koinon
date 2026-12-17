// SPDX-License-Identifier: Apache-2.0

package gatewaykeys

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// The refusals of gateway_recipient_key_forget map to the errors of the same checks in Forget, so a key that changes
// between the check and the function gets the same answer.
func TestForgetErrorMapsTheCodesOfTheFunction(t *testing.T) {
	for code, want := range map[string]error{
		codeUnknownKey: ErrUnknownKey,
		codePending:    ErrPendingNotLost,
		codeRetired:    ErrRetiredNotLost,
	} {
		err := forgetError("gk-00000000000000c1", &pgconn.PgError{Code: code})
		if !errors.Is(err, want) {
			t.Errorf("code %s: got %v, want %v", code, err, want)
		}
	}
	// The control: another refusal of the database is not one of the three.
	other := forgetError("gk-00000000000000c1", &pgconn.PgError{Code: "23514"})
	for _, e := range []error{ErrUnknownKey, ErrPendingNotLost, ErrRetiredNotLost} {
		if errors.Is(other, e) {
			t.Errorf("a check_violation maps to %v", e)
		}
	}
	var pg *pgconn.PgError
	if !errors.As(other, &pg) {
		t.Error("another refusal keeps the database error")
	}
}
