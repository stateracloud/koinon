// SPDX-License-Identifier: Apache-2.0

package tracedest_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/tracedest"
)

var _ = Describe("sealed columns", func() {
	for _, c := range tracedest.SealedColumns() {
		sealedtest.ColumnContract(c, func(org, row string) secretstore.Binding {
			if c.Platform {
				return tracedest.PlatformBinding()
			}
			return tracedest.Binding(sealedtest.UUID(org), sealedtest.UUID(row))
		})
	}
})
