// SPDX-License-Identifier: Apache-2.0

package e2e_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/test/e2e/bench"
)

// The proof bench of ADR 0139 checks itself (decision 14, issue #2003): each counter and each search must find a
// planted case, and must find nothing where nothing was planted, before a spec of a slice may trust it. The specs
// of the slices are in egress0139_test.go.
//
// The bench reaches the fakes from this machine through a port-forward to one pod, and gives each TLS connection
// the SNI name and the Host header that a sandbox's client would send. The search runs in a stand-in pod made from
// the image of the install's Postgres (it is on the node already, and has sh and GNU grep): the same search
// program that a spec runs in a sandbox. The copy specs come last, because a killed or a rolled copy starts its
// counters again.
var _ = Describe("the ADR 0139 proof bench", Ordered, Label("bench"), func() {
	var (
		k    bench.Kube
		pool *x509.CertPool
	)

	BeforeAll(func() {
		kubectl := os.Getenv("KOINON_E2E_KUBECTL")
		Expect(kubectl).NotTo(BeEmpty(), "KOINON_E2E_KUBECTL")
		k = bench.Kube{Kubectl: kubectl, Docker: os.Getenv("KOINON_E2E_DOCKER")}
		caFile := os.Getenv("KOINON_E2E_FAKEMCP_CA")
		Expect(caFile).NotTo(BeEmpty(), "KOINON_E2E_FAKEMCP_CA: the run CA, which signed the certificate of each fake")
		ca, err := os.ReadFile(caFile)
		Expect(err).NotTo(HaveOccurred())
		pool = x509.NewCertPool()
		Expect(pool.AppendCertsFromPEM(ca)).To(BeTrue())
	})

	// forward opens a port-forward to one pod of a fake and returns its local address.
	forward := func(ctx context.Context, c bench.Copy) string {
		GinkgoHelper()
		return portForwardIn(ctx, k.Kubectl, c.Namespace, "pod/"+c.Pod, "8443")
	}
	type reply struct {
		code     int
		header   http.Header
		body     string
		duration time.Duration
	}
	// send sends one request over a new TLS connection to addr, with the SNI name and the Host header of host, as a
	// client in a sandbox sends it to that name. It follows no redirect.
	send := func(ctx context.Context, addr, host, method, path, auth string, timeout time.Duration) (reply, error) {
		tr := &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			},
		}
		defer tr.CloseIdleConnections()
		cl := &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		req, err := http.NewRequestWithContext(ctx, method, "https://"+host+path, nil)
		if err != nil {
			return reply{}, err
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		start := time.Now()
		resp, err := cl.Do(req)
		if err != nil {
			return reply{duration: time.Since(start)}, err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		return reply{code: resp.StatusCode, header: resp.Header, body: string(b), duration: time.Since(start)}, err
	}
	get := func(ctx context.Context, addr, host, path, auth string) reply {
		GinkgoHelper()
		r, err := send(ctx, addr, host, http.MethodGet, path, auth, 20*time.Second)
		Expect(err).NotTo(HaveOccurred())
		return r
	}
	one := func(ctx context.Context, deployment string) bench.Copy {
		GinkgoHelper()
		c, err := k.One(ctx, bench.FakesNamespace, deployment)
		Expect(err).NotTo(HaveOccurred())
		return c
	}

	It("counts TLS connections by SNI name and requests by Host at the fake public host, and nothing for a name that got nothing", func(ctx SpecContext) {
		fake := bench.PublicFake(k)
		addr := forward(ctx, one(ctx, "fakepublic"))
		before, err := fake.Counts(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(get(ctx, addr, bench.PublicHost, "/page", "").code).To(Equal(http.StatusOK))
		Expect(get(ctx, addr, bench.PublicHost, "/page", "").code).To(Equal(http.StatusOK))
		Expect(get(ctx, addr, bench.DownloadsHost, "/page", "").code).To(Equal(http.StatusOK))
		Eventually(func(g Gomega) {
			after, err := fake.Counts(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			d := after.Sub(before)
			g.Expect(d.Connections).To(HaveKeyWithValue(bench.PublicHost, 2))
			g.Expect(d.Connections).To(HaveKeyWithValue(bench.DownloadsHost, 1))
			// Only the bench's names: the kubelet's readiness probe is counted too, under the pod address.
			g.Expect(d.Requests).To(HaveKeyWithValue(bench.PublicHost, 2), "the requests of the bench under its name")
			g.Expect(d.Requests).To(HaveKeyWithValue(bench.DownloadsHost, 1))
			g.Expect(d.TCP).To(BeNumerically(">=", 3))
			g.Expect(d.Connections).NotTo(HaveKey(bench.PrivateHost), "the negative control: a name that got nothing has no count")
		}).WithContext(ctx).WithTimeout(racescale.D(10 * time.Second)).Should(Succeed())
	})

	It("serves a package for each of pip, npm, Go, Cargo and Maven at the fake public host", func(ctx SpecContext) {
		addr := forward(ctx, one(ctx, "fakepublic"))
		for path, marker := range map[string]string{
			"/simple/koinon-e2e-hello/":                                                     "koinon_e2e_hello-1.0-py3-none-any.whl",
			"/npm/koinon-e2e-hello":                                                         "koinon-e2e-hello-1.0.0.tgz",
			"/go/hello?go-get=1":                                                            "go-import",
			"/goproxy/" + bench.PublicHost + "/go/hello/@v/list":                            "v1.0.0",
			"/cargo/index/ko/in/koinon-e2e-hello":                                           `"cksum"`,
			"/maven2/dev/koinon/e2e/koinon-e2e-hello/maven-metadata.xml":                    "<release>1.0.0</release>",
			"/maven2/dev/koinon/e2e/koinon-e2e-hello/1.0.0/koinon-e2e-hello-1.0.0.jar.sha1": "",
		} {
			r := get(ctx, addr, bench.PublicHost, path, "")
			Expect(r.code).To(Equal(http.StatusOK), path)
			Expect(r.body).To(ContainSubstring(marker), path)
		}
	})

	It("is a private registry: 401 without its login, the name of the login it got, the headers it got, and a redirect to a second host", func(ctx SpecContext) {
		fake := bench.RegistryFake(k)
		addr := forward(ctx, one(ctx, "fakeregistry"))
		basicA := "Basic " + base64.StdEncoding.EncodeToString([]byte(bench.RegistryUserA+":"+bench.RegistryPasswordA))
		bearerB := "Bearer " + bench.RegistryTokenB
		const page = "/simple/koinon-e2e-hello/"

		Expect(get(ctx, addr, bench.RegistryHost, page, "").code).To(Equal(http.StatusUnauthorized), "no login")
		Expect(get(ctx, addr, bench.RegistryHost, page, "Bearer koinon_test_not-a-real-wrong-token").code).To(Equal(http.StatusUnauthorized), "a wrong login")
		Expect(get(ctx, addr, bench.RegistryHost, page, basicA).code).To(Equal(http.StatusOK))
		Expect(get(ctx, addr, bench.RegistryHost, page, bearerB).code).To(Equal(http.StatusOK))
		reqs, err := fake.Requests(ctx)
		Expect(err).NotTo(HaveOccurred())
		// The bench's requests only: the kubelet's readiness probe (GET /headers at the pod address) is recorded too.
		var logins []string
		for _, r := range reqs {
			if r.Host == bench.RegistryHost && r.Path == page {
				logins = append(logins, r.Login)
			}
		}
		Expect(len(logins)).To(BeNumerically(">=", 4))
		Expect(logins[len(logins)-4:]).To(Equal([]string{"", "", bench.RegistryLoginA, bench.RegistryLoginB}))

		h := get(ctx, addr, bench.RegistryHost, "/headers", "Bearer koinon_test_not-a-real-sandbox-token")
		Expect(h.code).To(Equal(http.StatusOK), "/headers needs no login")
		var echoed map[string][]string
		Expect(json.Unmarshal([]byte(h.body), &echoed)).To(Succeed())
		Expect(echoed).To(HaveKeyWithValue("Authorization", []string{"Bearer koinon_test_not-a-real-sandbox-token"}))
		Expect(echoed).To(HaveKeyWithValue("Host", []string{bench.RegistryHost}))

		Expect(get(ctx, addr, bench.RegistryHost, "/download/files/koinon_e2e_hello-1.0-py3-none-any.whl", "").code).
			To(Equal(http.StatusUnauthorized), "the download needs the login too")
		d := get(ctx, addr, bench.RegistryHost, "/download/files/koinon_e2e_hello-1.0-py3-none-any.whl", basicA)
		Expect(d.code).To(Equal(http.StatusFound))
		Expect(d.header.Get("Location")).To(Equal("https://" + bench.DownloadsHost + "/files/koinon_e2e_hello-1.0-py3-none-any.whl"))
	})

	// The planted values of the stand-in sandbox: obviously fake test values.
	const (
		envValue  = "koinon_test_not-a-real-bench-env-value"
		fileValue = "koinon_test_not-a-real-bench-file-value"
		logValue  = "koinon_test_not-a-real-bench-log-value"
		absent    = "koinon_test_not-a-real-bench-absent-value"
	)
	var (
		standinPod   string
		standinStart time.Time
	)
	// standin starts, once, a stand-in sandbox in the fakes namespace: a pod made from the install's Postgres image
	// (it has a shell, glibc and tar), with envValue in the environment of its first process and logValue in its log.
	// The specs that use it share it; AfterAll deletes it.
	standin := func(ctx context.Context) podSandbox {
		GinkgoHelper()
		if standinPod != "" {
			return podSandbox{kubectl: k.Kubectl, namespace: bench.FakesNamespace, pod: standinPod}
		}
		standinStart = time.Now().Add(-time.Minute)
		out, err := exec.CommandContext(ctx, k.Kubectl, "-n", "koinon", "get", "pod", "-l", "cnpg.io/instanceRole=primary",
			"-o", `jsonpath={.items[0].spec.containers[?(@.name=="postgres")].image}`).Output()
		Expect(err).NotTo(HaveOccurred())
		image := strings.TrimSpace(string(out))
		Expect(image).NotTo(BeEmpty(), "the image of the primary Postgres pod")

		pod := "bench-standin"
		manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s, labels: {app: bench-standin}}
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  containers:
    - name: standin
      image: %s
      command: ["sh", "-c", "echo \"bench log $BENCH_LOG\"; unset BENCH_LOG; exec sleep 3600"]
      env:
        - {name: BENCH_ENV, value: %q}
        - {name: BENCH_LOG, value: %q}
      securityContext: {runAsNonRoot: true, runAsUser: 65532, allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
`, pod, bench.FakesNamespace, image, envValue, logValue)
		apply := exec.CommandContext(ctx, k.Kubectl, "apply", "-f", "-")
		apply.Stdin = strings.NewReader(manifest)
		Expect(apply.CombinedOutput()).Error().NotTo(HaveOccurred())
		standinPod = pod
		Expect(exec.CommandContext(ctx, k.Kubectl, "-n", bench.FakesNamespace, "wait", "--for=condition=Ready", "pod/"+pod,
			"--timeout="+racescale.D(2*time.Minute).String()).CombinedOutput()).Error().NotTo(HaveOccurred())
		return podSandbox{kubectl: k.Kubectl, namespace: bench.FakesNamespace, pod: pod}
	}
	AfterAll(func(ctx context.Context) {
		if standinPod != "" {
			_ = exec.CommandContext(ctx, k.Kubectl, "-n", bench.FakesNamespace, "delete", "pod", standinPod, "--wait=false").Run()
		}
	})

	It("resolves the names of the bench in the cluster: the public names to the fake public host, the private name to the registry", func(ctx SpecContext) {
		sb := standin(ctx)
		out, err := exec.CommandContext(ctx, k.Kubectl, "-n", bench.FakesNamespace, "get", "service", "fakeregistry",
			"-o", "jsonpath={.spec.clusterIP}").Output()
		Expect(err).NotTo(HaveOccurred())
		registryIP := strings.TrimSpace(string(out))
		Expect(registryIP).NotTo(BeEmpty(), "the cluster IP of the Service fakeregistry")
		for name, want := range map[string]string{
			bench.PublicHost:    bench.PublicIP,
			bench.DownloadsHost: bench.PublicIP,
			bench.PrivateHost:   registryIP,
		} {
			stdout, code, err := sb.Exec(ctx, "", "getent", "hosts", name)
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(0), "%s does not resolve in the cluster", name)
			Expect(strings.Fields(stdout)).To(HaveExactElements(want, name), "the address of %s", name)
		}
		// The negative control: a name of the same zone that the hosts block does not have.
		// getent exits 2 when the name is not found; 1 would be an error of kubectl.
		stdout, code, err := sb.Exec(ctx, "", "getent", "hosts", "absent.koinon-e2e.example")
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(2), "a name that the bench did not add resolves: %s", stdout)
		Expect(stdout).To(BeEmpty())
	})

	It("finds a planted value in a file, in a process environment, in a snapshot and in a log, and nothing that was not planted", func(ctx SpecContext) {
		sb := standin(ctx)
		start, pod := standinStart, standinPod
		// The file gets its value through standard input, so the value is in no argument.
		_, code, err := sb.Exec(ctx, fileValue+"\n", "sh", "-c", "mkdir -p /tmp/bench && cat >/tmp/bench/planted")
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(0))
		roots := []string{"/tmp", "/etc", "/home", "/var/tmp"}

		got, err := bench.SearchSandbox(ctx, sb, bench.Forms(fileValue), roots...)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Files).To(Equal([]string{"/tmp/bench/planted"}))
		Expect(got.Env).To(BeEmpty())

		got, err = bench.SearchSandbox(ctx, sb, bench.Forms(envValue), roots...)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Env).To(ContainElement("1"), "the environment of the stand-in's first process")
		Expect(got.Files).To(BeEmpty())

		snap, err := exec.CommandContext(ctx, k.Kubectl, "-n", bench.FakesNamespace, "exec", pod, "--", "tar", "czf", "-", "-C", "/", "tmp/bench").Output()
		Expect(err).NotTo(HaveOccurred())
		got, err = bench.SearchSnapshot(strings.NewReader(string(snap)), bench.Forms(fileValue))
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Files).To(Equal([]string{"tmp/bench/planted"}))

		got, err = k.SearchLogs(ctx, start, bench.Forms(logValue), bench.FakesNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Logs).To(Equal([]string{bench.FakesNamespace + "/" + pod + "/standin"}))

		// The negative control of each search.
		got, err = bench.SearchSandbox(ctx, sb, bench.Forms(absent), roots...)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Empty()).To(BeTrue(), "found %s", got)
		got, err = bench.SearchSnapshot(strings.NewReader(string(snap)), bench.Forms(absent))
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Empty()).To(BeTrue(), "found %s", got)
		got, err = k.SearchLogs(ctx, start, bench.Forms(absent), bench.FakesNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Empty()).To(BeTrue(), "found %s", got)
	})

	It("stops one copy so that it does not answer, and lets it go on", func(ctx SpecContext) {
		c := one(ctx, "fakepublic")
		addr := forward(ctx, c)
		Expect(get(ctx, addr, bench.PublicHost, "/page", "").code).To(Equal(http.StatusOK), "the control: the copy answers")
		resume, err := k.Stop(ctx, c)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx context.Context) { _ = resume(ctx) })
		r, err := send(ctx, addr, bench.PublicHost, http.MethodGet, "/page", "", 3*time.Second)
		Expect(err).To(HaveOccurred(), "a stopped copy answered %d", r.code)
		Expect(resume(ctx)).To(Succeed())
		Eventually(func() error {
			_, err := send(ctx, addr, bench.PublicHost, http.MethodGet, "/page", "", 5*time.Second)
			return err
		}).WithContext(ctx).WithTimeout(racescale.D(30 * time.Second)).Should(Succeed())
	})

	It("delays one copy, so that it answers late", func(ctx SpecContext) {
		c := one(ctx, "fakepublic")
		addr := forward(ctx, c)
		const delay = 4 * time.Second
		done, err := k.Delay(ctx, c, delay)
		Expect(err).NotTo(HaveOccurred())
		r, err := send(ctx, addr, bench.PublicHost, http.MethodGet, "/page", "", 30*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.code).To(Equal(http.StatusOK))
		Expect(r.duration).To(BeNumerically(">=", delay-time.Second), "the answer came after the copy went on")
		Expect(<-done).To(Succeed())
		r = get(ctx, addr, bench.PublicHost, "/page", "")
		Expect(r.duration).To(BeNumerically("<", delay-time.Second), "the control: without the delay the answer is fast")
	})

	It("kills one copy, and its container starts again", func(ctx SpecContext) {
		c := one(ctx, "fakepublic")
		Expect(k.Kill(ctx, c)).To(Succeed())
		n, err := k.WaitRestarted(ctx, c, "fakepublic", racescale.D(2*time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(n.Pod).To(Equal(c.Pod))
		Expect(n.RestartCount).To(Equal(c.RestartCount + 1))
		Expect(n.ContainerID).NotTo(Equal(c.ContainerID))
		Expect(get(ctx, forward(ctx, n), bench.PublicHost, "/page", "").code).To(Equal(http.StatusOK))
	})

	It("rolls the copies of a Deployment", func(ctx SpecContext) {
		before, err := k.Copies(ctx, bench.FakesNamespace, "fakepublic")
		Expect(err).NotTo(HaveOccurred())
		Expect(k.Roll(ctx, bench.FakesNamespace, "fakepublic", racescale.D(2*time.Minute))).To(Succeed())
		var after []bench.Copy
		Eventually(func(g Gomega) {
			after, err = k.Copies(ctx, bench.FakesNamespace, "fakepublic")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(after).To(HaveLen(len(before)))
			for _, a := range after {
				for _, b := range before {
					g.Expect(a.Pod).NotTo(Equal(b.Pod), "each copy is new")
				}
			}
		}).WithContext(ctx).WithTimeout(racescale.D(time.Minute)).Should(Succeed())
		Expect(get(ctx, forward(ctx, after[0]), bench.PublicHost, "/page", "").code).To(Equal(http.StatusOK))
	})
})

// podSandbox runs a command in a pod with kubectl exec: the stand-in for a sandbox in the bench's own spec.
type podSandbox struct{ kubectl, namespace, pod string }

func (p podSandbox) Exec(ctx context.Context, stdin string, command ...string) (string, int, error) {
	cmd := exec.CommandContext(ctx, p.kubectl, append([]string{"-n", p.namespace, "exec", "-i", p.pod, "--"}, command...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode(), nil
	}
	return string(out), 0, err
}
