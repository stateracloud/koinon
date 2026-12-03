// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"log/slog"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credfetch"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/stateclient"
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

// stateCredentials picks the credential store that the State client syncs. A copy with the gateway keys
// uses fetched. A copy that serves the egress routes on the MCP half without a recipient key cannot open a
// forge credential, so it must never ack one as served: it reports every named credential as unknown_key
// (credfetch.Keyless), and the reconciler keeps those routes not served. Any other copy names none (nil).
func stateCredentials(fetched *credfetch.Store, egressOn, mcpHalf bool, log *slog.Logger) stateclient.CredentialSyncer {
	switch {
	case fetched != nil:
		return fetched
	case egressOn && mcpHalf:
		log.Warn("koinon-gateway serves egress routes on the MCP half without --recipient-key-dir; it cannot open forge credentials, so it reports each one as unknown_key and every credentialed egress route stays not served")
		return credfetch.NewKeyless()
	}
	return nil
}
