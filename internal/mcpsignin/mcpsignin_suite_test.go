// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestMCPSignIn(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "MCP sign-in Suite")
}
