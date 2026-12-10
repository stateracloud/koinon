// SPDX-License-Identifier: Apache-2.0

package passportkeys_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestPassportKeys(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Passport keys Suite")
}
