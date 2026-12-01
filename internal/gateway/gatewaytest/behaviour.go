// SPDX-License-Identifier: Apache-2.0

package gatewaytest

import (
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:staticcheck // the Ginkgo DSL is dot-imported, as in every spec file
	. "github.com/onsi/gomega"    //nolint:staticcheck // see above
)

// The behaviour suite (ADR 0097 decision 4, step 1) states what Koinon needs from a gateway, through
// [Env] and [Gateway] and what a client sees, never through a gateway's configuration. Two
// seams carry what a client cannot see: [Gateway.Usage], the usage record the spend ledger reads
// (gateway.UsageRecord, ADR 0097 decision 3), and [KnownGap], a case the driver's gateway fails and
// a named open issue tracks.

// KnownGap runs check. When env.KnownGaps lists issue, the gateway has that gap: check must fail,
// and the case fails when it passes (the gap is closed: remove it). When the driver does not list
// issue, check runs plainly.
func KnownGap(env Env, issue string, check func()) {
	GinkgoHelper()
	why, ok := env.KnownGaps[issue]
	if !ok {
		check()
		return
	}
	failures := InterceptGomegaFailures(check)
	if len(failures) == 0 {
		Fail(fmt.Sprintf("expected failure %s now passes (%s): remove its KnownGap wrapper and its entry in the driver's KnownGaps", issue, why))
	}
	AddReportEntry("expected failure "+issue, strings.Join(append([]string{why}, failures...), "\n"))
}
