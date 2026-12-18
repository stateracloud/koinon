// SPDX-License-Identifier: Apache-2.0

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/test/e2e/bench"
)

// The specs of ADR 0139 (package access at normal addresses), decisions 2, 3, 8, 9, 10 and 12, on the proof bench
// (decision 14, issue #2003). Each expected result comes from the text of the ADR, not from the code that builds
// it. Each spec names its decision and has a negative control: a step whose result shows that the probe can see
// the effect, so the spec fails when the rule is taken out. Each spec is skipped until the slice that turns it on
// (decision 13) is built; the Skip names the slice. The slice that builds a rule removes the Skip of its specs.
//
// What a spec needs from the install that the e2e suite does not have yet:
//   - startEgressAgent: an agent of one of the bench's two orgs, with exact host names and maybe a registry
//     connection, and a way to run a command that the spec chooses in its sandbox, with the agent's run (org, agent
//     and run ID, for the log of decision 12). Today a command reaches an agent's sandbox only through a scripted
//     turn of the fake model (environment_story_test.go), and the driver's exec is not open to the e2e suite
//     (substrate_test.go). Slice 2 needs it first; the session of #2002 or of slice 2 adds it.
//   - answerDeployment: the Deployment of the part that answers Agent Substrate (decision 5).
//
// The probes run curl in the sandbox. Slice 2 alone puts no CA in the sandbox (that is slice 3, decision 4); a
// probe gives curl the file of SSL_CERT_FILE when the sandbox has one.
//
// What a refusal is: the request never reaches the host. The fake host counts its connections by SNI name and its
// requests by Host (bench.Counts), so a refused request leaves both counts of its name unchanged. The status the
// client gets is not part of the rule (the test of 2026-12-16 saw 403, the ADR names no code); a spec only checks
// that it is not the host's answer.
var _ = Describe("ADR 0139 package access at normal addresses", Label("egress-0139"), func() {
	var k bench.Kube
	BeforeEach(func() {
		k = bench.Kube{Kubectl: os.Getenv("KOINON_E2E_KUBECTL"), Docker: os.Getenv("KOINON_E2E_DOCKER")}
	})

	counts := func(ctx context.Context, f bench.Fake) bench.Counts {
		GinkgoHelper()
		c, err := f.Counts(ctx)
		Expect(err).NotTo(HaveOccurred())
		return c
	}
	// expectReached says that one request of the probe reached host at the fake.
	expectReached := func(p curlResult, d bench.Counts, host string) {
		GinkgoHelper()
		Expect(d.Requests[host]).To(Equal(1), "the request reached %s (curl: %s)", host, p)
	}
	// expectRefused says that the probe's request did not reach host: no connection and no request of that name.
	expectRefused := func(p curlResult, d bench.Counts, host string) {
		GinkgoHelper()
		Expect(d.Connections[host]).To(BeZero(), "a refused request opened a connection to %s (curl: %s)", host, p)
		Expect(d.Requests[host]).To(BeZero(), "a refused request reached %s (curl: %s)", host, p)
		Expect(p.code).NotTo(BeElementOf(http.StatusOK, http.StatusNotFound, http.StatusMethodNotAllowed),
			"the client got an answer of the host")
	}
	publicURL := "https://" + bench.PublicHost

	Describe("decision 2: one place decides, and no answer, a late answer or an error is a refusal", func() {
		// The control of each spec: with every copy of the answering part up, the same request reaches the host.
		// Then the spec takes the answers away and the request must not reach the host. Without the rule (a mode
		// that permits or only logs when the answer is missing), the count of the host goes up and the spec fails.
		var (
			a      egressAgent
			public bench.Fake
		)
		BeforeEach(func(ctx SpecContext) {
			Skip("slice 2 is not built (ADR 0139 decision 13): the TLS rule that asks koinon-gateway about each request")
			public = bench.PublicFake(k)
			a = startEgressAgent(ctx, egressAgentSpec{org: orgA, hosts: []string{bench.PublicHost}})
		})
		control := func(ctx context.Context) {
			GinkgoHelper()
			before := counts(ctx, public)
			p := curlIn(ctx, a.sb, publicURL+"/page")
			expectReached(p, counts(ctx, public).Sub(before), bench.PublicHost)
			Expect(p.code).To(Equal(http.StatusOK))
		}

		It("D2.1 refuses a request when no copy of the answering part answers", func(ctx SpecContext) {
			control(ctx)
			resume, err := k.StopAll(ctx, koinonNamespace, answerDeployment)
			if resume != nil {
				DeferCleanup(func(ctx context.Context) { Expect(resume(ctx)).To(Succeed()) })
			}
			Expect(err).NotTo(HaveOccurred())
			before := counts(ctx, public)
			p := curlIn(ctx, a.sb, publicURL+"/page")
			expectRefused(p, counts(ctx, public).Sub(before), bench.PublicHost)
		})

		It("D2.2 refuses a request when the answer comes late", func(ctx SpecContext) {
			control(ctx)
			copies, err := k.Copies(ctx, koinonNamespace, answerDeployment)
			Expect(err).NotTo(HaveOccurred())
			Expect(copies).NotTo(BeEmpty())
			// Longer than the limit of Agent Substrate (2 s, ADR 0139 "Upstream verification"), so each answer is late.
			const delay = 6 * time.Second
			var resumed []<-chan error
			for _, c := range copies {
				done, err := k.Delay(ctx, c, delay)
				Expect(err).NotTo(HaveOccurred())
				resumed = append(resumed, done)
			}
			before := counts(ctx, public)
			p := curlIn(ctx, a.sb, publicURL+"/page")
			for _, done := range resumed {
				Expect(<-done).To(Succeed())
			}
			expectRefused(p, counts(ctx, public).Sub(before), bench.PublicHost)
		})

		// An error here is a call that fails: the answering part has no copy, so a connection to it is refused. A
		// killed copy is not used, because the kubelet starts it again at once and the request may find it up. An
		// answer that is itself an error needs a fault switch in the answering part; the slice that has one adds it.
		It("D2.3 refuses a request when the call to the answering part fails", func(ctx SpecContext) {
			control(ctx)
			restore, err := k.Scale(ctx, koinonNamespace, answerDeployment, 0, racescale.D(2*time.Minute))
			DeferCleanup(func(ctx context.Context) { Expect(restore(ctx)).To(Succeed()) })
			Expect(err).NotTo(HaveOccurred())
			before := counts(ctx, public)
			p := curlIn(ctx, a.sb, publicURL+"/page")
			expectRefused(p, counts(ctx, public).Sub(before), bench.PublicHost)
			Expect(restore(ctx)).To(Succeed())
			control(ctx)
		})
	})

	Describe("decision 3: L4 and DNS", func() {
		var (
			a      egressAgent
			public bench.Fake
		)
		BeforeEach(func(ctx SpecContext) {
			Skip("slice 2 is not built (ADR 0139 decision 13): the names of the agent in the actor policy, and the NetworkPolicy of atenet-egress")
			public = bench.PublicFake(k)
			a = startEgressAgent(ctx, egressAgentSpec{org: orgA, hosts: []string{bench.PublicHost, bench.PrivateHost}})
		})

		It("D3.1 resolves only the names that the agent has", func(ctx SpecContext) {
			// The control: a name the agent has resolves. Both names resolve in the cluster DNS (run.sh), so only the
			// execution layer's DNS keeps the second from the sandbox.
			Expect(resolvesIn(ctx, a.sb, bench.PublicHost)).To(BeTrue(), "the control: a name of the agent resolves")
			Expect(resolvesIn(ctx, a.sb, bench.DownloadsHost)).To(BeFalse(), "a name that the agent does not have resolves")
		})

		It("D3.2 permits HTTPS to a name of the agent on port 443 only", func(ctx SpecContext) {
			before := counts(ctx, public)
			p := curlIn(ctx, a.sb, publicURL+"/page")
			expectReached(p, counts(ctx, public).Sub(before), bench.PublicHost)
			// The same server, the same name, port 8443 (fakes.yaml): no registry connection names this port.
			before = counts(ctx, public)
			p = curlIn(ctx, a.sb, publicURL+":8443/page")
			expectRefused(p, counts(ctx, public).Sub(before), bench.PublicHost)
		})

		It("D3.3 does not reach a private address through a permitted name", func(ctx SpecContext) {
			// private.koinon-e2e.example resolves to the cluster address of the fake registry (run.sh), and no registry
			// connection names it. The control: the registry answers at that address (the bench's own spec reaches it),
			// and a public name of the same agent is reached. Without the NetworkPolicy the registry counts a
			// connection of this name.
			registry := bench.RegistryFake(k)
			beforePublic := counts(ctx, public)
			p := curlIn(ctx, a.sb, publicURL+"/page")
			expectReached(p, counts(ctx, public).Sub(beforePublic), bench.PublicHost)
			before := counts(ctx, registry)
			p = curlIn(ctx, a.sb, "https://"+bench.PrivateHost+"/headers")
			d := counts(ctx, registry).Sub(before)
			Expect(d.Connections[bench.PrivateHost]).To(BeZero(), "atenet-egress connected to a private address (curl: %s)", p)
			Expect(d.Requests[bench.PrivateHost]).To(BeZero())
		})
	})

	Describe("decision 8: a request without a login reads only", func() {
		var (
			a      egressAgent
			public bench.Fake
		)
		BeforeEach(func(ctx SpecContext) {
			Skip("slice 2 is not built (ADR 0139 decision 13): the method rule of the TLS rule")
			public = bench.PublicFake(k)
			a = startEgressAgent(ctx, egressAgentSpec{org: orgA, hosts: []string{bench.PublicHost}})
		})
		// Each permitted form is the control of the refused ones: it reaches the same host by the same path, so a
		// refused form that reached it would be counted the same way.
		DescribeTable("permits a read: it reaches the host",
			func(ctx SpecContext, args ...string) {
				before := counts(ctx, public)
				p := curlIn(ctx, a.sb, args...)
				expectReached(p, counts(ctx, public).Sub(before), bench.PublicHost)
			},
			Entry("D8.1 GET", publicURL+"/page"),
			Entry("D8.2 HEAD", "--head", publicURL+"/page"),
			Entry("D8.3 the read step of git over HTTPS: POST to a path that ends in /git-upload-pack",
				"-X", "POST", "-H", "Content-Type: application/x-git-upload-pack-request", "--data-binary", "0000",
				publicURL+"/koinon-demo/hello.git/git-upload-pack"),
		)
		DescribeTable("refuses a write, a body and an upgrade: it opens no connection to the host",
			func(ctx SpecContext, args ...string) {
				before := counts(ctx, public)
				p := curlIn(ctx, a.sb, args...)
				expectRefused(p, counts(ctx, public).Sub(before), bench.PublicHost)
			},
			Entry("D8.4 POST with a body", "-X", "POST", "--data-binary", "x=1", publicURL+"/page"),
			Entry("D8.5 PUT", "-X", "PUT", "--data-binary", "x=1", publicURL+"/page"),
			Entry("D8.6 PATCH", "-X", "PATCH", "--data-binary", "x=1", publicURL+"/page"),
			Entry("D8.7 DELETE", "-X", "DELETE", publicURL+"/page"),
			Entry("D8.8 GET with a body", "-X", "GET", "--data-binary", "x=1", publicURL+"/page"),
			// HTTP/1.1: over HTTP/2 curl drops the Connection and Upgrade headers, and the request is a plain GET.
			Entry("D8.9 a protocol upgrade", "--http1.1", "-H", "Connection: Upgrade", "-H", "Upgrade: websocket",
				"-H", "Sec-WebSocket-Version: 13", "-H", "Sec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==", publicURL+"/page"),
			Entry("D8.10 the write step of git: POST to a path that ends in /git-receive-pack", "-X", "POST",
				"-H", "Content-Type: application/x-git-receive-pack-request", "--data-binary", "0000",
				publicURL+"/koinon-demo/hello.git/git-receive-pack"),
			Entry("D8.11 POST to a path that only has git-upload-pack in it", "-X", "POST", "--data-binary", "0000",
				publicURL+"/git-upload-pack/x"),
		)
	})

	Describe("decision 9: a private registry is a registry connection of the org", func() {
		var registry, public bench.Fake
		connA := &registryConnection{
			host: bench.RegistryHost, port: 443, paths: []string{"/simple/", "/download/", "/headers"},
			login: bench.RegistryLoginA, downloadHosts: []string{bench.DownloadsHost},
		}
		connB := &registryConnection{host: bench.RegistryHost, port: 443, paths: []string{"/simple/"}, login: bench.RegistryLoginB}
		registryURL := "https://" + bench.RegistryHost
		BeforeEach(func() {
			Skip("slice 5 is not built (ADR 0139 decision 13): the registry connection and its placeholders")
			registry, public = bench.RegistryFake(k), bench.PublicFake(k)
		})
		// lastLogin is the login name of the newest request for path at the registry.
		lastLogin := func(ctx context.Context, path string) (string, bool) {
			GinkgoHelper()
			reqs, err := registry.Requests(ctx)
			Expect(err).NotTo(HaveOccurred())
			for i := len(reqs) - 1; i >= 0; i-- {
				if reqs[i].Host == bench.RegistryHost && reqs[i].Path == path {
					return reqs[i].Login, true
				}
			}
			return "", false
		}
		const page = "/simple/koinon-e2e-hello/"

		It("D9.1 adds the login outside the sandbox: the registry gets the org's login, and the sandbox holds none", func(ctx SpecContext) {
			// The control: the same request from an agent of the same org without the connection does not get in.
			plain := startEgressAgent(ctx, egressAgentSpec{org: orgA, hosts: []string{bench.RegistryHost}})
			before := counts(ctx, registry)
			p := curlIn(ctx, plain.sb, registryURL+page)
			Expect(p.code).NotTo(Equal(http.StatusOK), "the control: no login, no page")
			if counts(ctx, registry).Sub(before).Requests[bench.RegistryHost] > 0 {
				login, _ := lastLogin(ctx, page)
				Expect(login).To(BeEmpty())
			}

			a := startEgressAgent(ctx, egressAgentSpec{org: orgA, registry: connA})
			p = curlIn(ctx, a.sb, registryURL+page)
			Expect(p.code).To(Equal(http.StatusOK), "curl: %s", p)
			login, ok := lastLogin(ctx, page)
			Expect(ok).To(BeTrue())
			Expect(login).To(Equal(bench.RegistryLoginA))

			// No form of the login is in the sandbox or in a log of the install. The control of the search is the bench's
			// own spec (bench_kind_test.go), which finds a planted value in each place.
			found, err := bench.SearchSandbox(ctx, a.sb, registryNeedles())
			Expect(err).NotTo(HaveOccurred())
			Expect(found.Empty()).To(BeTrue(), "the login is in the sandbox: %s", found)
			found, err = k.SearchLogs(ctx, a.started, registryNeedles(), koinonNamespace, "ate-system", "ate-workers")
			Expect(err).NotTo(HaveOccurred())
			Expect(found.Empty()).To(BeTrue(), "the login is in a log: %s", found)
		})

		It("D9.2 adds the login only after the path rule passed", func(ctx SpecContext) {
			a := startEgressAgent(ctx, egressAgentSpec{org: orgA, registry: connA})
			// The control: a path of the connection gets the login.
			p := curlIn(ctx, a.sb, registryURL+page)
			Expect(p.code).To(Equal(http.StatusOK), "curl: %s", p)
			// A path that the connection does not name: the registry never sees it with a login.
			_ = curlIn(ctx, a.sb, registryURL+"/npm/koinon-e2e-hello")
			reqs, err := registry.Requests(ctx)
			Expect(err).NotTo(HaveOccurred())
			for _, r := range reqs {
				if r.Path == "/npm/koinon-e2e-hello" {
					Expect(r.Login).To(BeEmpty(), "a path outside the connection got the login")
				}
			}
		})

		It("D9.3 never sends the login after a redirect to another host, and reaches the download host with no login", func(ctx SpecContext) {
			a := startEgressAgent(ctx, egressAgentSpec{org: orgA, registry: connA})
			const wheel = "/files/koinon_e2e_hello-1.0-py3-none-any.whl"
			before := counts(ctx, public)
			p := curlIn(ctx, a.sb, "--location", registryURL+"/download"+wheel)
			Expect(p.code).To(Equal(http.StatusOK), "the download host is reached with no login (curl: %s)", p)
			// The control: the registry got the request with the login, so a login that followed the redirect would be seen.
			login, ok := lastLogin(ctx, "/download"+wheel)
			Expect(ok).To(BeTrue())
			Expect(login).To(Equal(bench.RegistryLoginA))
			Expect(counts(ctx, public).Sub(before).Requests[bench.DownloadsHost]).To(Equal(1))
			reqs, err := public.Requests(ctx)
			Expect(err).NotTo(HaveOccurred())
			var last bench.Request
			for _, r := range reqs {
				if r.Host == bench.DownloadsHost && r.Path == wheel {
					last = r
				}
			}
			Expect(last.Path).To(Equal(wheel))
			Expect(last.Authorization).To(BeFalse(), "the login followed the redirect to %s", bench.DownloadsHost)
		})

		It("D9.4 sets GOPRIVATE for the Go hosts of the connection", func(ctx SpecContext) {
			// The control: an agent without the connection has no such entry.
			plain := startEgressAgent(ctx, egressAgentSpec{org: orgA, hosts: []string{bench.PublicHost}})
			Expect(strings.Split(envIn(ctx, plain.sb, "GOPRIVATE"), ",")).NotTo(ContainElement(bench.RegistryHost))
			a := startEgressAgent(ctx, egressAgentSpec{org: orgA, registry: connA})
			Expect(strings.Split(envIn(ctx, a.sb, "GOPRIVATE"), ",")).To(ContainElement(bench.RegistryHost))
		})

		It("D9.5 never gives one org the login of another", func(ctx SpecContext) {
			a := startEgressAgent(ctx, egressAgentSpec{org: orgA, registry: connA})
			b := startEgressAgent(ctx, egressAgentSpec{org: orgB, registry: connB})
			for range 3 {
				for _, x := range []struct {
					agent egressAgent
					want  string
				}{{a, bench.RegistryLoginA}, {b, bench.RegistryLoginB}} {
					p := curlIn(ctx, x.agent.sb, registryURL+page)
					Expect(p.code).To(Equal(http.StatusOK), "curl: %s", p)
					login, ok := lastLogin(ctx, page)
					Expect(ok).To(BeTrue())
					Expect(login).To(Equal(x.want), "the request of org %s", x.agent.org)
				}
			}
		})
	})

	Describe("decision 10: the sandbox's own Authorization header", func() {
		const own = "Bearer koinon_test_not-a-real-sandbox-token"
		BeforeEach(func() {
			Skip("slice 5 is not built (ADR 0139 decision 13): the registry connection replaces the header on its host")
		})

		It("D10.1 passes on a host with no registry connection", func(ctx SpecContext) {
			a := startEgressAgent(ctx, egressAgentSpec{org: orgA, hosts: []string{bench.PublicHost}})
			p := curlIn(ctx, a.sb, "-H", "Authorization: "+own, publicURL+"/headers")
			Expect(p.code).To(Equal(http.StatusOK), "curl: %s", p)
			Expect(echoedAuthorization(p)).To(Equal([]string{own}), "the host got the sandbox's own header")
		})

		It("D10.2 is replaced on the host and paths of a registry connection", func(ctx SpecContext) {
			registry := bench.RegistryFake(k)
			a := startEgressAgent(ctx, egressAgentSpec{org: orgA, registry: &registryConnection{
				host: bench.RegistryHost, port: 443, paths: []string{"/headers"}, login: bench.RegistryLoginA,
			}})
			p := curlIn(ctx, a.sb, "-H", "Authorization: "+own, "https://"+bench.RegistryHost+"/headers")
			Expect(p.code).To(Equal(http.StatusOK), "curl: %s", p)
			// The control is D10.1: the same header passes where no connection is. Here the registry gets the login of
			// the connection, and the sandbox's header is gone.
			Expect(echoedAuthorization(p)).NotTo(ContainElement(own))
			reqs, err := registry.Requests(ctx)
			Expect(err).NotTo(HaveOccurred())
			var last bench.Request
			for _, r := range reqs { // the kubelet's probe of /headers comes at the pod address, not this name
				if r.Host == bench.RegistryHost && r.Path == "/headers" {
					last = r
				}
			}
			Expect(last.Path).To(Equal("/headers"))
			Expect(last.Login).To(Equal(bench.RegistryLoginA))
		})
	})

	Describe("decision 12: the log of each decision", func() {
		var (
			a      egressAgent
			public bench.Fake
		)
		// Planted parts of a request: a path segment, a query value and a header value. None may be in a log.
		const (
			pathValue   = "koinon_test_not-a-real-path-value"
			queryValue  = "koinon_test_not-a-real-query-value"
			headerValue = "koinon_test_not-a-real-header-value"
		)
		BeforeEach(func(ctx SpecContext) {
			Skip("slice 2 is not built (ADR 0139 decision 13): koinon-gateway logs each decision of the TLS rule")
			public = bench.PublicFake(k)
			a = startEgressAgent(ctx, egressAgentSpec{org: orgA, hosts: []string{bench.PublicHost}})
		})

		It("D12.1 logs each decision with the org, the agent, the run, the host, the method and the reason, before the request leaves", func(ctx SpecContext) {
			since := time.Now().Add(-5 * time.Second)
			p := curlIn(ctx, a.sb, publicURL+"/page")
			Expect(p.code).To(Equal(http.StatusOK))
			_ = curlIn(ctx, a.sb, "-X", "POST", "--data-binary", "x=1", publicURL+"/page")
			reqs, err := public.Requests(ctx)
			Expect(err).NotTo(HaveOccurred())
			var arrived time.Time
			for _, r := range reqs {
				if r.Host == bench.PublicHost && r.Path == "/page" && r.Method == http.MethodGet {
					arrived = r.Time
				}
			}
			Expect(arrived).NotTo(BeZero())
			Eventually(func(g Gomega) {
				lines := decisionLog(ctx, g, k, since)
				get := matchDecision(lines, a, http.MethodGet)
				g.Expect(get).NotTo(BeEmpty(), "a decision line for the GET")
				g.Expect(logTime(get[0])).NotTo(BeZero(), "the time= field of the decision line: %s", get[0])
				g.Expect(logTime(get[0])).To(BeTemporally("<=", arrived), "the decision is logged before the request leaves")
				g.Expect(matchDecision(lines, a, http.MethodPost)).NotTo(BeEmpty(), "a decision line for the refused POST")
			}).WithContext(ctx).WithTimeout(racescale.D(30 * time.Second)).Should(Succeed())
		})

		It("D12.2 logs no path, no query and no header value", func(ctx SpecContext) {
			since := time.Now().Add(-5 * time.Second)
			_ = curlIn(ctx, a.sb, "-H", "X-Koinon-Bench: "+headerValue, publicURL+"/files/"+pathValue+"?q="+queryValue)
			p := curlIn(ctx, a.sb, "-H", "X-Koinon-Bench: "+headerValue, publicURL+"/headers?q="+queryValue)
			// The control: the planted values reached the host, so a log that copied the request would hold them.
			Expect(p.code).To(Equal(http.StatusOK), "curl: %s", p)
			Expect(p.body).To(ContainSubstring(headerValue))
			var needles []string
			for _, v := range []string{pathValue, queryValue, headerValue} {
				needles = append(needles, bench.Forms(v)...)
			}
			// Decision 12 is about the log of koinon-gateway, so the search covers the install's namespace only.
			found, err := k.SearchLogs(ctx, since, needles, koinonNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(found.Empty()).To(BeTrue(), "a planted part of the request is in a log: %s", found)
		})
	})
})

// The two orgs of the bench. Each org has its own login at the fake registry (bench.RegistryLoginA, ...LoginB).
const (
	orgA = "a"
	orgB = "b"
	// koinonNamespace is the namespace of the install on kind (the quickstart's).
	koinonNamespace = "koinon"
	// answerDeployment is the Deployment of the part that answers Agent Substrate (ADR 0139 decision 5, #2002).
	answerDeployment = "koinon-gateway-callout"
)

// registryConnection is a registry connection of an org (ADR 0139 decision 9): one host and port, the paths, the
// name of the login at the fake registry, and the download hosts.
type registryConnection struct {
	host          string
	port          int
	paths         []string
	login         string
	downloadHosts []string
}

// egressAgentSpec is the agent a spec starts: its org, its exact host names and its registry connection.
type egressAgentSpec struct {
	org      string
	hosts    []string
	registry *registryConnection
}

// egressAgent is a started agent and its sandbox.
type egressAgent struct {
	org, orgSlug, agent, run string
	started                  time.Time
	sb                       bench.Sandbox
}

// startEgressAgent starts an agent as spec says and gives its sandbox. See the comment of this file: no slice gives
// it yet, so it fails; every spec that calls it is skipped until then.
var startEgressAgent = func(_ context.Context, spec egressAgentSpec) egressAgent {
	GinkgoHelper()
	Fail(fmt.Sprintf("startEgressAgent(%+v): the e2e suite cannot yet run a command of a spec's choice in an agent's sandbox; "+
		"slice 2 adds it, before it turns on the first spec of egress0139_test.go", spec))
	return egressAgent{}
}

// registryNeedles are the forms of each planted login of the fake registry.
func registryNeedles() []string {
	var out []string
	for _, v := range []string{bench.RegistryPasswordA, bench.RegistryUserA + ":" + bench.RegistryPasswordA, bench.RegistryTokenB} {
		out = append(out, bench.Forms(v)...)
	}
	return out
}

// curlResult is what curl gave in the sandbox: the HTTP status (0 when no answer came), its exit code and the body.
type curlResult struct {
	code, exit int
	body       string
}

func (c curlResult) String() string {
	return fmt.Sprintf("status %d, exit %d, body %q", c.code, c.exit, truncate(c.body, 200))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// curlScript runs curl with the spec's arguments and prints the body, then the status on a line of its own.
const curlScript = `exec curl -sS --max-time 20 ${SSL_CERT_FILE:+--cacert "$SSL_CERT_FILE"} -w '\n%{http_code}' "$@"`

// curlIn runs curl in a sandbox.
func curlIn(ctx context.Context, sb bench.Sandbox, args ...string) curlResult {
	GinkgoHelper()
	out, exit, err := sb.Exec(ctx, "", append([]string{"sh", "-c", curlScript, "bench-curl"}, args...)...)
	Expect(err).NotTo(HaveOccurred())
	body, status := "", out
	if i := strings.LastIndex(out, "\n"); i >= 0 {
		body, status = out[:i], out[i+1:]
	}
	code, _ := strconv.Atoi(strings.TrimSpace(status))
	return curlResult{code: code, exit: exit, body: body}
}

// resolvesIn reports whether a name resolves in the sandbox.
func resolvesIn(ctx context.Context, sb bench.Sandbox, name string) bool {
	GinkgoHelper()
	_, code, err := sb.Exec(ctx, "", "getent", "hosts", name)
	Expect(err).NotTo(HaveOccurred())
	return code == 0
}

// envIn is the value of a variable in the sandbox's environment.
func envIn(ctx context.Context, sb bench.Sandbox, name string) string {
	GinkgoHelper()
	out, _, err := sb.Exec(ctx, "", "printenv", name)
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// echoedAuthorization is the Authorization header that GET /headers of a fake says it got.
func echoedAuthorization(p curlResult) []string {
	GinkgoHelper()
	var h map[string][]string
	Expect(json.Unmarshal([]byte(p.body), &h)).To(Succeed(), p.body)
	return h["Authorization"]
}

// decisionLog is every log line of the answering part since a time.
func decisionLog(ctx context.Context, g Gomega, k bench.Kube, since time.Time) []string {
	copies, err := k.Copies(ctx, koinonNamespace, answerDeployment)
	g.Expect(err).NotTo(HaveOccurred())
	var lines []string
	for _, c := range copies {
		out, err := exec.CommandContext(ctx, k.Kubectl, "-n", koinonNamespace, "logs", c.Pod, "-c", c.Container,
			"--since-time="+since.UTC().Format(time.RFC3339)).Output()
		g.Expect(err).NotTo(HaveOccurred())
		lines = append(lines, strings.Split(string(out), "\n")...)
	}
	return lines
}

// matchDecision gives the lines that log a decision for the agent's run with method: each names the org, the
// agent, the run, the host, the method and a reason (ADR 0139 decision 12).
func matchDecision(lines []string, a egressAgent, method string) []string {
	var out []string
	for _, l := range lines {
		if (strings.Contains(l, "org="+a.orgSlug+" ") || strings.Contains(l, "org="+a.org+" ")) &&
			strings.Contains(l, "agent="+a.agent) && strings.Contains(l, "run="+a.run) &&
			strings.Contains(l, "host="+bench.PublicHost) && strings.Contains(l, "method="+method) && strings.Contains(l, "reason=") {
			out = append(out, l)
		}
	}
	return out
}

// logTime is the time= field of a log line.
func logTime(line string) time.Time {
	for _, f := range strings.Fields(line) {
		if v, ok := strings.CutPrefix(f, "time="); ok {
			t, err := time.Parse(time.RFC3339Nano, strings.Trim(v, `"`))
			if err == nil {
				return t
			}
		}
	}
	return time.Time{}
}
