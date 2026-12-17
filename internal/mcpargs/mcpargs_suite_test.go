// SPDX-License-Identifier: Apache-2.0

package mcpargs_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestMCPArgs(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "mcpargs")
}
