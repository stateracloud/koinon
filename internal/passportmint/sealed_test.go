// SPDX-License-Identifier: Apache-2.0

package passportmint_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/passportmint"
	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// koinon-api seals the pairwise secret bound to the platform, its table, the row platform and the secret column
// (ADR 0073 P4.4). The binding is written out here, so the contract compares the declaration with a fixed value;
// the specs of the token service check that a secret it seals opens again.
var _ = Describe("sealed columns", func() {
	for _, c := range passportmint.SealedColumns() {
		sealedtest.ColumnContract(c, func(_, _ string) secretstore.Binding {
			return secretstore.Binding{OrgID: "platform", Table: "passport_pairwise_secret", RowID: "platform", Column: "secret"}
		})
	}
})
