// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// koinon-api seals the client secret of an admin-entered client (Clients.Enter). No writer binds the other
// columns yet (slices 3b and 4 of #237), so their binding check is skipped.
var _ = Describe("sealed columns", func() {
	for _, c := range mcpsignin.SealedColumns() {
		var binding func(org, row string) secretstore.Binding
		if c.Table == mcpsignin.ClientsTable && c.Column == mcpsignin.ClientSecretColumn {
			binding = mcpsignin.ClientSecretBinding
		}
		sealedtest.ColumnContract(c, binding)
	}
})
