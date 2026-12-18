// SPDX-License-Identifier: Apache-2.0

package egresscallout_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestEgressCallout(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Gateway Egress Callout Suite")
}
