// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestCirules(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "cirules")
}

// write puts a fixture file under root.
func write(root, rel, content string) {
	p := filepath.Join(root, rel)
	Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
	Expect(os.WriteFile(p, []byte(content), 0o644)).To(Succeed())
}

// result is one run of a check: its exit code and what it printed.
type result struct {
	rc     int
	stdout string
	stderr string
}

func (r result) all() string { return r.stdout + r.stderr }

func capture(f func(stdout, stderr *bytes.Buffer) int) result {
	var o, e bytes.Buffer
	rc := f(&o, &e)
	return result{rc, o.String(), e.String()}
}

// run1 runs a command and fails with its output.
func run1(name string, args ...string) error {
	out, err := osexec.CommandContext(context.Background(), name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %v: %w: %s", name, args, err, out)
	}
	return nil
}
