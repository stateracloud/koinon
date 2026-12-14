// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The host guards of a go-test run (issue 551), it replaced the bash host guards (deleted in #1690). A Mac that sleeps
// in the middle of a run stalls Docker and its port forwards, and every suite that shares the run's
// Postgres times out together; the run then reports dozens of product failures. These guards keep the
// host awake for the run, refuse a start when Docker or its clock is wrong, say after the run that the
// host slept, and cap the heavy runs on one machine.
//
// Prior art: caffeinate(8) `-w <pid>` ties an assertion to a process (no timer to run out); `pmset -g
// log` is Apple's own record of Sleep/Wake events; the slot lock is a mkdir lock, the portable form
// (macOS has no flock) used by git's own lockfiles and by GNU make's jobserver idea of "N tokens for
// the whole machine".
//
// Test hooks (env): KOINON_UNAME, KOINON_PMSET, KOINON_DOCKER, KOINON_CAFFEINATE name the commands to
// use instead of uname, pmset, docker and caffeinate.

const msgPrefix = "gates go-test: "

type host struct {
	getenv func(string) string
	stderr io.Writer
	pid    int // the owner pid written to a slot, and the process caffeinate waits for
	caff   *exec.Cmd
	slot   string
	probe  func(pid int) error // kill -0; specs replace it
}

func (h *host) say(format string, a ...any) {
	_, _ = fmt.Fprintf(h.stderr, msgPrefix+format+"\n", a...)
}

func (h *host) cmd(env, def string) string {
	if v := h.getenv(env); v != "" {
		return v
	}
	return def
}

func (h *host) envInt(key string, def int) int {
	if n, err := strconv.Atoi(h.getenv(key)); err == nil {
		return n
	}
	return def
}

func (h *host) isMac() bool {
	out, _ := exec.CommandContext(context.Background(), h.cmd("KOINON_UNAME", "uname"), "-s").Output() //nolint:gosec // uname or the test hook
	return strings.TrimSpace(string(out)) == "Darwin"
}

// keepAwake keeps the machine awake until the process pid ends: caffeinate -i (idle sleep) -s (system
// sleep; AC power only, on battery macOS ignores it, so say so). Not on macOS: nothing happens.
func (h *host) keepAwake(pid int) {
	if !h.isMac() {
		return
	}
	name, err := exec.LookPath(h.cmd("KOINON_CAFFEINATE", "caffeinate"))
	if err != nil {
		h.say("no caffeinate; the Mac may sleep during the run")
		return
	}
	// A group of its own, so a signal to the terminal's group does not end it before the run's cleanup.
	c := exec.CommandContext(context.Background(), name, "-i", "-s", "-w", strconv.Itoa(pid)) //nolint:gosec // caffeinate or the test hook
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if c.Start() == nil {
		h.caff = c
		go func() { _ = c.Wait() }()
	}
	if pm, err := exec.LookPath(h.cmd("KOINON_PMSET", "pmset")); err == nil {
		out, _ := exec.CommandContext(context.Background(), pm, "-g", "batt").Output() //nolint:gosec // pmset or the test hook
		if bytes.Contains(out, []byte("Battery Power")) {
			h.say("running on battery; caffeinate -s does not stop sleep without AC power. Plug in for a long run")
		}
	}
}

func (h *host) stopKeepAwake() {
	if h.caff != nil && h.caff.Process != nil {
		_ = killGroup(h.caff.Process.Pid, syscall.SIGTERM)
	}
}

var (
	fracRe   = regexp.MustCompile(`\.[0-9]+`)
	offColon = regexp.MustCompile(`([+-][0-9]{2}):([0-9]{2})$`)
)

// isoEpoch is the epoch second of an ISO 8601 time as Docker prints it (2026-11-11T11:44:29.123456789Z,
// or with an offset); false when it cannot parse.
func isoEpoch(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	s = fracRe.ReplaceAllString(s, "")
	if strings.HasSuffix(s, "Z") {
		s = strings.TrimSuffix(s, "Z") + "+0000"
	}
	s = offColon.ReplaceAllString(s, "$1$2")
	t, err := time.Parse("2006-01-02T15:04:05-0700", s)
	if err != nil {
		return 0, false
	}
	return t.Unix(), true
}

// Answers of dockerRun, as the returns of host_docker_run.
const (
	dockerOK      = 0 // answered
	dockerNoAnswr = 2 // no answer within the deadline
	dockerError   = 1 // no docker CLI, or it answered with an error (no daemon: the suites skip)
)

// dockerRun runs `docker <args>` under a deadline of limit seconds and returns its stdout. When run
// ends first (a signal stopped the run), the answer is dockerError: the caller checks run itself.
func (h *host) dockerRun(run context.Context, limit int, args ...string) (string, int) {
	name, err := exec.LookPath(h.cmd("KOINON_DOCKER", "docker"))
	if err != nil {
		return "", dockerError
	}
	ctx, cancel := context.WithTimeout(run, time.Duration(limit)*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...) //nolint:gosec // docker or the test hook
	var out bytes.Buffer
	c.Stdout = &out
	c.WaitDelay = time.Second
	err = c.Run()
	switch {
	case run.Err() != nil:
		return "", dockerError
	case ctx.Err() != nil:
		return "", dockerNoAnswr
	case err != nil:
		return "", dockerError
	}
	return out.String(), dockerOK
}

// dockerPreflight runs before the tests: Docker answers, and its clock (the daemon's VM, which every
// container shares) is within KOINON_CLOCK_SKEW seconds (default 2) of the host's. Returns 3 with a
// message when not, else 0. No Docker CLI or a daemon that answers with an error is not a problem here:
// testenv skips. Two steps with a deadline each (issue 945): the daemon must answer a ping (`docker
// version`, which asks /version only) within KOINON_DOCKER_PING_SECONDS (default 30); then the clock is
// read (`docker info`) within KOINON_DOCKER_CLOCK_SECONDS (default 10). A daemon that answered the ping
// but not the clock read is slow, not dead: on a Mac that is the stalled VM this check is for (3);
// elsewhere the clock check is skipped with a note.
func (h *host) dockerPreflight(ctx context.Context) int {
	maxSkew := h.envInt("KOINON_CLOCK_SKEW", 2)
	ping := h.envInt("KOINON_DOCKER_PING_SECONDS", 30)
	clock := h.envInt("KOINON_DOCKER_CLOCK_SECONDS", 10)
	switch _, rc := h.dockerRun(ctx, ping, "version", "--format", "{{.Server.Version}}"); rc {
	case dockerOK:
	case dockerNoAnswr:
		h.say("Docker did not answer within %d s; restart it (OrbStack: orb restart) and run again", ping)
		return 3
	default:
		return 0
	}
	before := time.Now().Unix()
	ts, rc := h.dockerRun(ctx, clock, "info", "--format", "{{.SystemTime}}")
	now := time.Now().Unix()
	switch rc {
	case dockerOK:
	case dockerNoAnswr:
		if h.isMac() {
			h.say("Docker answers but gave no clock within %d s; restart it (OrbStack: orb restart) and run again", clock)
			return 3
		}
		h.say("Docker gave no clock within %d s; skipping the clock check (it is for a Mac VM)", clock)
		return 0
	default:
		return 0
	}
	ts = strings.TrimRight(ts, "\n")
	dock, ok := isoEpoch(ts)
	if !ok {
		h.say("cannot read the Docker clock (%s); skipping the clock check", ts)
		return 0
	}
	// The daemon stamps its time somewhere inside the call, so a slow `info` is not drift: the skew is
	// the distance from the stamp to the window [before, now] of the call (0 inside it).
	var skew int64
	switch {
	case dock < before:
		skew = before - dock
	case dock > now:
		skew = dock - now
	}
	if skew > int64(maxSkew) {
		h.say("the Docker clock differs from this host by %d s (limit %d s); time-based specs would fail. Restart Docker (OrbStack: orb restart) and run again", skew, maxSkew)
		return 3
	}
	return 0
}

var offsetRe = regexp.MustCompile(`^[+-][0-9]{4}$`)

// sleptIn reads `pmset -g log` output: is there a Sleep event whose local time ("YYYY-MM-DD
// HH:MM:SS", the first two fields) is within [from, to]?
func sleptIn(log, from, to string) bool {
	for line := range strings.SplitSeq(log, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || !offsetRe.MatchString(f[2]) || f[3] != "Sleep" {
			continue
		}
		if t := f[0] + " " + f[1]; t >= from && t <= to {
			return true
		}
	}
	return false
}

// sleptBetween: did the host sleep between two local times? Not on macOS, or with no pmset: false.
func (h *host) sleptBetween(from, to string) bool {
	if !h.isMac() {
		return false
	}
	pm, err := exec.LookPath(h.cmd("KOINON_PMSET", "pmset"))
	if err != nil {
		return false
	}
	out, _ := exec.CommandContext(context.Background(), pm, "-g", "log").Output() //nolint:gosec // pmset or the test hook
	return sleptIn(string(out), from, to)
}

// probePid is kill -0: nil when the process lives, ESRCH when there is none, EPERM when it lives but
// cannot be signalled (as in a sandbox).
func probePid(pid int) error {
	return syscall.Kill(pid, 0)
}

// acquireSlot: at most KOINON_GO_SLOTS (default 2) heavy runs at once. A slot is a directory holding
// the pid of its owner; a dead owner's slot is taken over. Waits, printing one line, until ctx ends.
// Not on a Linux CI runner unless KOINON_GO_SLOTS is set: those runs are alone on their machine.
func (h *host) acquireSlot(ctx context.Context) error {
	if h.getenv("KOINON_GO_SLOTS") == "" && !h.isMac() {
		return nil
	}
	n := h.envInt("KOINON_GO_SLOTS", 2)
	base := h.getenv("KOINON_GO_SLOTS_DIR")
	if base == "" {
		base = filepath.Join(h.cmd("TMPDIR", "/tmp"), "koinon-go-slots")
	}
	if err := os.MkdirAll(base, 0o750); err != nil {
		return err
	}
	poll := 2 * time.Second
	if f, err := strconv.ParseFloat(h.getenv("KOINON_GO_SLOT_POLL"), 64); err == nil {
		poll = time.Duration(f * float64(time.Second))
	}
	probe := h.probe
	if probe == nil {
		probe = probePid
	}
	me := strconv.Itoa(h.pid)
	told := false
	for {
		retry := false
		for i := 1; i <= n && !retry; i++ {
			d := filepath.Join(base, "slot."+strconv.Itoa(i))
			if os.Mkdir(d, 0o750) == nil {
				// The pid appears whole: a reader never sees an empty file.
				tmp := filepath.Join(d, "pid."+me)
				if err := os.WriteFile(tmp, []byte(me+"\n"), 0o644); err != nil { //nolint:gosec // a pid, read by other runs
					return err
				}
				if err := os.Rename(tmp, filepath.Join(d, "pid")); err != nil {
					return err
				}
				h.slot = d
				return nil
			}
			owner := readPid(d)
			if owner == "" {
				continue
			}
			pid, err := strconv.Atoi(owner)
			if err != nil {
				continue // not a pid: kill -0 fails without ESRCH, so the slot counts as held
			}
			// Dead only on ESRCH: in a sandbox kill -0 on another run's process fails with EPERM and
			// that process is alive.
			if !errors.Is(probe(pid), syscall.ESRCH) {
				continue
			}
			// Atomic takeover: of several waiters only one rename wins; the others retry the mkdir. The
			// pid was read before the rename, so another waiter may have taken the slot over in between:
			// read the pid again inside the moved dir and delete it only if it is still the dead owner's.
			stale := d + ".stale." + me
			if os.Rename(d, stale) == nil {
				if readPid(stale) == owner {
					_ = os.RemoveAll(stale)
				} else if _, err := os.Lstat(d); errors.Is(err, os.ErrNotExist) {
					_ = os.Rename(stale, d) // a live slot: put it back
				}
				retry = true
			}
		}
		if retry {
			continue
		}
		if !told {
			h.say("waiting for a slot (%d heavy runs at most on this machine; KOINON_GO_SLOTS, dir %s)", n, base)
			told = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func readPid(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "pid")) //nolint:gosec // a slot directory of this tool
	return strings.TrimRight(string(b), "\n")
}

// releaseSlot frees the slot only while it is still ours.
func (h *host) releaseSlot() {
	if h.slot != "" && readPid(h.slot) == strconv.Itoa(h.pid) {
		_ = os.RemoveAll(h.slot)
	}
	h.slot = ""
}

// hostGuard runs one guard for hack/go-test-host-test.sh: the same calls as the bash functions.
func hostGuard(args []string, stdout, stderr io.Writer) int {
	h := &host{getenv: os.Getenv, stderr: stderr, pid: os.Getpid()}
	if len(args) == 0 {
		return usage(stderr)
	}
	switch {
	case args[0] == "keep-awake" && len(args) == 2:
		pid, err := strconv.Atoi(args[1])
		if err != nil {
			return usage(stderr)
		}
		h.keepAwake(pid) // caffeinate outlives this process; it waits for pid
		if h.caff != nil {
			_, _ = fmt.Fprintln(stdout, h.caff.Process.Pid)
		} else {
			_, _ = fmt.Fprintln(stdout)
		}
		return 0
	case args[0] == "docker-preflight" && len(args) == 1:
		return h.dockerPreflight(context.Background())
	case args[0] == "iso-epoch" && len(args) == 2:
		if t, ok := isoEpoch(args[1]); ok {
			_, _ = fmt.Fprintln(stdout, t)
		}
		return 0
	case args[0] == "slept-between" && len(args) == 3:
		if h.sleptBetween(args[1], args[2]) {
			return 0
		}
		return 1
	case args[0] == "acquire-slot" && len(args) == 1:
		if err := h.acquireSlot(context.Background()); err != nil {
			_, _ = fmt.Fprintln(stderr, "gates:", err)
			return 1
		}
		h.releaseSlot()
		return 0
	}
	return usage(stderr)
}
