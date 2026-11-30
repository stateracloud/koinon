// SPDX-License-Identifier: Apache-2.0

package environmentroute_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestEnvironmentRoute(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Gateway Environment Route Suite")
}
