// SPDX-License-Identifier: Apache-2.0

package mcpservers_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
	"github.com/stateracloud/koinon/internal/secretstore"
)

var _ = Describe("sealed columns", func() {
	for _, c := range mcpservers.SealedColumns() {
		sealedtest.ColumnContract(c, func(org, row string) secretstore.Binding {
			return mcpservers.CredentialBinding(sealedtest.UUID(org), sealedtest.UUID(row))
		})
	}
})
