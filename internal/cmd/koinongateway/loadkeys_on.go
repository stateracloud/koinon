// SPDX-License-Identifier: Apache-2.0

//go:build load

package koinongateway

import (
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// loadCredentialKeys opens the sealed MCP credentials of the replicas of the load suite (load_test.go). They run
// no key loader, because the loader needs a database. The suite sets it before it starts a replica. Only a build
// with the tag "load" has it: no other build has a route to the credentials that skips the loader
// (loadkeys_off.go).
var loadCredentialKeys *secretstore.RecipientKeyring

// loadCredentials is the credential source of a load replica: the keys of the suite, or nil when it set none.
func loadCredentials() mcpgateway.CredentialSource {
	if loadCredentialKeys == nil {
		return nil
	}
	return mcpgateway.StaticCredentials{Keys: loadCredentialKeys}
}
