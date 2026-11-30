// SPDX-License-Identifier: Apache-2.0

package envtools_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestEnvtools(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Environment tool Suite")
}
