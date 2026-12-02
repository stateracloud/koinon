// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credfetch"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// verifyCredential checks a fetched sealed credential for the credential store: the hash, the format and that
// the gateway key opens it (egress.OpenEnvelope). It returns the fixed reason of the fault, or "". The opened
// value is dropped at once and never logged.
func verifyCredential(keys *secretstore.RecipientKeyring) credfetch.Verifier {
	return func(ref gateway.SealedRef, envelope []byte) gateway.FaultReason {
		if _, err := egress.OpenEnvelope(keys, ref, envelope); err != nil {
			return egress.FaultReasonOf(err)
		}
		return ""
	}
}
