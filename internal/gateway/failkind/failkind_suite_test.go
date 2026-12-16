// SPDX-License-Identifier: Apache-2.0

package failkind_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestFailkind(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Gateway Failkind Suite")
}
