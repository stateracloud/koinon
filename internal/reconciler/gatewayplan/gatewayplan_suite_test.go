// SPDX-License-Identifier: Apache-2.0

package gatewayplan_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestGatewayPlan(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Gateway Plan Suite")
}
