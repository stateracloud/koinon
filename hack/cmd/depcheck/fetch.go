// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"time"
)

// fetcher is the network seam of the age check: every registry and API call goes through it. The specs give
// a fake; nothing in the tests opens a socket.
type fetcher interface {
	// get is curl --fail --location --retry 3: the body of a successful answer, an error for any other.
	get(ctx context.Context, url string, h http.Header) ([]byte, error)
	// head is curl -I: the headers of the answer, whatever its status (a registry answers 401 with the
	// challenge). Only a transport failure is an error.
	head(ctx context.Context, url string, h http.Header) (http.Header, error)
}

const (
	fetchTimeout = 30 * time.Second // curl --max-time 30
	fetchRetries = 3                // curl --retry 3
	fetchDelay   = 2 * time.Second  // curl --retry-delay 2
)

// httpFetcher is the fetcher on net/http. Public endpoints only: no credential is added here.
type httpFetcher struct {
	client *http.Client
	retry  int
	delay  time.Duration
}

func newHTTPFetcher() *httpFetcher {
	return &httpFetcher{client: &http.Client{Timeout: fetchTimeout}, retry: fetchRetries, delay: fetchDelay}
}

// statusError is a final answer with a status of 400 or more.
type statusError struct{ status int }

func (e statusError) Error() string { return fmt.Sprintf("HTTP status %d", e.status) }

// transient is what curl --retry retries: a timeout, and the statuses 408, 429, 500, 502, 503 and 504. A
// refused connection or an unknown host is not retried.
func transient(err error) bool {
	var se statusError
	if errors.As(err, &se) {
		switch se.status {
		case 408, 429, 500, 502, 503, 504:
			return true
		}
		return false
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (f *httpFetcher) do(ctx context.Context, method, url string, h http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range h {
		req.Header[k] = v
	}
	return f.client.Do(req)
}

func (f *httpFetcher) get(ctx context.Context, url string, h http.Header) ([]byte, error) {
	var err error
	for attempt := 0; ; attempt++ {
		var body []byte
		body, err = f.getOnce(ctx, url, h)
		if err == nil || attempt >= f.retry || !transient(err) {
			return body, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.delay):
		}
	}
}

func (f *httpFetcher) getOnce(ctx context.Context, url string, h http.Header) ([]byte, error) {
	resp, err := f.do(ctx, http.MethodGet, url, h)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, statusError{resp.StatusCode}
	}
	return io.ReadAll(resp.Body)
}

func (f *httpFetcher) head(ctx context.Context, url string, h http.Header) (http.Header, error) {
	resp, err := f.do(ctx, http.MethodHead, url, h)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.Header, nil
}

// stubFetcher is the test hook DEPCHECK_FETCH_STUB: the named executable answers every request, as a stub
// curl on the PATH does for the bash form. It runs `<stub> <url>` (a GET) or `<stub> -I <url>` (a HEAD) and
// its standard output is the body; a non-zero exit is a failed fetch. A HEAD answer is parsed for headers.
type stubFetcher struct{ path string }

func (s stubFetcher) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, s.path, args...) //nolint:gosec // the test hook names its own stub
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	return out.Bytes(), err
}

func (s stubFetcher) get(ctx context.Context, url string, _ http.Header) ([]byte, error) {
	return s.run(ctx, url)
}

func (s stubFetcher) head(ctx context.Context, url string, _ http.Header) (http.Header, error) {
	out, err := s.run(ctx, "-I", url)
	h := http.Header{}
	if err != nil {
		return h, nil
	}
	for _, line := range bytes.Split(out, []byte("\n")) {
		k, v, ok := bytes.Cut(bytes.TrimRight(line, "\r"), []byte(":"))
		if ok {
			h.Add(string(k), string(bytes.TrimSpace(v)))
		}
	}
	return h, nil
}
