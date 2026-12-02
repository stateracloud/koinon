// SPDX-License-Identifier: Apache-2.0

package credentialroute_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestCredentialRoute(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Gateway Credential Route Suite")
}
