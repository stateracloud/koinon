// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// TestMain runs this test binary as the gates command when KOINON_GATES_MAIN=1: the spec "gates go-test
// as a process" sends a real signal to it and reads how the process ended.
func TestMain(m *testing.M) {
	if os.Getenv("KOINON_GATES_MAIN") == "1" {
		main()
	}
	os.Exit(m.Run())
}

func TestGates(t *testing.T) {
	RegisterFailHandler(Fail)
	SetDefaultEventuallyTimeout(racescale.D(5 * time.Second))
	RunSpecs(t, "gates")
}
