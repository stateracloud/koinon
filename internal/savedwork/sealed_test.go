// SPDX-License-Identifier: Apache-2.0

package savedwork_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/savedwork"
	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
)

var _ = Describe("sealed columns", func() {
	for _, c := range savedwork.SealedColumns() {
		sealedtest.ColumnContract(c, savedwork.Binding)
	}
})
