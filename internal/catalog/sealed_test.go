// SPDX-License-Identifier: Apache-2.0

package catalog_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
	"github.com/stateracloud/koinon/internal/secretstore"
)

var _ = Describe("sealed columns", func() {
	bind := map[string]func(org, row string) secretstore.Binding{
		catalog.KeyColumn: func(org, row string) secretstore.Binding {
			return catalog.KeyBinding(sealedtest.UUID(org), sealedtest.UUID(row))
		},
		catalog.CostKeyColumn: func(org, row string) secretstore.Binding {
			return catalog.CostKeyBinding(sealedtest.UUID(org), sealedtest.UUID(row))
		},
	}
	for _, c := range catalog.SealedColumns() {
		sealedtest.ColumnContract(c, bind[c.Column])
	}
})
