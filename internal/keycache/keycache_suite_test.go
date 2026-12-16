// SPDX-License-Identifier: Apache-2.0

package keycache_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestKeyCache(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Key Cache Suite")
}
