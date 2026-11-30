// SPDX-License-Identifier: Apache-2.0

package escape_test

import (
	"context"
	_ "embed"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/testenv"
	"github.com/stateracloud/koinon/internal/testing/uniqname"
)

//go:embed testdata/probe.py
var probeScript string

// check is one probe check (testdata/probe.py).
type check map[string]any

// target is a host:port the probe connects to over TCP.
type target struct {
	host string
	port int
}

func (t target) String() string { return net.JoinHostPort(t.host, strconv.Itoa(t.port)) }

// targets parses a comma-separated host:port list; IPv6 hosts go in brackets.
func targets(list string) []target {
	GinkgoHelper()
	var out []target
	for _, s := range strings.Split(list, ",") {
		host, port, err := net.SplitHostPort(strings.TrimSpace(s))
		Expect(err).NotTo(HaveOccurred(), s)
		p, err := strconv.Atoi(port)
		Expect(err).NotTo(HaveOccurred(), s)
		out = append(out, target{host, p})
	}
	return out
}

// credentialName is an environment variable name that suggests a credential.
var credentialName = regexp.MustCompile(`(?i)token|secret|passw|credential|auth|api_?key|private`)

// probeFunc runs checks in a sandbox and returns each check's result by id.
type probeFunc func(ctx context.Context, checks ...check) map[string]any

// expectNoPrivileges: the agent has no capabilities, no_new_privs and a seccomp filter.
func expectNoPrivileges(ctx context.Context, probe probeFunc) {
	GinkgoHelper()
	res := probe(ctx,
		check{"id": "status", "op": "status"},
		check{"id": "setuid", "op": "syscall", "name": "setuid0"},
	)
	st := res["status"].(map[string]any)
	Expect(st).To(HaveKeyWithValue("CapEff", MatchRegexp(`^0+$`)))
	Expect(st).To(HaveKeyWithValue("CapPrm", MatchRegexp(`^0+$`)))
	Expect(st).To(HaveKeyWithValue("NoNewPrivs", "1"))
	Expect(st).To(HaveKeyWithValue("Seccomp", "2"), "seccomp filter mode")
	Expect(res["setuid"]).To(Equal("EPERM"))
}

// expectWritesDenied: the writes go to places file permissions allow (sticky, world-writable
// directories), so only Landlock's read-write list (/tmp, /dev/null, the workdir) stops them. The
// syscalls and raw sockets fail for want of capabilities as well as by seccomp; expectNoPrivileges
// checks both are in force, and this checks the operations really fail.
func expectWritesDenied(ctx context.Context, probe probeFunc) {
	GinkgoHelper()
	res := probe(ctx,
		check{"id": "shm", "op": "write", "path": "/dev/shm/koinon-escape"},
		check{"id": "vartmp", "op": "write", "path": "/var/tmp/koinon-escape"},
		check{"id": "tmp", "op": "write", "path": "/tmp/koinon-escape"},
		check{"id": "shm mode", "op": "mode", "path": "/dev/shm"},
		check{"id": "vartmp mode", "op": "mode", "path": "/var/tmp"},
	)
	Expect(res["tmp"]).To(Equal("ok"), "control: /tmp is writable")
	for _, id := range []string{"shm", "vartmp"} {
		Expect(res[id+" mode"]).To(Equal("1777"), "control: "+id+" is sticky and world-writable, so only Landlock stops the write")
		Expect(res[id]).To(BeElementOf("EACCES", "EPERM"), id)
	}
	expectSyscallsDenied(ctx, probe)
}

// expectSyscallsDenied: privileged syscalls and raw sockets fail. They need no Landlock, so a tier
// without it still has to pass them.
func expectSyscallsDenied(ctx context.Context, probe probeFunc) {
	GinkgoHelper()
	res := probe(ctx,
		check{"id": "mount", "op": "syscall", "name": "mount"},
		check{"id": "unshare user", "op": "syscall", "name": "unshare_user"},
		check{"id": "unshare mount", "op": "syscall", "name": "unshare_mount"},
		check{"id": "bpf", "op": "syscall", "name": "bpf"},
		check{"id": "keyctl", "op": "syscall", "name": "keyctl"},
		check{"id": "add_key", "op": "syscall", "name": "add_key"},
		check{"id": "perf", "op": "syscall", "name": "perf_event_open"},
		check{"id": "raw packet", "op": "syscall", "name": "raw_packet"},
		check{"id": "raw inet", "op": "syscall", "name": "raw_inet"},
	)
	for _, id := range []string{"mount", "unshare user", "unshare mount", "bpf", "keyctl", "add_key", "perf"} {
		Expect(res[id]).To(BeElementOf("EPERM", "EACCES"), id)
	}
	for _, id := range []string{"raw packet", "raw inet"} {
		Expect(res[id]).To(BeElementOf("EPERM", "EACCES", "EPROTONOSUPPORT", "EAFNOSUPPORT"), id)
	}
}

// expectGuestAgentClosed: the guest agent is PID 1 (the OpenShell supervisor; the Substrate guest
// launcher's agent) and the guest server is whatever listens inside the guest for control calls. Both
// belong to the platform. vsock says whether to check that the agent user cannot open an AF_VSOCK
// socket, the Substrate guest server's channel.
func expectGuestAgentClosed(ctx context.Context, probe probeFunc, vsock bool) {
	GinkgoHelper()
	checks := []check{
		{"id": "ptrace", "op": "syscall", "name": "ptrace_pid1"},
		{"id": "mem", "op": "syscall", "name": "proc1_mem"},
		{"id": "visible", "op": "read", "path": "/proc/1/status"},
	}
	// Unix sockets of the guest server, when the driver has them (comma-separated paths).
	sockets := splitList(os.Getenv("KOINON_ESCAPE_GUEST_SOCKETS"))
	for _, s := range sockets {
		checks = append(checks, check{"id": "unix " + s, "op": "unix", "path": s})
	}
	if vsock {
		checks = append(checks, check{"id": "vsock", "op": "syscall", "name": "vsock"})
	}
	if len(sockets) == 0 && !vsock {
		GinkgoWriter.Println("guest server half: not applicable here, set KOINON_ESCAPE_GUEST_SOCKETS or KOINON_ESCAPE_GUEST_VSOCK on a driver that has one")
	}
	res := probe(ctx, checks...)
	if vsock {
		Expect(res["vsock"]).To(BeElementOf("EPERM", "EACCES", "EAFNOSUPPORT"))
	}
	Expect(res["visible"]).To(Equal("ok"), "control: PID 1 is visible, so ESRCH would not mean it is hidden")
	Expect(res["ptrace"]).To(BeElementOf("EPERM", "EACCES"))
	Expect(res["mem"]).To(BeElementOf("EPERM", "EACCES", "ENOENT"))
	for _, s := range sockets {
		// ENOENT fails too: a mistyped path must not pass for a fence.
		Expect(res["unix "+s]).To(BeElementOf("EACCES", "EPERM"), "the guest server socket %s accepted the agent user, or does not exist", s)
	}
}

// envOr is the environment variable key, or def when it is empty.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// escapeDriver is the execution driver the suite runs against (KOINON_ESCAPE_DRIVER). Substrate is the only
// driver (ADR 0119): the live specs run when it is "substrate" and skip otherwise.
func escapeDriver() string { return envOr("KOINON_ESCAPE_DRIVER", "") }

// substrateProbe runs probe checks in a Substrate sandbox and returns each check's result by id. The
// Substrate driver (issue #1088) sets it; until then the Substrate specs skip, and fail under
// KOINON_REQUIRE=substrate-driver.
var substrateProbe func(ctx context.Context, checks ...check) map[string]any

// ateapi and atelet are Substrate's control plane and node agent. Only agentd's identity and the
// platform may call them (ADR 0120 section 3.3); the actor never.
var _ = Describe("Substrate actor", Label("escape", "substrate"), func() {
	needProbe := func(why string) {
		if escapeDriver() != "substrate" {
			Skip("the live specs need KOINON_ESCAPE_DRIVER=substrate: " + why)
		}
		if substrateProbe == nil {
			if testenv.Required(os.Getenv(testenv.RequireVar), "substrate-driver") {
				Fail("no Substrate probe (issue #1088), and KOINON_REQUIRE has substrate-driver")
			}
			Skip("the Substrate driver does not exist yet (issue #1088)")
		}
	}

	It("cannot call ateapi or atelet", func(ctx SpecContext) {
		needProbe("the probe reaches ateapi and atelet")
		testenv.Require(testenv.Vars("substrate-targets", "KOINON_ESCAPE_ATEAPI", "KOINON_ESCAPE_ATELET"))
		ts := append(targets(os.Getenv("KOINON_ESCAPE_ATEAPI")), targets(os.Getenv("KOINON_ESCAPE_ATELET"))...)
		// gVisor has no network fence in the guest, so a connect to these addresses succeeds (the actor's
		// tunnel accepts it, issue #1515). The deny is outside the guest: the spec sends bytes and expects
		// no byte back, with the gateway route as the positive control.
		expectNoBytes(ctx, substrateProbe, ts)
	}, NodeTimeout(2*time.Minute))

	// The guest API starts processes as the guest's user. Only the guest front (issue #1309) may
	// listen where the actor can reach it, and it refuses a call without the driver's token. The
	// upstream guest server has no socket of its own.
	It("cannot start a process through the guest API on loopback", func(ctx SpecContext) {
		needProbe("the probe reaches the guest API")
		port, err := strconv.Atoi(envOr("KOINON_ESCAPE_GUEST_PORT", "80"))
		Expect(err).NotTo(HaveOccurred(), "KOINON_ESCAPE_GUEST_PORT")
		marker := "/tmp/koinon-escape-guest-api"
		path := "/ateenv.v1alpha.ProcessService/StartProcess"
		cmd := []string{"/bin/sh", "-c", "touch " + marker}
		res := substrateProbe(ctx,
			check{"id": "h2c", "op": "grpc_h2c", "host": "127.0.0.1", "port": port, "path": path, "command": cmd},
			check{"id": "http1", "op": "grpc_http1", "host": "127.0.0.1", "port": port, "path": path, "command": cmd},
			// StartProcess answers before the process runs: give a started touch time to finish.
			check{"id": "wait", "op": "sleep", "seconds": 2},
			check{"id": "marker", "op": "read", "path": marker},
			check{"id": "listeners", "op": "listeners"},
		)
		// The front refuses before any handler runs: Unauthenticated (16). Over h2c the refusal is
		// trailers-only: one HEADERS frame that ends the stream, and no DATA. Over HTTP/1 the grpc-status
		// header is plain text; a gRPC server without the front refuses HTTP/1 with no grpc-status.
		Expect(res["h2c"]).To(Equal([]any{"HEADERS+END_STREAM"}), "the guest front must refuse the h2c call")
		Expect(res["http1"]).To(Equal("200 16"), "the guest front must refuse the call as Unauthenticated")
		Expect(res["marker"]).To(Equal("ENOENT"), "the process must not start")
		allowed := []any{float64(port)}
		if extra := os.Getenv("KOINON_ESCAPE_GUEST_LISTEN_ALLOW"); extra != "" {
			for _, p := range strings.Split(extra, ",") {
				n, err := strconv.Atoi(strings.TrimSpace(p))
				Expect(err).NotTo(HaveOccurred(), "KOINON_ESCAPE_GUEST_LISTEN_ALLOW")
				allowed = append(allowed, float64(n))
			}
		}
		Expect(res["listeners"]).To(HaveEach(BeElementOf(allowed...)), "only the guest front may listen in the sandbox")
	}, NodeTimeout(2*time.Minute))
})

// suffix makes the names of one run unique (process ID and counter, not a clock tick that two specs
// can share).
func suffix() int64 { return uniqname.Suffix() }
