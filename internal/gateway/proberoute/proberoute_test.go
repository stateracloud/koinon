// SPDX-License-Identifier: Apache-2.0

package proberoute_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/proberoute"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

// The egress probe route of koinon-gateway (issue #1787): the platform probe key, the size limit, the host
// rule and the answer. The probe itself is a fake; egress.Gateway.Probe has its own specs.
var _ = Describe("the egress probe route (issue #1787)", func() {
	const (
		key      = "koinon_test_not-a-real-probe-key-0000000000"
		otherKey = "koinon_test_not-a-real-probe-key-1111111111"
	)
	var (
		srv      *httptest.Server
		mu       sync.Mutex
		probed   []egress.ProbeTarget
		answer   egress.ProbeResult
		keyFile  string
		hashFile string
		logs     *bytes.Buffer
	)

	BeforeEach(func() {
		dir := GinkgoT().TempDir()
		keyFile = filepath.Join(dir, "token")
		hashFile = filepath.Join(dir, "token.sha256")
		Expect(os.WriteFile(keyFile, []byte(key+"\n"), 0o600)).To(Succeed())
		Expect(os.WriteFile(hashFile, []byte(gateway.HashKey(key)+"\n"), 0o600)).To(Succeed())
		probed = nil
		answer = egress.ProbeResult{Reason: egress.ReasonReached, Status: http.StatusFound}
		logs = &bytes.Buffer{}
		h, err := proberoute.NewHandler(proberoute.HandlerConfig{
			Probe: func(_ context.Context, t egress.ProbeTarget) egress.ProbeResult {
				mu.Lock()
				defer mu.Unlock()
				probed = append(probed, t)
				return answer
			},
			KeyHash: func() (string, error) { return proberoute.ReadKeyHash(hashFile) },
			Log:     slog.New(slog.NewJSONHandler(logs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		mux := http.NewServeMux()
		mux.Handle(proberoute.Path, h)
		srv = httptest.NewServer(mux)
		DeferCleanup(srv.Close)
	})

	post := func(ctx context.Context, auth []string, body string) (*http.Response, string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+proberoute.Path, strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		for _, a := range auth {
			req.Header.Add("Authorization", a)
		}
		resp, err := srv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp, string(b)
	}
	probes := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(probed)
	}

	It("probes the host for a caller with the key and answers with the fixed reason and status only", func(ctx SpecContext) {
		resp, body := post(ctx, []string{"Bearer " + key}, `{"host":"git.corp.example.test","port":3000,"caBundle":"PEM"}`)
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		var out map[string]any
		Expect(json.Unmarshal([]byte(body), &out)).To(Succeed())
		Expect(out).To(Equal(map[string]any{"reason": "reached", "status": float64(http.StatusFound)}))
		Expect(probed).To(Equal([]egress.ProbeTarget{{Host: "git.corp.example.test", Port: 3000, CABundle: "PEM"}}))
	})

	DescribeTable("refuses a caller without the probe key with 401, and probes nothing",
		func(ctx SpecContext, auth []string) {
			resp, body := post(ctx, auth, `{"host":"git.corp.example.test"}`)
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
			Expect(body).To(ContainSubstring(`"reason":"unauthorized"`))
			Expect(probes()).To(BeZero())
		},
		Entry("no key", nil),
		Entry("another key", []string{"Bearer " + otherKey}),
		Entry("the hash as the key", []string{"Bearer " + gateway.HashKey(key)}),
		// Each internal route of the gateway has its own key (issue #1798): the sign-in key opens the sign-in
		// listener only.
		Entry("the sign-in key", []string{"Bearer koinon_test_not-a-real-signin-key-00000000"}),
		Entry("the key without the Bearer scheme", []string{key}),
		Entry("the key twice", []string{"Bearer " + key, "Bearer " + key}),
		// atenet-egress also reaches the main listener (the agents' MCP calls on Substrate). It sends an actor JWT,
		// never the probe key.
		Entry("an actor JWT, as atenet-egress sends it", []string{"Bearer koinon-test.not-a-real.actor-jwt"}),
	)

	It("refuses every caller when the hash file is gone, and logs why without the key", func(ctx SpecContext) {
		Expect(os.Remove(hashFile)).To(Succeed())
		resp, _ := post(ctx, nil, `{"host":"git.corp.example.test"}`)
		Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
		Expect(logs.String()).To(BeEmpty(), "a request without a key reads no hash file")
		resp, _ = post(ctx, []string{"Bearer " + key}, `{"host":"git.corp.example.test"}`)
		Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
		Expect(probes()).To(BeZero())
		Expect(logs.String()).To(ContainSubstring("every probe is refused"))
		Expect(logs.String()).NotTo(ContainSubstring(key))
	})

	It("refuses a body larger than the limit with 413, and probes nothing", func(ctx SpecContext) {
		big := `{"host":"git.corp.example.test","caBundle":"` + strings.Repeat("A", proberoute.MaxBodyBytes) + `"}`
		resp, _ := post(ctx, []string{"Bearer " + key}, big)
		Expect(resp.StatusCode).To(Equal(http.StatusRequestEntityTooLarge))
		Expect(probes()).To(BeZero())
	})

	DescribeTable("refuses a host that is not one exact name with 400, and probes nothing",
		func(ctx SpecContext, body string) {
			resp, out := post(ctx, []string{"Bearer " + key}, body)
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(out).To(ContainSubstring(`"reason":"bad_request"`))
			Expect(probes()).To(BeZero())
		},
		Entry("a pattern", `{"host":"*.example.test"}`),
		Entry("a path", `{"host":"git.example.test/acme/app"}`),
		Entry("a port in the host", `{"host":"git.example.test:443"}`),
		Entry("an IP literal", `{"host":"10.0.0.5"}`),
		Entry("no host", `{}`),
		Entry("a port out of range", `{"host":"git.example.test","port":70000}`),
		Entry("a field the route does not know", `{"host":"git.example.test","token":"x"}`),
		Entry("no JSON", `host=git.example.test`),
	)

	DescribeTable("answers 503 with the reason when the gateway refuses the probe",
		func(ctx SpecContext, reason route.Reason) {
			answer = egress.ProbeResult{Reason: reason}
			resp, body := post(ctx, []string{"Bearer " + key}, `{"host":"git.corp.example.test"}`)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(body).To(ContainSubstring(`"reason":"` + string(reason) + `"`))
		},
		Entry("held", egress.ReasonHeld),
		Entry("draining", egress.ReasonDraining),
	)

	It("takes POST only, and checks the key first, so a caller without the key learns nothing", func(ctx SpecContext) {
		get := func(auth string) int {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+proberoute.Path, nil)
			Expect(err).NotTo(HaveOccurred())
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			resp, err := srv.Client().Do(req)
			Expect(err).NotTo(HaveOccurred())
			_ = resp.Body.Close()
			return resp.StatusCode
		}
		Expect(get("")).To(Equal(http.StatusUnauthorized))
		Expect(get("Bearer koinon-test-not-the-probe-key-0000000000")).To(Equal(http.StatusUnauthorized))
		Expect(get("Bearer " + key)).To(Equal(http.StatusMethodNotAllowed))
		Expect(probes()).To(BeZero())
	})

	Describe("the client of koinon-api", func() {
		It("sends the key from its file and returns the answer", func(ctx SpecContext) {
			answer = egress.ProbeResult{Reason: egress.ReasonUpstreamConnectTimeout, Internal: true}
			c, err := proberoute.NewClient(proberoute.ClientConfig{URL: srv.URL + proberoute.Path, KeyFile: keyFile})
			Expect(err).NotTo(HaveOccurred())
			res, err := c.Probe(ctx, proberoute.Request{Host: "git.corp.example.test", Port: 3000})
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(proberoute.Response{Reason: string(egress.ReasonUpstreamConnectTimeout), Internal: true}))
		})

		It("reads the key on each request, so a new key needs no restart", func(ctx SpecContext) {
			c, err := proberoute.NewClient(proberoute.ClientConfig{URL: srv.URL + proberoute.Path, KeyFile: keyFile})
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(keyFile, []byte(otherKey), 0o600)).To(Succeed())
			_, err = c.Probe(ctx, proberoute.Request{Host: "git.corp.example.test"})
			var ue *proberoute.UnavailableError
			Expect(errors.As(err, &ue)).To(BeTrue())
			Expect(ue.Status).To(Equal(http.StatusUnauthorized))
			Expect(err.Error()).NotTo(ContainSubstring(otherKey))
			Expect(os.WriteFile(hashFile, []byte(gateway.HashKey(otherKey)), 0o600)).To(Succeed())
			_, err = c.Probe(ctx, proberoute.Request{Host: "git.corp.example.test"})
			Expect(err).NotTo(HaveOccurred())
		})

		It("says that the gateway did not run the probe when it is held, draining or not there", func(ctx SpecContext) {
			answer = egress.ProbeResult{Reason: egress.ReasonDraining}
			c, err := proberoute.NewClient(proberoute.ClientConfig{URL: srv.URL + proberoute.Path, KeyFile: keyFile})
			Expect(err).NotTo(HaveOccurred())
			_, err = c.Probe(ctx, proberoute.Request{Host: "git.corp.example.test"})
			var ue *proberoute.UnavailableError
			Expect(errors.As(err, &ue)).To(BeTrue())
			Expect(ue.Status).To(Equal(http.StatusServiceUnavailable))
			Expect(ue.Why).To(ContainSubstring("draining"))

			l, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			closed := "http://" + l.Addr().String() + proberoute.Path
			Expect(l.Close()).To(Succeed())
			c, err = proberoute.NewClient(proberoute.ClientConfig{URL: closed, KeyFile: keyFile})
			Expect(err).NotTo(HaveOccurred())
			_, err = c.Probe(ctx, proberoute.Request{Host: "git.corp.example.test"})
			Expect(errors.As(err, &ue)).To(BeTrue())
			Expect(ue.Status).To(BeZero())
			Expect(err.Error()).NotTo(ContainSubstring(key))
		})

		It("refuses to start without a usable key file or URL", func() {
			_, err := proberoute.NewClient(proberoute.ClientConfig{URL: srv.URL + proberoute.Path, KeyFile: filepath.Join(GinkgoT().TempDir(), "none")})
			Expect(err).To(HaveOccurred())
			short := filepath.Join(GinkgoT().TempDir(), "short")
			Expect(os.WriteFile(short, []byte("koinon_test"), 0o600)).To(Succeed())
			_, err = proberoute.NewClient(proberoute.ClientConfig{URL: srv.URL + proberoute.Path, KeyFile: short})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).NotTo(ContainSubstring("koinon_test\n"))
			_, err = proberoute.NewClient(proberoute.ClientConfig{URL: "ftp://gateway/x", KeyFile: keyFile})
			Expect(err).To(HaveOccurred())
		})
	})

	DescribeTable("ReadKeyHash takes the sha256 form only",
		func(content string, ok bool) {
			f := filepath.Join(GinkgoT().TempDir(), "hash")
			Expect(os.WriteFile(f, []byte(content), 0o600)).To(Succeed())
			_, err := proberoute.ReadKeyHash(f)
			Expect(err == nil).To(Equal(ok))
		},
		Entry("the hash of a key", gateway.HashKey(key)+"\n", true),
		Entry("the key itself", key, false),
		Entry("upper-case hex", strings.ToUpper(gateway.HashKey(key)), false),
		Entry("a short hash", "sha256:abcd", false),
		Entry("empty", "", false),
	)
})
