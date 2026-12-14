// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fixedNow is the clock of every spec: ages are counted from here.
var fixedNow = time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

// daysAgo is the ISO time n days (may be fractional) before fixedNow.
func daysAgo(n float64) string {
	return fixedNow.Add(-time.Duration(n * 24 * float64(time.Hour))).Format(time.RFC3339)
}

var errNoAnswer = errors.New("no answer")

// fakeFetch is the network seam: it answers by URL and records every request. A URL it does not know fails,
// like a curl --fail on a 404. It never opens a socket.
type fakeFetch struct {
	gets    map[string]string
	heads   map[string]http.Header
	calls   []string
	headers map[string]http.Header // request headers of the last get, by URL
	bearer  map[string]string      // a URL that answers only with this Authorization: Bearer token
}

func newFakeFetch() *fakeFetch {
	return &fakeFetch{gets: map[string]string{}, heads: map[string]http.Header{}, headers: map[string]http.Header{}, bearer: map[string]string{}}
}

func (f *fakeFetch) get(_ context.Context, url string, h http.Header) ([]byte, error) {
	f.calls = append(f.calls, "GET "+url)
	f.headers[url] = h
	if tok, ok := f.bearer[url]; ok && h.Get("Authorization") != "Bearer "+tok {
		return nil, errNoAnswer
	}
	if b, ok := f.gets[url]; ok {
		return []byte(b), nil
	}
	return nil, errNoAnswer
}

func (f *fakeFetch) head(_ context.Context, url string, _ http.Header) (http.Header, error) {
	f.calls = append(f.calls, "HEAD "+url)
	if h, ok := f.heads[url]; ok {
		return h, nil
	}
	return http.Header{}, nil
}

func (f *fakeFetch) count(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// harness builds a checker on the fake network and the fixed clock, with the output in out.
type harness struct {
	c     *checker
	out   *bytes.Buffer
	fetch *fakeFetch
	files map[string]string
}

func newHarness(mods ...func(*options)) *harness {
	h := &harness{out: &bytes.Buffer{}, fetch: newFakeFetch(), files: map[string]string{}}
	o := options{
		minAge: "3",
		out:    h.out,
		fetch:  h.fetch,
		now:    func() time.Time { return fixedNow },
		readRel: func(rel string) ([]byte, error) {
			if s, ok := h.files[rel]; ok {
				return []byte(s), nil
			}
			return nil, os.ErrNotExist
		},
	}
	for _, m := range mods {
		m(&o)
	}
	h.c = newChecker(context.Background(), o)
	return h
}

func (h *harness) lines() []string {
	s := strings.TrimRight(h.out.String(), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// gitRepo makes a repository in a temporary directory (real git, no network) and returns helpers for commits.
type gitRepo struct{ dir string }

func newGitRepo() *gitRepo {
	r := &gitRepo{dir: GinkgoT().TempDir()}
	r.git("init", "-q", "-b", "main", ".")
	r.git("config", "user.name", "t")
	r.git("config", "user.email", "t@example.invalid")
	r.git("config", "commit.gpgsign", "false")
	return r
}

func (r *gitRepo) git(args ...string) string {
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), string(out))
	return strings.TrimSpace(string(out))
}

func (r *gitRepo) write(rel, content string) {
	p := filepath.Join(r.dir, rel)
	Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
	Expect(os.WriteFile(p, []byte(content), 0o644)).To(Succeed())
}

func (r *gitRepo) commit(msg string) {
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", msg)
}

// newTestHTTPFetcher is an httpFetcher on a local test server with no retry delay. The second result makes
// a URL on that server.
func newTestHTTPFetcher(handler http.HandlerFunc) (*httpFetcher, func(string) string) {
	srv := httptest.NewServer(handler)
	DeferCleanup(srv.Close)
	return &httpFetcher{client: srv.Client(), retry: 3, delay: 0}, func(p string) string { return srv.URL + p }
}
