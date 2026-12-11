// SPDX-License-Identifier: Apache-2.0

package passportkeys_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// koinon-gateway seals each private passport key bound to the platform, the key table, its kid and the envelope
// column (ADR 0073 P1.2). The binding is written out here, so the contract compares the declaration with a fixed
// value; the specs of the gateway check that it seals with the same binding.
var _ = Describe("sealed columns", func() {
	for _, c := range passportkeys.SealedColumns() {
		sealedtest.ColumnContract(c, func(_, kid string) secretstore.Binding {
			return secretstore.Binding{OrgID: "platform", Table: "passport_signing_keys", RowID: kid, Column: "envelope"}
		})
	}
})
