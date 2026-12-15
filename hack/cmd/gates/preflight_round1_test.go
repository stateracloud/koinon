// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("the pid file of a claim", func() {
	It("appears whole: a reader never sees it empty or partial while runs claim and free it", func() {
		logdir := GinkgoT().TempDir()
		pf := filepath.Join(logdir, "preflight.adr.pid")
		dead := func(int) error { return syscall.ESRCH }
		var stop atomic.Bool
		var bad atomic.Value
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if b, err := os.ReadFile(pf); err == nil && string(b) != "4242\n" {
					bad.Store(string(b))
				}
			}
		}()
		for range 3000 {
			_, ok := claimGate(logdir, "adr", 4242, dead)
			Expect(ok).To(BeTrue())
			Expect(os.Remove(pf)).To(Succeed())
		}
		stop.Store(true)
		wg.Wait()
		Expect(bad.Load()).To(BeNil(), "a reader saw a pid file that was not whole")
		left, _ := filepath.Glob(filepath.Join(logdir, "*"))
		Expect(left).To(BeEmpty(), "no temporary file is left")
	})
})

var _ = Describe("preflight --stop", func() {
	It("keeps the pid file of a run it may not signal (EPERM), says so with the file's path and exits 1", func() {
		logdir := GinkgoT().TempDir()
		pf := filepath.Join(logdir, "preflight.adr.pid")
		Expect(os.WriteFile(pf, []byte("777\n"), 0o644)).To(Succeed())
		var out bytes.Buffer
		p := &preflight{stdout: &out, stderr: &out, logdir: logdir, root: "/r", probe: func(int) error { return syscall.EPERM }}
		Expect(p.stopRuns()).To(Equal(1))
		Expect(readPidFile(pf)).To(Equal("777"), "the file of a live run stays")
		Expect(out.String()).To(ContainSubstring("preflight: cannot stop run 777 (not permitted); its pid file is " + pf))
		Expect(out.String()).NotTo(ContainSubstring("no run in progress"))
	})
	It("removes the orphan temporary pid files a run that died mid-write left", func() {
		logdir := GinkgoT().TempDir()
		orphan := filepath.Join(logdir, "preflight.adr.pid.tmp.4242")
		Expect(os.WriteFile(orphan, []byte("42"), 0o644)).To(Succeed())
		var out bytes.Buffer
		p := &preflight{stdout: &out, stderr: &out, logdir: logdir, root: "/r", probe: func(int) error { return syscall.ESRCH }}
		Expect(p.stopRuns()).To(Equal(0))
		Expect(orphan).NotTo(BeAnExistingFile())
	})
	It("removes the pid file of a run that is gone", func() {
		logdir := GinkgoT().TempDir()
		pf := filepath.Join(logdir, "preflight.adr.pid")
		Expect(os.WriteFile(pf, []byte("777\n"), 0o644)).To(Succeed())
		var out bytes.Buffer
		p := &preflight{stdout: &out, stderr: &out, logdir: logdir, root: "/r", probe: func(int) error { return syscall.ESRCH }}
		Expect(p.stopRuns()).To(Equal(0))
		Expect(pf).NotTo(BeAnExistingFile())
		Expect(out.String()).To(Equal("preflight: no run in progress for /r\n"))
	})
})

var _ = Describe("the go gate", func() {
	It("runs `gates go-test` (this binary) on the changed packages with a REPORT_DIR of its own", func() {
		dir := GinkgoT().TempDir()
		GinkgoT().Chdir(dir)
		bin, stub := stubDir()
		stub("golangci-lint", "exit 0")
		GinkgoT().Setenv("PATH", bin+":"+os.Getenv("PATH"))
		Expect(os.MkdirAll("internal/foo", 0o750)).To(Succeed())
		Expect(os.MkdirAll("hack", 0o750)).To(Succeed())
		Expect(os.WriteFile("internal/foo/a.go", []byte("package foo\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile("hack/golangci-lint.sh", []byte("#!/bin/sh\nexit 0\n"), 0o755)).To(Succeed())
		rec := filepath.Join(GinkgoT().TempDir(), "rec")
		tmp := GinkgoT().TempDir()
		self := stub("gates", `printf '%s\n' "$*" >"$FAKE_REC"; echo "$REPORT_DIR" >>"$FAKE_REC"; [ -d "$REPORT_DIR" ] && echo dir >>"$FAKE_REC"; exit 3`)
		p := &preflight{
			env:  map[string]string{"PATH": os.Getenv("PATH"), "TMPDIR": tmp, "FAKE_REC": rec},
			self: self, top: dir, files: []string{"internal/foo/a.go", "README.md"},
			stdout: GinkgoWriter, stderr: GinkgoWriter,
		}
		var log bytes.Buffer
		Expect(p.gateGo(GinkgoT().Context(), &log)).To(Equal(3), "the go-test exit code is the gate's; log:\n%s", log.String())
		b, err := os.ReadFile(rec)
		Expect(err).NotTo(HaveOccurred(), "log:\n%s", log.String())
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		Expect(lines).To(HaveLen(3))
		Expect(lines[0]).To(Equal("go-test ./internal/foo"))
		Expect(lines[1]).To(HavePrefix(tmp + "/preflight-go."))
		Expect(lines[2]).To(Equal("dir"), "REPORT_DIR exists while go-test runs")
		Expect(lines[1]).NotTo(BeADirectory(), "the report directory is removed after the run")
	})
})
