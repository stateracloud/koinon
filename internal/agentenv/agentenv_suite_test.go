// SPDX-License-Identifier: Apache-2.0

package agentenv_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestAgentenv(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Agent environment spec and policy")
}
