// SPDX-License-Identifier: Apache-2.0

package route_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/route"
)

// A registry login is a credential of its own kind (ADR 0139 decision 9, #2005). Code that looks for a forge
// credential never matches it, and no route may name it yet.
var _ = Describe("The kind of a credential", func() {
	hash := "sha256:" + "aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11aa11"
	cred := func(kind string) route.Credential {
		return route.Credential{
			Name: "org/acme/agent/a1/registry/c1", Kind: kind, Org: "acme", Agent: "a1", Scheme: route.SchemeBasic, User: "reader",
			OrgID: "0b9f1a2c-1111-4c2d-8e3f-000000000001", ID: "registry-0b9f1a2c-4444-4c2d-8e3f-000000000004", Hash: hash,
		}
	}

	It("counts an empty kind as forge, and a registry kind as no forge", func() {
		Expect(cred("").IsKind(route.KindForge)).To(BeTrue())
		Expect(cred(route.KindRegistry).IsKind(route.KindForge)).To(BeFalse())
		Expect(cred(route.KindRegistry).IsKind(route.KindRegistry)).To(BeTrue())
	})

	It("refuses a kind that this build does not know", func() {
		Expect(cred(route.KindRegistry).Validate()).To(Succeed())
		Expect(cred("cloud").Validate()).To(HaveOccurred())
	})

	It("refuses a route that names a registry login", func() {
		c := cred(route.KindRegistry)
		r := route.Route{Name: "r", Org: "acme", Agent: "a1", Credential: c.Name}
		_, err := route.CheckCredentials([]route.Route{r}, []route.Credential{c})
		Expect(err).To(MatchError(ContainSubstring("only a forge credential goes on a route")))
		_, err = route.CheckCredentials(nil, []route.Credential{c})
		Expect(err).NotTo(HaveOccurred())
	})
})
