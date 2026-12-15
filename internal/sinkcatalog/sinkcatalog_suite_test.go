// SPDX-License-Identifier: Apache-2.0

package sinkcatalog_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestSinkcatalog(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Sink catalog")
}
