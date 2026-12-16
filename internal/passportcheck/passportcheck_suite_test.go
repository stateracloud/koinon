// SPDX-License-Identifier: Apache-2.0

package passportcheck_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestPassportCheck(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "passportcheck")
}
