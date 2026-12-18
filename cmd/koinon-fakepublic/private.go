// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// logins are the logins that the private role accepts, by name. A login is a Basic user and password or a Bearer
// token; the test plants each value (an obviously fake one) and reads back only the name of the login a request
// carried, so the record of the fake never holds a value.
type logins struct {
	basic  map[string]string // name -> "user:password"
	bearer map[string]string // name -> token
}

// flagList is a repeatable flag of name=value pairs.
type flagList map[string]string

func (f flagList) String() string {
	names := make([]string, 0, len(f))
	for k := range f {
		names = append(names, k)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func (f flagList) Set(v string) error {
	name, value, ok := strings.Cut(v, "=")
	if !ok || name == "" || value == "" {
		return fmt.Errorf("want name=value, got %q", v)
	}
	if _, dup := f[name]; dup {
		return fmt.Errorf("login %q given twice", name)
	}
	f[name] = value
	return nil
}

func (l logins) empty() bool { return len(l.basic) == 0 && len(l.bearer) == 0 }

// match returns the name of the login that the Authorization header carries, or "" when it carries none that the
// fake knows.
func (l logins) match(header string) string {
	scheme, cred, ok := strings.Cut(header, " ")
	if !ok {
		return ""
	}
	var table map[string]string
	switch strings.ToLower(scheme) {
	case "basic":
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cred))
		if err != nil {
			return ""
		}
		cred, table = string(raw), l.basic
	case "bearer":
		cred, table = strings.TrimSpace(cred), l.bearer
	default:
		return ""
	}
	for name, want := range table {
		if subtle.ConstantTimeCompare([]byte(cred), []byte(want)) == 1 {
			return name
		}
	}
	return ""
}

// open is true for a path that the private role serves without a login: its own record and /headers.
func open(path string) bool {
	return strings.HasPrefix(path, "/_fake/") || path == "/headers"
}

// requireLogin answers 401 to a request without a known login, as a private registry does, and passes the rest.
func requireLogin(l logins, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if open(r.URL.Path) || l.match(r.Header.Get("Authorization")) != "" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="koinon-e2e"`)
		http.Error(w, "login required", http.StatusUnauthorized)
	})
}

// registerHeaders serves GET /headers: the headers of the request, values included. A registry can return what a
// client sent it, the login too (ADR 0139 decision 9); the bench uses this path to see which Authorization
// arrived at the host (decision 10). It is open in both roles.
func registerHeaders(mux *http.ServeMux) {
	mux.HandleFunc("GET /headers", func(w http.ResponseWriter, r *http.Request) {
		h := map[string][]string{}
		for k, v := range r.Header {
			h[k] = v
		}
		h["Host"] = []string{r.Host}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(h)
	})
}

// registerRedirect serves GET /download/<path>: a redirect to https://<to>/<path>, as Artifactory redirects a
// download to its cloud storage (ADR 0139 decision 9). It needs the login in the private role.
func registerRedirect(mux *http.ServeMux, to string) {
	mux.HandleFunc("GET /download/{path...}", func(w http.ResponseWriter, r *http.Request) {
		// url.URL escapes the path, so the target keeps the path and the fixed host for each request path.
		target := url.URL{Scheme: "https", Host: to, Path: "/" + r.PathValue("path")}
		http.Redirect(w, r, target.String(), http.StatusFound) //nolint:gosec // the host is the fixed flag value
	})
}
