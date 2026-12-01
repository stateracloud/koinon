// SPDX-License-Identifier: Apache-2.0

package remoteagents_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/stateracloud/koinon/internal/remoteagents"
	"github.com/stateracloud/koinon/internal/sealed/sealedtest"
	"github.com/stateracloud/koinon/internal/secretstore"
)

var _ = Describe("sealed columns", func() {
	for _, c := range remoteagents.SealedColumns() {
		sealedtest.ColumnContract(c, func(org, row string) secretstore.Binding {
			return remoteagents.CredentialBinding(sealedtest.UUID(org), sealedtest.UUID(row))
		})
	}
})
