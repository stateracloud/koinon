// SPDX-License-Identifier: Apache-2.0

package egress_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/faketls"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/testing/fakeactor"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// npmTarball is a package tarball with one package.json.
func npmTarball(name, version string) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	body := []byte(`{"name":"` + name + `","version":"` + version + `"}`)
	Expect(tw.WriteHeader(&tar.Header{Name: "package/package.json", Mode: 0o644, Size: int64(len(body))})).To(Succeed())
	_, err := tw.Write(body)
	Expect(err).NotTo(HaveOccurred())
	Expect(tw.Close()).To(Succeed())
	Expect(zw.Close()).To(Succeed())
	return buf.Bytes()
}

// Issue #1996: npm, pnpm and yarn install a scoped package through the gateway's npm registry route.
var _ = Describe("a scoped npm package through the npm registry route (issue #1996)", func() {
	var (
		gwSrv *httptest.Server
		tok   string
		mu    sync.Mutex
		paths []string
	)

	BeforeEach(func() {
		paths = nil
		tgz := npmTarball("@acme/left-pad", "1.0.0")
		sum := sha512.Sum512(tgz)
		integrity := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])

		set, err := faketls.Make("npm-test-ca", []string{route.NPMRegistryHost})
		Expect(err).NotTo(HaveOccurred())
		cert, err := tls.X509KeyPair(set.Cert, set.Key)
		Expect(err).NotTo(HaveOccurred())
		roots := x509.NewCertPool()
		Expect(roots.AppendCertsFromPEM(set.CA)).To(BeTrue())

		upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.EscapedPath())
			mu.Unlock()
			switch p := r.URL.EscapedPath(); {
			case p == "/@acme%2fleft-pad" || p == "/@acme%2Fleft-pad":
				// The registry names the tarball with a literal slash; the client asks the gateway for it.
				tarball := gwSrv.URL + "/egress/" + route.NPMRegistryHost + "/@acme/left-pad/-/left-pad-1.0.0.tgz"
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": "@acme/left-pad", "dist-tags": map[string]string{"latest": "1.0.0"},
					"versions": map[string]any{"1.0.0": map[string]any{
						"name": "@acme/left-pad", "version": "1.0.0",
						"dist": map[string]string{"tarball": tarball, "integrity": integrity},
					}},
				})
			case p == "/@acme/left-pad/-/left-pad-1.0.0.tgz":
				_, _ = w.Write(tgz)
			default:
				http.NotFound(w, r)
			}
		}))
		upstream.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		upstream.StartTLS()
		DeferCleanup(upstream.Close)

		ver := fakeactor.NewTable()
		tok, err = ver.Minter().Mint(actortoken.Actor{Org: "acme", Agent: "builder", Run: "run-1"}, 0)
		Expect(err).NotTo(HaveOccurred())
		addr := upstream.Listener.Addr().String()
		gw, err := egress.New(egress.Options{
			Identifier: ver,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			},
			RootCAs: roots,
			Metrics: egress.NewMetrics(nil),
			Log:     slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		table, err := route.Compile([]route.Route{{
			Name: "registry", Class: route.ClassRegistry, Host: route.NPMRegistryHost,
			Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/"},
		}})
		Expect(err).NotTo(HaveOccurred())
		gw.Apply(table)
		gwSrv = httptest.NewServer(gw.Handler())
		DeferCleanup(gwSrv.Close)
	})

	DescribeTable("installs the package",
		func(client string, args ...string) {
			testenv.Require(testenv.Binary(client))
			dir := GinkgoT().TempDir()
			proj := filepath.Join(dir, "proj")
			Expect(os.MkdirAll(proj, 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(proj, "package.json"), []byte(`{"name":"p","version":"1.0.0"}`), 0o644)).To(Succeed())
			registry := gwSrv.URL + "/egress/" + route.NPMRegistryHost + "/"
			rc := "registry=" + registry + "\n//" + strings.TrimPrefix(registry, "http://") + ":_authToken=" + tok + "\n"
			Expect(os.WriteFile(filepath.Join(proj, ".npmrc"), []byte(rc), 0o600)).To(Succeed())
			c := exec.Command(client, append(args, "--registry", registry)...)
			c.Dir = proj
			// A pnpm or yarn of corepack keeps its own copy under the user's home; it stays reachable.
			corepack := os.Getenv("COREPACK_HOME")
			if home, err := os.UserHomeDir(); corepack == "" && err == nil {
				corepack = filepath.Join(home, ".cache", "node", "corepack")
			}
			c.Env = []string{
				"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "XDG_CACHE_HOME=" + filepath.Join(dir, "cache"),
				"npm_config_cache=" + filepath.Join(dir, "npm-cache"), "COREPACK_HOME=" + corepack,
				"COREPACK_ENABLE_DOWNLOAD_PROMPT=0",
			}
			out, err := c.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
			got, err := os.ReadFile(filepath.Join(proj, "node_modules", "@acme", "left-pad", "package.json"))
			Expect(err).NotTo(HaveOccurred(), string(out))
			Expect(string(got)).To(ContainSubstring(`"@acme/left-pad"`))
			mu.Lock()
			defer mu.Unlock()
			Expect(paths).To(ContainElement(MatchRegexp(`^/@acme%2[fF]left-pad$`)))
			Expect(paths).To(ContainElement("/@acme/left-pad/-/left-pad-1.0.0.tgz"))
		},
		Entry("npm", "npm", "install", "@acme/left-pad", "--no-audit", "--no-fund"),
		Entry("pnpm", "pnpm", "add", "@acme/left-pad", "--store-dir", "store"),
		Entry("yarn", "yarn", "add", "@acme/left-pad", "--no-lockfile", "--cache-folder", "yarn-cache"),
	)
})
