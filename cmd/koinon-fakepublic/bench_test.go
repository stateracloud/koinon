// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Planted logins of the private role: obviously fake, low-entropy test values.
const (
	userA   = "org-a"
	passA   = "koinon_test_not-a-real-password-a"
	tokenB  = "koinon_test_not-a-real-token-b"
	regHost = "registry.koinon-e2e.example"
)

func basicAuth(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// The parts of the fake that the ADR 0139 proof bench reads (issue #2003): its counters, its private role and its
// packages. Each counter and each check here also has a case that must not count or not pass.
var _ = Describe("the bench parts of the fake host", func() {
	handler := func(cfg config) (http.Handler, *counters) {
		GinkgoHelper()
		c := newCounters()
		h, err := newHandler(cfg, []byte("not a real wheel"), c)
		Expect(err).NotTo(HaveOccurred())
		return h, c
	}
	do := func(h http.Handler, method, target, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	requests := func(h http.Handler) []seen {
		GinkgoHelper()
		var out []seen
		Expect(json.Unmarshal(do(h, http.MethodGet, "/_fake/requests", "").Body.Bytes(), &out)).To(Succeed())
		return out
	}

	Describe("counters", func() {
		It("counts TCP connections, TLS connections by SNI name and requests by Host, and not its own reads", func() {
			h, c := handler(config{host: "public.koinon-e2e.example"})
			srv := httptest.NewUnstartedServer(h)
			srv.StartTLS() // a certificate for "example.com" and the loopback addresses
			cert := srv.TLS.Certificates[0]
			srv.Close()

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			tln := tls.NewListener(c.listener(ln, false), c.tlsConfig(cert))
			s := &http.Server{Handler: h}
			go func() { _ = s.Serve(tln) }()
			DeferCleanup(s.Close)

			pool := x509.NewCertPool()
			leaf, err := x509.ParseCertificate(cert.Certificate[0])
			Expect(err).NotTo(HaveOccurred())
			pool.AddCert(leaf)
			get := func(sni, host, path string) {
				tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: sni, InsecureSkipVerify: sni != "example.com"}}
				DeferCleanup(tr.CloseIdleConnections)
				req, err := http.NewRequest(http.MethodGet, "https://"+ln.Addr().String()+path, nil)
				Expect(err).NotTo(HaveOccurred())
				req.Host = host
				resp, err := (&http.Client{Transport: tr}).Do(req)
				Expect(err).NotTo(HaveOccurred())
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			get("example.com", "public.koinon-e2e.example", "/page")
			get("example.com", "public.koinon-e2e.example", "/page")
			get("downloads.koinon-e2e.example", "downloads.koinon-e2e.example:443", "/page")
			get("example.com", "public.koinon-e2e.example", "/_fake/counts")

			got := c.snapshot()
			Expect(got.TCP).To(Equal(4))
			Expect(got.Connections).To(Equal(map[string]int{"example.com": 3, "downloads.koinon-e2e.example": 1}))
			Expect(got.Requests).To(Equal(map[string]int{"public.koinon-e2e.example": 2, "downloads.koinon-e2e.example": 1}),
				"the read of /_fake/ is not a request of the bench")
			Expect(got.Requests).NotTo(HaveKey("registry.koinon-e2e.example"), "a host that got nothing has no count")
		})

		It("counts a connection without TLS under the empty name", func() {
			c := newCounters()
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			cl := c.listener(ln, true)
			DeferCleanup(cl.Close)
			go func() {
				conn, err := net.Dial("tcp", ln.Addr().String())
				if err == nil {
					_ = conn.Close()
				}
			}()
			conn, err := cl.Accept()
			Expect(err).NotTo(HaveOccurred())
			_ = conn.Close()
			Expect(c.snapshot()).To(Equal(snapshot{TCP: 1, Connections: map[string]int{"": 1}, Requests: map[string]int{}}))
		})
	})

	Describe("the private role", func() {
		var h http.Handler
		BeforeEach(func() {
			h, _ = handler(config{
				host: regHost, redirectHost: "downloads.koinon-e2e.example",
				logins: logins{basic: flagList{"a": userA + ":" + passA}, bearer: flagList{"b": tokenB}},
			})
		})

		It("answers 401 without a login, and with a wrong one", func() {
			for _, auth := range []string{"", basicAuth(userA, "koinon_test_wrong"), "Bearer koinon_test_wrong", basicAuth("x", "y")} {
				w := do(h, http.MethodGet, "/simple/koinon-e2e-hello/", auth)
				Expect(w.Code).To(Equal(http.StatusUnauthorized), auth)
				Expect(w.Header().Get("WWW-Authenticate")).To(HavePrefix("Basic"))
			}
		})

		It("serves with a login, and records the login's name and never its value", func() {
			Expect(do(h, http.MethodGet, "/simple/koinon-e2e-hello/", basicAuth(userA, passA)).Code).To(Equal(http.StatusOK))
			Expect(do(h, http.MethodGet, "/npm/koinon-e2e-hello", "Bearer "+tokenB).Code).To(Equal(http.StatusOK))
			Expect(do(h, http.MethodGet, "/npm/koinon-e2e-hello", "").Code).To(Equal(http.StatusUnauthorized))
			got := requests(h)
			Expect(got).To(HaveLen(3))
			Expect(got[0].Login).To(Equal("a"))
			Expect(got[1].Login).To(Equal("b"))
			Expect(got[2].Login).To(BeEmpty())
			Expect(got[2].Authorization).To(BeFalse())
			raw := do(h, http.MethodGet, "/_fake/requests", "").Body.String()
			Expect(raw).NotTo(ContainSubstring(passA))
			Expect(raw).NotTo(ContainSubstring(tokenB))
		})

		It("redirects a download to the second host, only with the login", func() {
			Expect(do(h, http.MethodGet, "/download/files/"+wheelName, "").Code).To(Equal(http.StatusUnauthorized))
			w := do(h, http.MethodGet, "/download/files/"+wheelName, basicAuth(userA, passA))
			Expect(w.Code).To(Equal(http.StatusFound))
			Expect(w.Header().Get("Location")).To(Equal("https://downloads.koinon-e2e.example/files/" + wheelName))
			// An escaped query mark stays in the path of the target.
			w = do(h, http.MethodGet, "/download/files/a%3Fb.whl", basicAuth(userA, passA))
			Expect(w.Header().Get("Location")).To(Equal("https://downloads.koinon-e2e.example/files/a%3Fb.whl"))
		})

		It("returns the request's headers at /headers, with no login needed", func() {
			w := do(h, http.MethodGet, "/headers", "Bearer koinon_test_not-a-real-sandbox-token")
			Expect(w.Code).To(Equal(http.StatusOK))
			var got map[string][]string
			Expect(json.Unmarshal(w.Body.Bytes(), &got)).To(Succeed())
			Expect(got).To(HaveKeyWithValue("Authorization", []string{"Bearer koinon_test_not-a-real-sandbox-token"}))
		})
	})

	It("the public role needs no login and has no redirect unless one is set", func() {
		h, _ := handler(config{host: "public.koinon-e2e.example"})
		Expect(do(h, http.MethodGet, "/npm/koinon-e2e-hello", "").Code).To(Equal(http.StatusOK))
		Expect(do(h, http.MethodGet, "/download/files/x", "").Code).To(Equal(http.StatusNotFound))
	})

	Describe("packages", func() {
		const host = "public.koinon-e2e.example"
		var h http.Handler
		BeforeEach(func() { h, _ = handler(config{host: host}) })
		body := func(path string) []byte {
			GinkgoHelper()
			w := do(h, http.MethodGet, path, "")
			Expect(w.Code).To(Equal(http.StatusOK), path)
			return w.Body.Bytes()
		}
		untar := func(b []byte) map[string]string {
			GinkgoHelper()
			gz, err := gzip.NewReader(bytes.NewReader(b))
			Expect(err).NotTo(HaveOccurred())
			tr := tar.NewReader(gz)
			out := map[string]string{}
			for {
				hd, err := tr.Next()
				if errors.Is(err, io.EOF) {
					return out
				}
				Expect(err).NotTo(HaveOccurred())
				raw, err := io.ReadAll(tr)
				Expect(err).NotTo(HaveOccurred())
				out[hd.Name] = string(raw)
			}
		}
		unzip := func(b []byte) map[string]string {
			GinkgoHelper()
			zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
			Expect(err).NotTo(HaveOccurred())
			out := map[string]string{}
			for _, f := range zr.File {
				rc, err := f.Open()
				Expect(err).NotTo(HaveOccurred())
				raw, err := io.ReadAll(rc)
				Expect(err).NotTo(HaveOccurred())
				_ = rc.Close()
				out[f.Name] = string(raw)
			}
			return out
		}

		It("npm: the packument names a tarball whose shasum and integrity match", func() {
			var doc struct {
				Versions map[string]struct {
					Dist struct{ Tarball, Shasum, Integrity string }
				}
			}
			Expect(json.Unmarshal(body("/npm/koinon-e2e-hello"), &doc)).To(Succeed())
			d := doc.Versions["1.0.0"].Dist
			Expect(d.Tarball).To(HavePrefix("https://" + host + "/npm/"))
			tgz := body(strings.TrimPrefix(d.Tarball, "https://"+host))
			s1, s512 := sha1.Sum(tgz), sha512.Sum512(tgz)
			Expect(d.Shasum).To(Equal(hex.EncodeToString(s1[:])))
			Expect(d.Integrity).To(Equal("sha512-" + base64.StdEncoding.EncodeToString(s512[:])))
			Expect(untar(tgz)).To(HaveKeyWithValue("package/index.js", ContainSubstring(NPMMarker)))
		})

		It("Go: the go-import tag names the proxy, and the module zip has the module's prefix", func() {
			Expect(string(body("/go/hello?go-get=1"))).To(ContainSubstring(`content="` + host + `/go/hello mod https://` + host + `/goproxy"`))
			base := "/goproxy/" + host + "/go/hello/@v/"
			Expect(string(body(base + "list"))).To(Equal("v1.0.0\n"))
			Expect(string(body(base + "v1.0.0.mod"))).To(HavePrefix("module " + host + "/go/hello\n"))
			files := unzip(body(base + "v1.0.0.zip"))
			Expect(files).To(HaveKeyWithValue(host+"/go/hello@v1.0.0/hello.go", ContainSubstring(GoMarker)))
			Expect(files).To(HaveKey(host + "/go/hello@v1.0.0/go.mod"))
		})

		It("Cargo: the sparse index entry's cksum matches the crate", func() {
			Expect(string(body("/cargo/index/config.json"))).To(ContainSubstring(`"dl":"https://` + host + `/cargo/api/v1/crates"`))
			var entry struct{ Name, Vers, Cksum string }
			Expect(json.Unmarshal(body("/cargo/index/ko/in/koinon-e2e-hello"), &entry)).To(Succeed())
			crate := body("/cargo/api/v1/crates/koinon-e2e-hello/1.0.0/download")
			sum := sha256.Sum256(crate)
			Expect(entry.Cksum).To(Equal(hex.EncodeToString(sum[:])))
			Expect(untar(crate)).To(HaveKeyWithValue("koinon-e2e-hello-1.0.0/src/lib.rs", ContainSubstring(CargoMarker)))
		})

		DescribeTable("Cargo index paths follow the length of the name", func(name, want string) {
			Expect(cargoIndexPath(name)).To(Equal(want))
		},
			Entry(nil, "a", "1/a"), Entry(nil, "ab", "2/ab"), Entry(nil, "abc", "3/a/abc"), Entry(nil, "serde", "se/rd/serde"))

		It("Maven: the pom, the jar and their .sha1 files", func() {
			dir := "/maven2/dev/koinon/e2e/koinon-e2e-hello/"
			Expect(string(body(dir + "maven-metadata.xml"))).To(ContainSubstring("<release>1.0.0</release>"))
			for _, f := range []string{"koinon-e2e-hello-1.0.0.pom", "koinon-e2e-hello-1.0.0.jar"} {
				b := body(dir + "1.0.0/" + f)
				s := sha1.Sum(b)
				Expect(string(body(dir + "1.0.0/" + f + ".sha1"))).To(Equal(hex.EncodeToString(s[:])))
			}
			Expect(unzip(body(dir + "1.0.0/koinon-e2e-hello-1.0.0.jar"))).To(HaveKeyWithValue("koinon-e2e-marker.txt", ContainSubstring(MavenMarker)))
		})
	})
})
