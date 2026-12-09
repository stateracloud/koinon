// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// stubDir holds small shell scripts that stand in for uname, pmset, docker and caffeinate, as the
// stubs of hack/go-test-host-test.sh do.
func stubDir() (string, func(name, body string) string) {
	dir := GinkgoT().TempDir()
	return dir, func(name, body string) string {
		p := filepath.Join(dir, name)
		Expect(os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755)).To(Succeed())
		return p
	}
}

func newTestHost(env map[string]string) (*host, *bytes.Buffer) {
	var errb bytes.Buffer
	return &host{getenv: func(k string) string { return env[k] }, stderr: &errb, pid: os.Getpid()}, &errb
}

// liveProcess starts a process that lives until the spec ends and returns its pid.
func liveProcess() int {
	c := exec.CommandContext(context.Background(), "sleep", "30")
	Expect(c.Start()).To(Succeed())
	DeferCleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	return c.Process.Pid
}

// deadPid is the pid of a process that has ended and was reaped.
func deadPid() int {
	c := exec.CommandContext(context.Background(), "true")
	Expect(c.Run()).To(Succeed())
	return c.Process.Pid
}

var _ = Describe("host guards", func() {
	Describe("isoEpoch", func() {
		DescribeTable("parses the times Docker prints",
			func(in string, want int64, ok bool) {
				got, gotOK := isoEpoch(in)
				Expect(gotOK).To(Equal(ok))
				if ok {
					Expect(got).To(Equal(want))
				}
			},
			Entry("Z with nanoseconds", "2026-11-11T11:00:00.123456789Z", int64(1794394800), true),
			Entry("an offset with a colon", "2026-11-11T12:00:00.5+01:00", int64(1794394800), true),
			Entry("an offset without a colon", "2026-11-11T12:00:00+0100", int64(1794394800), true),
			Entry("no time", "Cannot connect", int64(0), false),
		)
	})

	Describe("sleptIn", func() {
		log := "2026-11-11 09:40:00 +0100 Sleep               \tEntering Sleep state due to Idle Sleep\n" +
			"2026-11-11 09:46:48 +0100 Wake                \tDarkWake to FullWake\n" +
			"2026-11-11 09:47:18 +0100 Sleep               \tEntering DarkWake state due to Notification\n" +
			"2026-11-11 12:36:30 +0100 Wake                \tDarkWake to FullWake\n" +
			"2026-11-11 12:40:00 +0100 Assertions          \tPID 1(caffeinate) Created\n"
		It("sees a Sleep inside the window", func() {
			Expect(sleptIn(log, "2026-11-11 09:47:00", "2026-11-11 12:50:00")).To(BeTrue())
		})
		It("does not count a Sleep before the window", func() {
			Expect(sleptIn(log, "2026-11-11 09:47:19", "2026-11-11 12:50:00")).To(BeFalse())
		})
		It("does not count Wake or other lines", func() {
			Expect(sleptIn(log, "2026-11-11 12:00:00", "2026-11-11 12:45:00")).To(BeFalse())
		})
		It("counts the window ends", func() {
			Expect(sleptIn(log, "2026-11-11 09:40:00", "2026-11-11 09:40:00")).To(BeTrue())
		})
	})

	Describe("keepAwake", func() {
		It("starts caffeinate -i -s -w <pid> on macOS and warns on battery", func() {
			dir, stub := stubDir()
			args := filepath.Join(dir, "caff.args")
			env := map[string]string{
				"KOINON_UNAME":      stub("uname", "echo Darwin"),
				"KOINON_CAFFEINATE": stub("caffeinate", `echo "$*" >"`+args+`"`),
				"KOINON_PMSET":      stub("pmset", `echo "Now drawing from Battery Power"`),
			}
			h, errb := newTestHost(env)
			h.keepAwake(4242)
			Expect(h.caff).NotTo(BeNil())
			Eventually(func() string { b, _ := os.ReadFile(args); return string(b) }).Should(Equal("-i -s -w 4242\n"))
			Expect(errb.String()).To(ContainSubstring("battery"))
			h.stopKeepAwake()
		})
		It("starts nothing off macOS", func() {
			dir, stub := stubDir()
			env := map[string]string{
				"KOINON_UNAME":      stub("uname", "echo Linux"),
				"KOINON_CAFFEINATE": stub("caffeinate", `touch "`+filepath.Join(dir, "ran")+`"`),
			}
			h, _ := newTestHost(env)
			h.keepAwake(4242)
			Expect(h.caff).To(BeNil())
			Expect(filepath.Join(dir, "ran")).NotTo(BeAnExistingFile())
		})
	})

	Describe("dockerPreflight", func() {
		var stub func(name, body string) string
		var env map[string]string
		BeforeEach(func() {
			_, stub = stubDir()
			env = map[string]string{"KOINON_UNAME": stub("uname", "echo Linux")}
		})
		run := func() (int, string) {
			h, errb := newTestHost(env)
			return h.dockerPreflight(context.Background()), errb.String()
		}
		It("passes a daemon whose clock matches", func() {
			env["KOINON_DOCKER"] = stub("docker", "date -u +%Y-%m-%dT%H:%M:%S.123456789Z")
			Expect(run()).To(Equal(0))
		})
		It("stops on 10 s of skew, unless KOINON_CLOCK_SKEW allows it", func() {
			old := time.Now().Add(-10 * time.Second).UTC().Format("2006-01-02T15:04:05.000000000Z")
			env["KOINON_DOCKER"] = stub("docker", "echo "+old)
			rc, msg := run()
			Expect(rc).To(Equal(3))
			Expect(msg).To(ContainSubstring("orb restart"))
			env["KOINON_CLOCK_SKEW"] = "60"
			Expect(run()).To(Equal(0))
		})
		It("lets the suites skip when the daemon is off or there is no CLI", func() {
			env["KOINON_DOCKER"] = stub("docker", `echo "Cannot connect" >&2; exit 1`)
			Expect(run()).To(Equal(0))
			env["KOINON_DOCKER"] = "koinon-no-such-docker"
			Expect(run()).To(Equal(0))
		})
		It("stops when the daemon does not answer the ping", func() {
			env["KOINON_DOCKER"] = stub("docker", "exec sleep 30")
			env["KOINON_DOCKER_PING_SECONDS"] = "1"
			rc, msg := run()
			Expect(rc).To(Equal(3))
			Expect(msg).To(ContainSubstring("Docker did not answer within 1 s"))
		})
		It("skips the clock check for a slow clock off a Mac and stops on one", func() {
			env["KOINON_DOCKER"] = stub("docker", "case $1 in info) exec sleep 30;; esac")
			env["KOINON_DOCKER_CLOCK_SECONDS"] = "1"
			rc, msg := run()
			Expect(rc).To(Equal(0))
			Expect(msg).To(ContainSubstring("skipping the clock check"))
			env["KOINON_UNAME"] = stub("uname-mac", "echo Darwin")
			rc, msg = run()
			Expect(rc).To(Equal(3))
			Expect(msg).To(ContainSubstring("Docker answers but gave no clock"))
		})
		It("does not count a slow clock read as drift", func() {
			env["KOINON_DOCKER"] = stub("docker", `case $1 in info) t=$(date -u +%Y-%m-%dT%H:%M:%S.123456789Z); sleep 3; echo "$t";; esac`)
			Expect(run()).To(Equal(0))
		})
	})

	Describe("slots", func() {
		var dir string
		var env map[string]string
		BeforeEach(func() {
			dir = GinkgoT().TempDir()
			env = map[string]string{"KOINON_GO_SLOTS": "1", "KOINON_GO_SLOTS_DIR": dir, "KOINON_GO_SLOT_POLL": "0.05"}
		})
		slotPid := func() string { b, _ := os.ReadFile(filepath.Join(dir, "slot.1", "pid")); return string(b) }
		hold := func(pid int) {
			Expect(os.MkdirAll(filepath.Join(dir, "slot.1"), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "slot.1", "pid"), []byte(strconv.Itoa(pid)+"\n"), 0o644)).To(Succeed())
		}
		// acquire runs acquireSlot until it returns or 500 ms pass.
		acquire := func(h *host) error {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			return h.acquireSlot(ctx)
		}

		It("needs no slot on Linux unless KOINON_GO_SLOTS is set", func() {
			_, stub := stubDir()
			h, _ := newTestHost(map[string]string{"KOINON_UNAME": stub("uname", "echo Linux"), "KOINON_GO_SLOTS_DIR": dir})
			Expect(acquire(h)).To(Succeed())
			Expect(h.slot).To(BeEmpty())
		})
		It("takes a free slot with its pid and frees it on release", func() {
			h, _ := newTestHost(env)
			Expect(acquire(h)).To(Succeed())
			Expect(slotPid()).To(Equal(strconv.Itoa(os.Getpid()) + "\n"))
			h.releaseSlot()
			Expect(filepath.Join(dir, "slot.1")).NotTo(BeADirectory())
		})
		It("waits while a live owner holds the slot, and says so once", func() {
			hold(liveProcess())
			h, errb := newTestHost(env)
			Expect(acquire(h)).To(MatchError(context.DeadlineExceeded))
			Expect(errb.String()).To(Equal("gates go-test: waiting for a slot (1 heavy runs at most on this machine; KOINON_GO_SLOTS, dir " + dir + ")\n"))
		})
		It("takes over the slot of a dead owner", func() {
			hold(deadPid())
			h, _ := newTestHost(env)
			Expect(acquire(h)).To(Succeed())
			Expect(slotPid()).To(Equal(strconv.Itoa(os.Getpid()) + "\n"))
		})
		It("keeps the slot of an owner it cannot signal (EPERM)", func() {
			hold(1)
			h, _ := newTestHost(env)
			Expect(acquire(h)).To(MatchError(context.DeadlineExceeded))
			Expect(slotPid()).To(Equal("1\n"))
		})
		It("does not free a slot it does not own", func() {
			hold(1)
			h, _ := newTestHost(env)
			h.slot = filepath.Join(dir, "slot.1")
			h.releaseSlot()
			Expect(slotPid()).To(Equal("1\n"))
		})
		It("puts back a slot another waiter took over during its takeover", func() {
			live := liveProcess()
			hold(999999)
			h, _ := newTestHost(env)
			raced := false
			h.probe = func(pid int) error {
				if !raced {
					raced = true
					hold(live) // the other waiter's takeover, right after this waiter saw the dead owner
					return syscall.ESRCH
				}
				return probePid(pid)
			}
			Expect(acquire(h)).To(MatchError(context.DeadlineExceeded))
			Expect(raced).To(BeTrue())
			Expect(slotPid()).To(Equal(strconv.Itoa(live) + "\n"))
			stale, _ := filepath.Glob(filepath.Join(dir, "*.stale.*"))
			Expect(stale).To(BeEmpty())
		})
	})
})
