// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// fetcher reads one file below <base>/<snapshot>/. It is the seam of the network: a test gives a fake.
type fetcher interface {
	fetch(ctx context.Context, snapshot, rel string) ([]byte, error)
}

// newFetcher is the production factory: a URL is read over HTTP, anything else is a directory.
func newFetcher(base string) fetcher {
	if strings.HasPrefix(base, "http://") || strings.HasPrefix(base, "https://") {
		return &httpFetcher{base: base, client: &http.Client{Timeout: 120 * time.Second}, sleep: sleepCtx}
	}
	return dirFetcher{root: strings.TrimPrefix(base, "file://")}
}

type dirFetcher struct{ root string }

func (d dirFetcher) fetch(_ context.Context, snapshot, rel string) ([]byte, error) {
	return os.ReadFile(filepath.Join(d.root, snapshot, rel)) //nolint:gosec // the --base-url directory of the maintainer's own run
}

// httpFetcher is `curl --silent --show-error --fail --location --retry 3 --retry-delay 2 --max-time 120`.
type httpFetcher struct {
	base   string
	client *http.Client
	sleep  func(context.Context, time.Duration) error
}

const (
	fetchRetries    = 3
	fetchRetryDelay = 2 * time.Second
	maxFetchBytes   = 1 << 30
)

func (h *httpFetcher) fetch(ctx context.Context, snapshot, rel string) ([]byte, error) {
	url := h.base + "/" + snapshot + "/" + rel
	var err error
	for attempt := 0; attempt <= fetchRetries; attempt++ {
		if attempt > 0 {
			if serr := h.sleep(ctx, fetchRetryDelay); serr != nil {
				return nil, serr
			}
		}
		var retry bool
		var data []byte
		data, retry, err = h.once(ctx, url)
		if err == nil {
			return data, nil
		}
		if !retry {
			return nil, err
		}
	}
	return nil, err
}

// once makes one request; retry says whether curl would try again (a transport error, 408, 429, 5xx).
func (h *httpFetcher) once(ctx context.Context, url string) (data []byte, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, ctx.Err() == nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		switch resp.StatusCode {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			retry = true
		}
		return nil, retry, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes))
	return data, ctx.Err() == nil, err
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// decompressFunc turns a Packages file into text by its extension (".xz", ".gz" or ""). Production runs
// xz for ".xz" (the standard library has no reader); a test gives a fake.
type decompressFunc func(ctx context.Context, ext string, data []byte) ([]byte, error)

func execDecompress(ctx context.Context, ext string, data []byte) ([]byte, error) {
	switch ext {
	case ".xz":
		c := exec.CommandContext(ctx, "xz", "-dc")
		c.Stdin = bytes.NewReader(data)
		var out, errb bytes.Buffer
		c.Stdout, c.Stderr = &out, &errb
		if err := c.Run(); err != nil {
			return nil, fmt.Errorf("xz -dc: %w: %s", err, strings.TrimSpace(errb.String()))
		}
		return out.Bytes(), nil
	case ".gz":
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		return io.ReadAll(zr)
	}
	return data, nil
}

// verifyFunc checks a clearsigned InRelease with gpgv and the keyring. It returns the signed text, the
// --status-fd lines and the combined output of gpgv; a non-nil error means gpgv refused the file. It is
// the seam of the keyring: a test gives a fake.
type verifyFunc func(ctx context.Context, keyring string, inRelease []byte) (release, status, output []byte, err error)

// gpgvVerify is `gpgv --keyring KEYRING --status-fd 3 --output - INRELEASE`. Only the signed text gpgv writes
// out is read afterwards: lines outside the clearsigned block do not change gpgv's verdict, so the raw file
// could carry an unsigned SHA256 list. The text goes to standard output, not to a file: gpgv 2.5 leaves a
// `.part` file behind when it is given one.
func gpgvVerify(ctx context.Context, keyring string, inRelease []byte) (release, status, output []byte, err error) {
	dir, err := os.MkdirTemp("", "ubuntu-snapshot-bump.")
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	in, st := filepath.Join(dir, "InRelease"), filepath.Join(dir, "gpgv.status")
	if err := os.WriteFile(in, inRelease, 0o600); err != nil {
		return nil, nil, nil, err
	}
	sf, err := os.Create(st) //nolint:gosec // a file in the private temporary directory made above
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { _ = sf.Close() }()
	c := exec.CommandContext(ctx, "gpgv", "--keyring", keyring, "--status-fd", "3", "--output", "-", in) //nolint:gosec // the keyring is the --keyring option of the maintainer's own run
	var text, out bytes.Buffer
	c.Stdout, c.Stderr = &text, &out
	c.ExtraFiles = []*os.File{sf}
	runErr := c.Run()
	status, _ = os.ReadFile(st) //nolint:gosec // see above
	if runErr != nil {
		return nil, status, out.Bytes(), runErr
	}
	if text.Len() == 0 {
		return nil, status, out.Bytes(), errors.New("gpgv wrote no output")
	}
	return text.Bytes(), status, out.Bytes(), nil
}

// signedByPinned is true when a VALIDSIG line of gpgv's status output names a pinned primary key.
// VALIDSIG <fpr> <date> <ts> <expire> <ver> <reserved> <algo> <hash> <class> <primary-fpr>: field 12 with
// the "[GNUPG:]" prefix is compared, since a subkey may sign (field 3 when there is no field 12).
func signedByPinned(status []byte, signers []string) bool {
	for _, line := range strings.Split(string(status), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[0] != "[GNUPG:]" || f[1] != "VALIDSIG" {
			continue
		}
		got := f[2]
		if len(f) >= 12 {
			got = f[11]
		}
		for _, s := range signers {
			if got == s {
				return true
			}
		}
	}
	return false
}

// releaseHash is the SHA256 the InRelease text lists for a path below the suite ("" when none).
func releaseHash(release, path string) string {
	in := false
	for _, line := range strings.Split(release, "\n") {
		if strings.HasPrefix(line, "SHA256:") {
			in = true
			continue
		}
		if line != "" && line[0] != ' ' {
			in = false
		}
		if f := strings.Fields(line); in && len(f) >= 3 && f[2] == path {
			return f[0]
		}
	}
	return ""
}

// firstValue is `sed -n 's/^KEY: *//p' | head -n1`.
func firstValue(release, key string) string {
	for _, line := range strings.Split(release, "\n") {
		if rest, ok := strings.CutPrefix(line, key+":"); ok {
			return strings.TrimLeft(rest, " ")
		}
	}
	return ""
}
