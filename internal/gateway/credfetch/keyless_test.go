// SPDX-License-Identifier: Apache-2.0

package credfetch_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credfetch"
)

var _ = Describe("Keyless", func() {
	It("reports every credential of the applied revision as unknown_key", func() {
		k := credfetch.NewKeyless()
		Expect(k.Faults()).To(BeEmpty())

		a := gateway.SealedRef{OrgID: "org-1", ID: "forge-a", Hash: "sha256:a"}
		b := gateway.SealedRef{OrgID: "org-1", ID: "forge-b", Hash: "sha256:b"}
		k.Sync(context.Background(), []gateway.SealedRef{b, a, b})
		Expect(k.Faults()).To(BeEmpty(), "the list describes the applied revision, not the one being fetched")
		k.Activate([]gateway.SealedRef{b, a, b})
		Expect(k.Faults()).To(Equal([]gateway.CredentialFault{
			{ID: "forge-a", Hash: "sha256:a", Reason: gateway.FaultUnknownKey},
			{ID: "forge-b", Hash: "sha256:b", Reason: gateway.FaultUnknownKey},
		}))

		// A credential that the applied revision no longer names leaves the list.
		k.Activate([]gateway.SealedRef{a})
		Expect(k.Faults()).To(Equal([]gateway.CredentialFault{
			{ID: "forge-a", Hash: "sha256:a", Reason: gateway.FaultUnknownKey},
		}))
		k.Activate(nil)
		Expect(k.Faults()).To(BeEmpty())
	})
})
