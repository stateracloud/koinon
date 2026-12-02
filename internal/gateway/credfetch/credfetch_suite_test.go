// SPDX-License-Identifier: Apache-2.0

package credfetch_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestCredfetch(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Gateway Credential Fetch Suite")
}
