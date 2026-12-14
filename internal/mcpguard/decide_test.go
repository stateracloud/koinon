// SPDX-License-Identifier: Apache-2.0

package mcpguard_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/leakguard"
	"github.com/stateracloud/koinon/internal/mcpguard"
	"github.com/stateracloud/koinon/internal/sinkclass"
)

var _ = Describe("the decision table (ADR 0091 decision 5)", func() {
	clean := leakguard.Decision{Allow: true, Reason: leakguard.ReasonPass}
	taint := leakguard.Decision{Allow: false, Reason: leakguard.ReasonTaint}
	broken := leakguard.Decision{Allow: false, Reason: leakguard.ReasonBudgetWork, Detail: "too much"}
	urlNo := leakguard.Decision{Allow: false, Reason: "url_shape", Detail: "no"}

	DescribeTable("decides", func(f mcpguard.Facts, action mcpguard.Action, reason string) {
		v := mcpguard.Decide(f)
		Expect(v.Action).To(Equal(action))
		Expect(v.Reason).To(Equal(reason))
	},
		Entry("none passes, even with both legs and a match", mcpguard.Facts{Class: sinkclass.None, BothLegs: true, Taint: taint}, mcpguard.Pass, mcpguard.ReasonInternal),
		Entry("internal passes, even with both legs and a match", mcpguard.Facts{Class: sinkclass.Internal, BothLegs: true, Taint: taint}, mcpguard.Pass, mcpguard.ReasonInternal),
		Entry("external-low, clean", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean}, mcpguard.Pass, mcpguard.ReasonClean),
		Entry("external-low, the URL rule", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, URLChecked: true, URL: urlNo}, mcpguard.Refuse, mcpguard.ReasonURLRule),
		Entry("external-low, without both legs", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean}, mcpguard.Pass, mcpguard.ReasonClean),
		Entry("external-low, both legs, many bytes: the cap never refuses", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, BothLegs: true}, mcpguard.Pass, mcpguard.ReasonClean),
		Entry("external-low, both legs, within the cap", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, BothLegs: true}, mcpguard.Pass, mcpguard.ReasonClean),
		Entry("external-low, both legs, a host outside the trusted set: approval", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, BothLegs: true, UntrustedHost: true}, mcpguard.NeedsDecision, mcpguard.ReasonBothLegs),
		Entry("external-low, one leg, a host outside the trusted set", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, UntrustedHost: true}, mcpguard.Pass, mcpguard.ReasonClean),
		Entry("external-low, both legs, a search under the ceiling", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, BothLegs: true, Search: true, SearchCeiling: 3}, mcpguard.Pass, mcpguard.ReasonClean),
		Entry("external-low, both legs, a search past the ceiling", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, BothLegs: true, Search: true, SearchCeiling: 3, SearchOver: true}, mcpguard.Refuse, mcpguard.ReasonSearchCeiling),
		Entry("external-low, one leg, a search past the ceiling", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, Search: true, SearchCeiling: 3, SearchOver: true}, mcpguard.Pass, mcpguard.ReasonClean),
		Entry("external-low, both legs, the URL rule comes first", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, BothLegs: true, UntrustedHost: true, URLChecked: true, URL: urlNo}, mcpguard.Refuse, mcpguard.ReasonURLRule),
		Entry("external-low, a match", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: taint}, mcpguard.NeedsDecision, mcpguard.ReasonTaint),
		Entry("external-high, clean", mcpguard.Facts{Class: sinkclass.ExternalHigh, Taint: clean}, mcpguard.Pass, mcpguard.ReasonClean),
		Entry("external-high, a match", mcpguard.Facts{Class: sinkclass.ExternalHigh, Taint: taint}, mcpguard.NeedsDecision, mcpguard.ReasonTaint),
		Entry("external-high, both legs", mcpguard.Facts{Class: sinkclass.ExternalHigh, Taint: clean, BothLegs: true}, mcpguard.NeedsDecision, mcpguard.ReasonBothLegs),
		Entry("an unknown class is external-high", mcpguard.Facts{Class: "", Taint: clean, BothLegs: true}, mcpguard.NeedsDecision, mcpguard.ReasonBothLegs),
		Entry("a check that could not finish refuses", mcpguard.Facts{Class: sinkclass.ExternalHigh, Taint: broken}, mcpguard.Refuse, mcpguard.ReasonCheck),
		// ADR 0091, amendment 2026-12-13: a vendor credential shape refuses an external call before the other rules.
		Entry("external-low, a vendor shape, with no leg", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, SecretShape: "github-pat"}, mcpguard.Refuse, mcpguard.ReasonSecretShape),
		Entry("external-low, a vendor shape before the URL rule", mcpguard.Facts{Class: sinkclass.ExternalLow, Taint: clean, URLChecked: true, URL: urlNo, SecretShape: "github-pat"}, mcpguard.Refuse, mcpguard.ReasonSecretShape),
		Entry("external-high, a vendor shape with both legs and a match", mcpguard.Facts{Class: sinkclass.ExternalHigh, Taint: taint, BothLegs: true, SecretShape: "github-pat"}, mcpguard.Refuse, mcpguard.ReasonSecretShape),
		Entry("an unknown class with a vendor shape is external-high", mcpguard.Facts{Class: "", SecretShape: "github-pat"}, mcpguard.Refuse, mcpguard.ReasonSecretShape),
		Entry("internal passes a vendor shape", mcpguard.Facts{Class: sinkclass.Internal, SecretShape: "github-pat"}, mcpguard.Pass, mcpguard.ReasonInternal),
		Entry("none passes a vendor shape", mcpguard.Facts{Class: sinkclass.None, SecretShape: "github-pat"}, mcpguard.Pass, mcpguard.ReasonInternal),
	)

	It("puts both legs and a match on one decision", func() {
		v := mcpguard.Decide(mcpguard.Facts{Class: sinkclass.ExternalHigh, Taint: taint, BothLegs: true})
		Expect(v.Action).To(Equal(mcpguard.NeedsDecision))
		Expect(v.Reasons).To(ConsistOf(mcpguard.ReasonBothLegs, mcpguard.ReasonTaint))
	})

	It("sets the default search ceiling at 200 searches per run (maintainer decision 2026-12-13)", func() {
		g := mcpguard.New(nil, mcpguard.Options{})
		v, err := mcpguard.DecideSearch(g, 199)
		Expect(err).NotTo(HaveOccurred())
		Expect(v.Action).To(Equal(mcpguard.Pass), "the 200th search")
		v, err = mcpguard.DecideSearch(g, 200)
		Expect(err).NotTo(HaveOccurred())
		Expect(v.Action).To(Equal(mcpguard.Refuse), "the 201st search")
		Expect(v.Reason).To(Equal(mcpguard.ReasonSearchCeiling))
	})
})
