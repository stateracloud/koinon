// SPDX-License-Identifier: Apache-2.0

package passportmint_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestPassportMint(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Passport mint Suite")
}
