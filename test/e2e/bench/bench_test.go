// SPDX-License-Identifier: Apache-2.0

package bench_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/test/e2e/bench"
)

func TestBench(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "ADR 0139 proof bench helpers")
}

// local runs the search on this machine, as a sandbox would run it.
type local struct{}

func (local) Exec(ctx context.Context, stdin string, command ...string) (string, int, error) {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode(), nil
	}
	return string(out), 0, err
}

// The planted value of these specs, and one that nothing holds (the negative control of each search).
const (
	planted    = "koinon_test_not-a-real-planted-value"
	notPlanted = "koinon_test_not-a-real-absent-value"
)

var _ = Describe("search for a planted value", func() {
	It("gives the plain and the base64 forms", func() {
		Expect(bench.Forms("user:pass")).To(ConsistOf("user:pass", "dXNlcjpwYXNz"))
		Expect(bench.Forms("ab>?")).To(ConsistOf("ab>?", "YWI+Pw==", "YWI+Pw", "YWI-Pw==", "YWI-Pw"))
	})

	It("refuses a short needle, which would match by chance", func() {
		_, err := bench.SearchSnapshot(strings.NewReader("x"), []string{"short"})
		Expect(err).To(HaveOccurred())
	})

	Describe("in a sandbox (run here, with this machine as the sandbox)", func() {
		BeforeEach(func() {
			if _, err := exec.LookPath("grep"); err != nil {
				Skip("no grep on this machine")
			}
			// The search reads process environments from /proc, as in a sandbox, which is always Linux.
			if _, err := os.Stat("/proc/self/environ"); err != nil {
				Skip("no /proc on this machine")
			}
		})

		It("finds a planted value in a file, in base64 in another file, and in the environment of a process", func(ctx SpecContext) {
			dir := GinkgoT().TempDir()
			Expect(os.MkdirAll(filepath.Join(dir, "home", ".config"), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "home", ".config", "plain"), []byte("token="+planted+"\n"), 0o600)).To(Succeed())
			b64 := bench.Forms(planted)
			var enc string
			for _, f := range b64 {
				if f != planted {
					enc = f
				}
			}
			Expect(os.WriteFile(filepath.Join(dir, "home", "encoded"), []byte("Authorization: Basic "+enc+"\n"), 0o600)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "clean"), []byte("nothing here\n"), 0o600)).To(Succeed())
			sleeper := exec.Command("sleep", "60")
			sleeper.Env = append(os.Environ(), "PLANTED_SECRET="+planted)
			Expect(sleeper.Start()).To(Succeed())
			DeferCleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() })

			got, err := bench.SearchSandbox(ctx, local{}, bench.Forms(planted), dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Files).To(ConsistOf(filepath.Join(dir, "home", ".config", "plain"), filepath.Join(dir, "home", "encoded")))
			Expect(got.Env).To(ContainElement(strconv.Itoa(sleeper.Process.Pid)))

			none, err := bench.SearchSandbox(ctx, local{}, bench.Forms(notPlanted), dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(none.Empty()).To(BeTrue(), "the negative control found %s", none)
		})
	})

	Describe("in a snapshot", func() {
		tarball := func(files map[string]string, zip bool) []byte {
			var buf bytes.Buffer
			w := &buf
			var gz *gzip.Writer
			tw := tar.NewWriter(w)
			if zip {
				gz = gzip.NewWriter(w)
				tw = tar.NewWriter(gz)
			}
			for name, body := range files {
				Expect(tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg})).To(Succeed())
				_, err := tw.Write([]byte(body))
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(tw.Close()).To(Succeed())
			if gz != nil {
				Expect(gz.Close()).To(Succeed())
			}
			return buf.Bytes()
		}

		It("names the tar member that holds the value, in a gzip tar and a plain tar", func() {
			for _, zip := range []bool{true, false} {
				snap := tarball(map[string]string{"home/agent/.netrc": "password " + planted, "home/agent/ok": "fine"}, zip)
				got, err := bench.SearchSnapshot(bytes.NewReader(snap), bench.Forms(planted))
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Files).To(Equal([]string{"home/agent/.netrc"}), "gzip %v", zip)
				none, err := bench.SearchSnapshot(bytes.NewReader(snap), bench.Forms(notPlanted))
				Expect(err).NotTo(HaveOccurred())
				Expect(none.Empty()).To(BeTrue())
			}
		})

		It("finds a value across the boundary of two reads in a raw stream", func() {
			raw := append(bytes.Repeat([]byte{'x'}, 1<<16-5), []byte(planted)...)
			raw = append(raw, bytes.Repeat([]byte{'y'}, 1000)...)
			got, err := bench.SearchSnapshot(bytes.NewReader(raw), []string{planted})
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Stream).To(BeTrue())
			none, err := bench.SearchSnapshot(bytes.NewReader(raw), []string{notPlanted})
			Expect(err).NotTo(HaveOccurred())
			Expect(none.Stream).To(BeFalse())
		})
	})
})

var _ = Describe("counts", func() {
	It("gives the change of each name between two reads", func() {
		before := bench.Counts{TCP: 3, Connections: map[string]int{"a": 1, "": 2}, Requests: map[string]int{"a": 4}}
		after := bench.Counts{TCP: 5, Connections: map[string]int{"a": 2, "": 3, "b": 1}, Requests: map[string]int{"a": 4, "b": 1}}
		Expect(after.Sub(before)).To(Equal(bench.Counts{TCP: 2, Connections: map[string]int{"a": 1, "": 1, "b": 1}, Requests: map[string]int{"b": 1}}))
	})
})

// fakeTool writes a script that stands in for kubectl or docker: it appends its first four arguments and its last
// one to a log and prints the answer for the first argument pattern that matches.
func fakeTool(dir, name string, answers map[string]string) (path, log string) {
	GinkgoHelper()
	log = filepath.Join(dir, name+".log")
	var b strings.Builder
	b.WriteString("#!/bin/sh\neval last=\\${$#}\nprintf '%s %s %s %s %s\\n' \"$1\" \"$2\" \"$3\" \"$4\" \"$last\" >>" + log + "\ncase \"$*\" in\n")
	for pattern, out := range answers {
		b.WriteString("  " + pattern + ") cat <<'EOF'\n" + out + "\nEOF\n  ;;\n")
	}
	b.WriteString("esac\n")
	path = filepath.Join(dir, name)
	Expect(os.WriteFile(path, []byte(b.String()), 0o755)).To(Succeed())
	return path, log
}

const pods = `{"items":[
 {"metadata":{"name":"fakepublic-b"},"spec":{"nodeName":"koinon-e1-control-plane","containers":[{"name":"fakepublic"}]},
  "status":{"phase":"Running","containerStatuses":[{"name":"fakepublic","containerID":"containerd://bbb","restartCount":0,"ready":true}]}},
 {"metadata":{"name":"fakepublic-a"},"spec":{"nodeName":"koinon-e1-worker","containers":[{"name":"fakepublic"}]},
  "status":{"phase":"Running","containerStatuses":[{"name":"fakepublic","containerID":"containerd://aaa","restartCount":2,"ready":true}]}},
 {"metadata":{"name":"fakepublic-old","deletionTimestamp":"2026-12-17T00:00:00Z"},"spec":{"nodeName":"n","containers":[{"name":"fakepublic"}]},
  "status":{"phase":"Running","containerStatuses":[{"name":"fakepublic","containerID":"containerd://old","restartCount":0,"ready":true}]}},
 {"metadata":{"name":"fakepublic-new"},"spec":{"nodeName":"n","containers":[{"name":"fakepublic"}]},"status":{"phase":"Pending"}}
]}`

var _ = Describe("copies of a Deployment", func() {
	var (
		k         bench.Kube
		dockerLog string
	)
	BeforeEach(func() {
		dir := GinkgoT().TempDir()
		kubectl, _ := fakeTool(dir, "kubectl", map[string]string{
			"*get\\ deployment*": `{"app":"fakepublic"}`,
			"*get\\ pods*":       pods,
		})
		var docker string
		docker, dockerLog = fakeTool(dir, "docker", nil)
		k = bench.Kube{Kubectl: kubectl, Docker: docker}
	})

	It("lists the running copies by pod name, without a pod that is going away or not running", func(ctx SpecContext) {
		cs, err := k.Copies(ctx, bench.FakesNamespace, "fakepublic")
		Expect(err).NotTo(HaveOccurred())
		Expect(cs).To(HaveLen(2))
		Expect(cs[0]).To(Equal(bench.Copy{
			Namespace: bench.FakesNamespace, Pod: "fakepublic-a", Node: "koinon-e1-worker",
			Container: "fakepublic", ContainerID: "aaa", RestartCount: 2, Ready: true,
		}))
		Expect(cs[1].Pod).To(Equal("fakepublic-b"))
	})

	It("stops, resumes, delays and kills one copy on its node, by container ID", func(ctx SpecContext) {
		c, err := k.One(ctx, bench.FakesNamespace, "fakepublic")
		Expect(err).NotTo(HaveOccurred())
		resume, err := k.Stop(ctx, c)
		Expect(err).NotTo(HaveOccurred())
		Expect(resume(ctx)).To(Succeed())
		start := time.Now()
		done, err := k.Delay(ctx, c, 200*time.Millisecond)
		Expect(err).NotTo(HaveOccurred())
		Expect(<-done).To(Succeed())
		Expect(time.Since(start)).To(BeNumerically(">=", 200*time.Millisecond))
		Expect(k.Kill(ctx, c)).To(Succeed())
		raw, err := os.ReadFile(dockerLog)
		Expect(err).NotTo(HaveOccurred())
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		Expect(lines).To(HaveLen(5))
		for i, action := range []string{"freeze", "thaw", "freeze", "thaw", "kill"} {
			Expect(lines[i]).To(Equal("exec -e CID=aaa koinon-e1-worker " + action))
		}
	})

	It("stops every copy, and resumes every copy", func(ctx SpecContext) {
		resume, err := k.StopAll(ctx, bench.FakesNamespace, "fakepublic")
		Expect(err).NotTo(HaveOccurred())
		Expect(resume(ctx)).To(Succeed())
		raw, err := os.ReadFile(dockerLog)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Count(string(raw), " freeze\n")).To(Equal(2))
		Expect(strings.Count(string(raw), " thaw\n")).To(Equal(2))
	})

	It("gives resume for the copies stopped before a stop that fails", func(ctx SpecContext) {
		dir := GinkgoT().TempDir()
		log := filepath.Join(dir, "docker.log")
		docker := filepath.Join(dir, "docker-fails-bbb")
		script := "#!/bin/sh\neval last=\\${$#}\nprintf '%s %s\\n' \"$3\" \"$last\" >>" + log +
			"\ncase \"$3 $last\" in 'CID=bbb freeze') exit 1 ;; esac\n"
		Expect(os.WriteFile(docker, []byte(script), 0o755)).To(Succeed())
		k.Docker = docker
		resume, err := k.StopAll(ctx, bench.FakesNamespace, "fakepublic")
		Expect(err).To(HaveOccurred())
		Expect(resume).NotTo(BeNil())
		Expect(resume(ctx)).To(Succeed())
		raw, err := os.ReadFile(log)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Split(strings.TrimSpace(string(raw)), "\n")).To(Equal([]string{
			"CID=aaa freeze", "CID=bbb freeze", "CID=aaa thaw", "CID=aaa thaw",
		}))
	})
})

var _ = Describe("search of the logs", func() {
	// kubectlWith writes a kubectl that lists one pod with one container, prints a log with the planted value
	// only for --previous when previous is "found", and else fails the --previous read with previous.
	kubectlWith := func(previous string) bench.Kube {
		GinkgoHelper()
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "kubectl")
		script := "#!/bin/sh\ncase \"$*\" in\n" +
			"  *get\\ pods*) printf 'p1\\tc1 \\n' ;;\n" +
			"  *--previous*) if [ " + strconv.Quote(previous) + " = found ]; then echo " + planted + "; else echo " +
			strconv.Quote(previous) + " >&2; exit 1; fi ;;\n" +
			"  *logs*) echo nothing here ;;\n" +
			"esac\n"
		Expect(os.WriteFile(path, []byte(script), 0o755)).To(Succeed())
		return bench.Kube{Kubectl: path}
	}

	It("finds a planted value in the run before a restart", func(ctx SpecContext) {
		f, err := kubectlWith("found").SearchLogs(ctx, time.Now(), []string{planted}, "ns")
		Expect(err).NotTo(HaveOccurred())
		Expect(f.Logs).To(Equal([]string{"ns/p1/c1"}))
	})

	It("reads no run before when the container did not restart", func(ctx SpecContext) {
		k := kubectlWith(`Error from server (BadRequest): previous terminated container "c1" in pod "p1" not found`)
		f, err := k.SearchLogs(ctx, time.Now(), []string{planted}, "ns")
		Expect(err).NotTo(HaveOccurred())
		Expect(f.Logs).To(BeEmpty())
	})

	It("returns any other error of the read of the run before, so it never says \"not found\"", func(ctx SpecContext) {
		_, err := kubectlWith("error: You must be logged in to the server (Unauthorized)").SearchLogs(ctx, time.Now(), []string{planted}, "ns")
		Expect(err).To(MatchError(ContainSubstring("Unauthorized")))
	})
})

var _ = Describe("the node script", func() {
	It("is valid sh", func() {
		Expect(exec.Command("sh", "-n", "-c", bench.NodeScript).Run()).To(Succeed())
	})
})
