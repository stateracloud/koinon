// SPDX-License-Identifier: Apache-2.0

package checkpoint_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/checkpoint"
	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
	"github.com/stateracloud/koinon/internal/secretstore"
)

var _ = Describe("sealed columns", func() {
	for _, c := range checkpoint.SealedColumns() {
		sealedtest.ColumnContract(c, func(org, row string) secretstore.Binding {
			if c.Table == checkpoint.EpochsTable {
				return checkpoint.EpochRowBinding(sealedtest.UUID(org), row)
			}
			return checkpoint.Binding(sealedtest.UUID(org), sealedtest.UUID(row))
		})
	}
})
