// SPDX-License-Identifier: Apache-2.0

package connections_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/connections"
	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
	"github.com/stateracloud/koinon/internal/secretstore"
)

var _ = Describe("sealed columns", func() {
	for _, c := range connections.SealedColumns() {
		sealedtest.ColumnContract(c, func(org, row string) secretstore.Binding {
			return connections.BindingFor(sealedtest.UUID(org), sealedtest.UUID(row))
		})
	}
})
