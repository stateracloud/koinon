// SPDX-License-Identifier: Apache-2.0

package stateclient

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

// A copy fetches only forge credentials from koinon-api. A registry login is read from registry_connections with the
// gateway's own role (ADR 0139 decision 9, #2005), so a State that names one makes no fetch for it.
var _ = Describe("credentialRefs", func() {
	It("names the forge credentials only, also an old one with no kind", func() {
		const org = "0b9f1a2c-4444-4c2d-8e3f-000000000001"
		creds := []route.Credential{
			{Name: "forge", Kind: gateway.KindForge, OrgID: org, ID: "forge-a", Hash: "sha256:aa"},
			{Name: "old", OrgID: org, ID: "forge-b", Hash: "sha256:bb"},
			{Name: "registry", Kind: gateway.KindRegistry, OrgID: org, ID: "registry-0b9f1a2c-4444-4c2d-8e3f-000000000004", Hash: "sha256:cc"},
			{Name: "inline"},
		}
		Expect(credentialRefs(creds)).To(ConsistOf(
			gateway.SealedRef{OrgID: org, ID: "forge-a", Hash: "sha256:aa"},
			gateway.SealedRef{OrgID: org, ID: "forge-b", Hash: "sha256:bb"},
		))
	})
})
