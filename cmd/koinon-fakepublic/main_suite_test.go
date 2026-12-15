// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestFakePublic(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "koinon-fakepublic")
}
