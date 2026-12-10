// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// TestMain runs this test binary as the releasegate command when KOINON_RELEASEGATE_MAIN=1: the signal
// spec sends a real signal to it and reads how the process ended.
func TestMain(m *testing.M) {
	if os.Getenv("KOINON_RELEASEGATE_MAIN") == "1" {
		main()
	}
	os.Exit(m.Run())
}

func TestReleasegate(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "releasegate")
}
