// SPDX-License-Identifier: Apache-2.0

package jws_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestJWS(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "JWS Suite")
}
