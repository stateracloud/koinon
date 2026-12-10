// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
)

// No writer binds these columns yet (slices 3b and 4 of #237), so the binding check is skipped.
var _ = Describe("sealed columns", func() {
	for _, c := range mcpsignin.SealedColumns() {
		sealedtest.ColumnContract(c, nil)
	}
})
