// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("reuseSources", func() {
	It("names only files that exist: git hash-object stops at the first one it cannot read, and the gate programs after it would stop counting", func() {
		for _, f := range reuseSources {
			_, err := os.Stat(filepath.Join("..", "..", "..", f))
			Expect(err).NotTo(HaveOccurred(), "reuseSources names %s", f)
		}
	})
})
