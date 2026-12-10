// SPDX-License-Identifier: Apache-2.0

package proberoute_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestProbeRoute(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Gateway Egress Probe Route Suite")
}
