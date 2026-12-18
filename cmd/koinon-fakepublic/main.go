// SPDX-License-Identifier: Apache-2.0

// Command koinon-fakepublic stands in for a public web host and public package registries, or for an
// organization's private registry, in the kind e2e tests: the agent environment (ADR 0129, issue #616) and the
// proof bench of ADR 0139 (decision 14, issue #2003). It is a test fixture, never a product component. The kind
// run gives the public role an address outside every private range and DNS names, so the egress path reaches it
// as it reaches a host on the internet; the private role has a cluster address, as a registry inside a company.
//
//	GET /page                       a text page that holds PageMarker
//	GET /simple/                    a root index with one project
//	GET /simple/koinon-e2e-hello/   the project page: one absolute https link to the wheel on -host
//	                                (both as PEP 503 HTML, or as the PEP 691 JSON form with the PEP 700
//	                                upload time when the Accept header asks for it, as pip and uv do)
//	GET /files/<wheel>              a pure-Python wheel; its module holds WheelMarker
//	npm, Go, Cargo, Maven           one package each (packages.go)
//	GET /headers                    the request's headers, values included (private.go); never needs a login
//	GET /download/<path>            with -redirect-host: a redirect to https://<redirect-host>/<path>
//	GET /_fake/requests             every request so far: method, host, path, whether it carried an
//	                                Authorization or actor token header, the name of the login it carried
//	                                (never a header's value), and when it came
//	GET /_fake/counts               TCP connections, TLS connections by SNI name, requests by Host (counters.go)
//
// With one or more -login or -bearer flags the fake is a private registry: each path but /headers and /_fake/
// answers 401 without one of those logins.
//
// The project page links to https://<host>/files/... as PyPI links to files.pythonhosted.org, so a pip
// install through the gateway passes only when the gateway rewrites the index links to its own form.
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// PageMarker is in the body of GET /page.
	PageMarker = "koinon-e2e-public-page"
	// WheelMarker is the value of MARKER in the module of the wheel.
	WheelMarker = "koinon-e2e-pip-installed"
	project     = "koinon-e2e-hello"
	module      = "koinon_e2e_hello"
	version     = "1.0"
	wheelName   = module + "-" + version + "-py3-none-any.whl"
)

type seen struct {
	Method        string `json:"method"`
	Host          string `json:"host"`
	Path          string `json:"path"`
	Authorization bool   `json:"authorization"`
	ActorToken    bool   `json:"actorToken"`
	// Login is the name of the login of the private role that the request carried, or "".
	Login string `json:"login,omitempty"`
	// Time is when the fake got the request.
	Time time.Time `json:"time"`
}

// config is what main reads from its flags.
type config struct {
	host         string
	redirectHost string
	logins       logins
}

// newHandler builds the fake's handler: its pages and packages, its record and its counters.
func newHandler(cfg config, wheel []byte, c *counters) (http.Handler, error) {
	var mu sync.Mutex
	var log []seen
	mux := http.NewServeMux()
	mux.HandleFunc("GET /page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintln(w, PageMarker)
	})
	registerIndex(mux, cfg.host, wheel)
	if err := registerPackages(mux, cfg.host); err != nil {
		return nil, err
	}
	registerHeaders(mux)
	if cfg.redirectHost != "" {
		registerRedirect(mux, cfg.redirectHost)
	}
	mux.HandleFunc("GET /_fake/requests", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(log)
	})
	mux.HandleFunc("GET /_fake/counts", c.serveHTTP)
	var h http.Handler = mux
	if !cfg.logins.empty() {
		h = requireLogin(cfg.logins, mux)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/_fake/") {
			c.request(r)
			mu.Lock()
			log = append(log, seen{
				Method: r.Method, Host: hostOf(r), Path: r.URL.Path,
				Authorization: r.Header.Get("Authorization") != "", ActorToken: r.Header.Get("Koinon-Actor-Token") != "",
				Login: cfg.logins.match(r.Header.Get("Authorization")), Time: time.Now().UTC(),
			})
			mu.Unlock()
			slog.Info("request", "method", r.Method, "host", hostOf(r), "path", r.URL.Path)
		}
		h.ServeHTTP(w, r)
	}), nil
}

func main() {
	addr := flag.String("addr", ":8443", "listen address")
	host := flag.String("host", "public.koinon-e2e.example", "the host name that the index and package links name")
	certFile := flag.String("tls-cert-file", "", "serve HTTPS with this certificate (PEM); needs -tls-key-file")
	keyFile := flag.String("tls-key-file", "", "the key of -tls-cert-file (PEM)")
	redirectHost := flag.String("redirect-host", "", "serve GET /download/<path> as a redirect to https://<this host>/<path>")
	basic, bearer := flagList{}, flagList{}
	flag.Var(basic, "login", "name=user:password: a Basic login of the private role (repeatable; planted test values only)")
	flag.Var(bearer, "bearer", "name=token: a Bearer login of the private role (repeatable; planted test values only)")
	flag.Parse()
	if (*certFile == "") != (*keyFile == "") {
		slog.Error("koinon-fakepublic: -tls-cert-file and -tls-key-file go together")
		os.Exit(2)
	}
	wheel, err := buildWheel()
	if err != nil {
		slog.Error("koinon-fakepublic: build the wheel", "err", err)
		os.Exit(1)
	}
	c := newCounters()
	h, err := newHandler(config{host: *host, redirectHost: *redirectHost, logins: logins{basic: basic, bearer: bearer}}, wheel, c)
	if err != nil {
		slog.Error("koinon-fakepublic: build the packages", "err", err)
		os.Exit(1)
	}

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", *addr)
	if err != nil {
		slog.Error("koinon-fakepublic: listen", "err", err)
		os.Exit(1)
	}
	ln = c.listener(ln, *certFile == "")
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	if *certFile != "" {
		cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
		if err != nil {
			slog.Error("koinon-fakepublic: load the certificate", "err", err)
			os.Exit(1)
		}
		ln = tls.NewListener(ln, c.tlsConfig(cert))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("koinon-fakepublic listening", "addr", *addr, "host", *host, "tls", *certFile != "", "private", len(basic)+len(bearer) > 0)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("koinon-fakepublic", "err", err)
		os.Exit(1) //nolint:gocritic // stop only cancels the signal context
	}
}

// buildWheel returns a pure-Python wheel (PEP 427) of one module that holds WheelMarker, with a RECORD
// that names the hash and size of each file.
func buildWheel() ([]byte, error) {
	info := module + "-" + version + ".dist-info/"
	files := []struct{ name, body string }{
		{module + "/__init__.py", "MARKER = \"" + WheelMarker + "\"\n"},
		{info + "METADATA", "Metadata-Version: 2.1\nName: " + project + "\nVersion: " + version + "\nSummary: Koinon e2e test package\n"},
		{info + "WHEEL", "Wheel-Version: 1.0\nGenerator: koinon-fakepublic\nRoot-Is-Purelib: true\nTag: py3-none-any\n"},
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	var record strings.Builder
	for _, f := range files {
		w, err := zw.Create(f.name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write([]byte(f.body)); err != nil {
			return nil, err
		}
		h := sha256.Sum256([]byte(f.body))
		fmt.Fprintf(&record, "%s,sha256=%s,%d\n", f.name, base64.RawURLEncoding.EncodeToString(h[:]), len(f.body))
	}
	record.WriteString(info + "RECORD,,\n")
	w, err := zw.Create(info + "RECORD")
	if err != nil {
		return nil, err
	}
	if _, err := w.Write([]byte(record.String())); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
