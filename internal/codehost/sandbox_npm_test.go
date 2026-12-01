// SPDX-License-Identifier: Apache-2.0

package codehost_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// Issue #1086: npm in a Substrate guest reaches the gateway's registry route, and the egress layer outside the
// guest finds the actor token in the Authorization header that npm sends.
var _ = Describe("npm in a sandbox on the gateway's registry route", func() {
	It("renders the registry URL and the public placeholder, and nothing else", func() {
		cfg := string(codehost.EgressNPMConfig("http://koinon-mcp-gateway.koinon.svc:8082/", "registry.npmjs.org"))
		Expect(cfg).To(Equal(codehost.NPMConfigMarker + "\n" +
			"registry=http://koinon-mcp-gateway.koinon.svc:8082/egress/registry.npmjs.org/\n" +
			"//koinon-mcp-gateway.koinon.svc:8082/egress/registry.npmjs.org/:_authToken=" + actortoken.Placeholder + "\n"))
	})

	It("makes npm send its registry request to the gateway prefix with the placeholder as bearer token", func() {
		testenv.Require(testenv.Binary("npm"))
		var mu sync.Mutex
		paths, auths := map[string]bool{}, map[string]bool{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths[r.URL.Path], auths[r.Header.Get("Authorization")] = true, true
			mu.Unlock()
			http.NotFound(w, r)
		}))
		DeferCleanup(srv.Close)
		dir := GinkgoT().TempDir()
		rc := filepath.Join(dir, "npmrc")
		Expect(os.WriteFile(rc, codehost.EgressNPMConfig(srv.URL, "registry.npmjs.org"), 0o600)).To(Succeed())
		c := exec.Command("npm", "view", "left-pad", "--userconfig", rc, "--fetch-retries=0", "--cache", filepath.Join(dir, "cache"))
		c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
		_, _ = c.CombinedOutput() // the fake answers 404: only the request counts
		mu.Lock()
		defer mu.Unlock()
		Expect(paths).To(HaveKey("/egress/registry.npmjs.org/left-pad"))
		for p := range paths {
			Expect(p).To(HavePrefix("/egress/registry.npmjs.org/"), "every request of npm goes to the gateway prefix")
		}
		Expect(auths).To(Equal(map[string]bool{"Bearer " + actortoken.Placeholder: true}), "and carries the placeholder only")
		Expect(strings.Contains(string(codehost.EgressNPMConfig(srv.URL, "registry.npmjs.org")), "Basic")).To(BeFalse())
	})
})
