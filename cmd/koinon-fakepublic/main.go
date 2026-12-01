// SPDX-License-Identifier: Apache-2.0

// Command koinon-fakepublic stands in for a public web host and a public Python package index in the kind
// e2e test of the agent environment (ADR 0129, issue #616). It is a test fixture, never a product
// component. The kind run gives its Service an address outside every private range and a DNS name, so
// the gateway's egress listener reaches it as it reaches a host on the internet: through a route that
// "*" or an exact host gives, and with the URL policy that refuses internal addresses.
//
//	GET /page                       a text page that holds PageMarker
//	GET /simple/                    a PEP 503 root index with one project
//	GET /simple/koinon-e2e-hello/   the project page: one absolute https link to the wheel on -host
//	GET /files/<wheel>              a pure-Python wheel; its module holds WheelMarker
//	GET /_fake/requests             every request so far: method, path, and whether it carried an
//	                                Authorization or actor token header (never the header's value)
//
// The project page links to https://<host>/files/... as PyPI links to files.pythonhosted.org, so a pip
// install through the gateway passes only when the gateway rewrites the index links to its own form.
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"log/slog"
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
	Path          string `json:"path"`
	Authorization bool   `json:"authorization"`
	ActorToken    bool   `json:"actorToken"`
}

func main() {
	addr := flag.String("addr", ":8443", "listen address")
	host := flag.String("host", "public.koinon-e2e.example", "the public host name that the index links name")
	certFile := flag.String("tls-cert-file", "", "serve HTTPS with this certificate (PEM); needs -tls-key-file")
	keyFile := flag.String("tls-key-file", "", "the key of -tls-cert-file (PEM)")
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
	sum := sha256.Sum256(wheel)

	var mu sync.Mutex
	var log []seen
	mux := http.NewServeMux()
	mux.HandleFunc("GET /page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintln(w, PageMarker)
	})
	mux.HandleFunc("GET /simple/{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, "<!DOCTYPE html>\n<html><body><a href=\"/simple/%s/\">%s</a></body></html>\n", project, project)
	})
	projectPage := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		link := "https://" + *host + "/files/" + wheelName + "#sha256=" + hex.EncodeToString(sum[:])
		_, _ = fmt.Fprintf(w, "<!DOCTYPE html>\n<html><body><a href=\"%s\">%s</a></body></html>\n", html.EscapeString(link), wheelName)
	}
	mux.HandleFunc("GET /simple/"+project+"/{$}", projectPage)
	mux.HandleFunc("GET /simple/"+project, projectPage)
	mux.HandleFunc("GET /files/"+wheelName, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(wheel)
	})
	mux.HandleFunc("GET /_fake/requests", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(log)
	})
	record := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/_fake/") {
				mu.Lock()
				log = append(log, seen{
					Method: r.Method, Path: r.URL.Path,
					Authorization: r.Header.Get("Authorization") != "", ActorToken: r.Header.Get("Koinon-Actor-Token") != "",
				})
				mu.Unlock()
				slog.Info("request", "method", r.Method, "path", r.URL.Path)
			}
			next.ServeHTTP(w, r)
		})
	}

	srv := &http.Server{Addr: *addr, Handler: record(mux), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	serve := srv.ListenAndServe
	if *certFile != "" {
		serve = func() error { return srv.ListenAndServeTLS(*certFile, *keyFile) }
	}
	slog.Info("koinon-fakepublic listening", "addr", *addr, "host", *host, "tls", *certFile != "")
	if err := serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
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
