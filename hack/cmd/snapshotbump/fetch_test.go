// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// roundTrip is the seam of the network for the HTTP fetcher: it answers from a list and never dials.
type roundTrip struct {
	answers []any // an int is a status code, an error is a transport error; the last one repeats
	urls    []string
}

func (r *roundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	r.urls = append(r.urls, req.URL.String())
	a := r.answers[min(len(r.urls), len(r.answers))-1]
	if err, ok := a.(error); ok {
		return nil, err
	}
	return &http.Response{StatusCode: a.(int), Status: "status", Body: io.NopCloser(strings.NewReader("body")), Request: req}, nil
}

var _ = Describe("the HTTP fetcher", func() {
	var (
		rt     *roundTrip
		sleeps []time.Duration
		f      *httpFetcher
	)
	BeforeEach(func() {
		rt, sleeps = &roundTrip{}, nil
		f = &httpFetcher{
			base: "https://snapshot.example/ubuntu", client: &http.Client{Transport: rt},
			sleep: func(_ context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil },
		}
	})

	It("reads <base>/<snapshot>/<path>", func() {
		rt.answers = []any{200}
		data, err := f.fetch(context.Background(), "20261108T000000Z", "dists/noble/InRelease")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal("body"))
		Expect(rt.urls).To(Equal([]string{"https://snapshot.example/ubuntu/20261108T000000Z/dists/noble/InRelease"}))
	})

	It("retries a 503 and a transport error 3 times, 2 seconds apart, as curl --retry 3 --retry-delay 2 does", func() {
		rt.answers = []any{503, errors.New("connection reset"), 502, 200}
		data, err := f.fetch(context.Background(), "s", "p")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal("body"))
		Expect(rt.urls).To(HaveLen(4))
		Expect(sleeps).To(Equal([]time.Duration{2 * time.Second, 2 * time.Second, 2 * time.Second}))
	})

	It("gives up after the third retry", func() {
		rt.answers = []any{503}
		_, err := f.fetch(context.Background(), "s", "p")
		Expect(err).To(HaveOccurred())
		Expect(rt.urls).To(HaveLen(4))
	})

	It("does not retry a 404: curl --fail treats it as final", func() {
		rt.answers = []any{404}
		_, err := f.fetch(context.Background(), "s", "p")
		Expect(err).To(HaveOccurred())
		Expect(rt.urls).To(HaveLen(1))
		Expect(sleeps).To(BeEmpty())
	})

	It("stops at once when the run is stopped", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		f.sleep = sleepCtx
		rt.answers = []any{errors.New("x")}
		_, err := f.fetch(ctx, "s", "p")
		Expect(err).To(HaveOccurred())
		Expect(rt.urls).To(HaveLen(1))
	})
})

var _ = Describe("what is read from a verified InRelease", func() {
	const release = `Origin: Ubuntu
Suite: noble-security
Codename: noble
SHA256:
 aaaa 100 main/binary-amd64/Packages.xz
 bbbb 200 main/binary-amd64/Packages.gz
Date: x
 cccc 300 main/binary-arm64/Packages.xz
`
	It("reads the hash of a path inside the SHA256 block only", func() {
		Expect(releaseHash(release, "main/binary-amd64/Packages.xz")).To(Equal("aaaa"))
		Expect(releaseHash(release, "main/binary-amd64/Packages.gz")).To(Equal("bbbb"))
		Expect(releaseHash(release, "main/binary-amd64/Packages")).To(BeEmpty())
		Expect(releaseHash(release, "main/binary-arm64/Packages.xz")).To(BeEmpty(), "a line after the end of the block is not in the block")
	})

	It("reads the first Suite and Codename, without the blank after the colon", func() {
		Expect(firstValue(release, "Suite")).To(Equal("noble-security"))
		Expect(firstValue(release, "Codename")).To(Equal("noble"))
		Expect(firstValue(release, "Missing")).To(BeEmpty())
	})

	const fpr = "790BC7277767219C42C86F933B4FE6ACC0B21F32"
	validsig := func(signing, primary string) []byte {
		return []byte("[GNUPG:] NEWSIG\n[GNUPG:] VALIDSIG " + signing + " 2026-11-11 1 0 4 0 22 10 00 " + primary + "\n")
	}

	It("accepts a signature whose primary key is pinned, also when a subkey signed, and refuses any other", func() {
		Expect(signedByPinned(validsig("AAAA", fpr), []string{fpr})).To(BeTrue())
		Expect(signedByPinned(validsig(fpr, "BBBB"), []string{fpr})).To(BeFalse(), "a pinned fingerprint on the signing subkey does not help")
		Expect(signedByPinned([]byte("[GNUPG:] GOODSIG x\n"), []string{fpr})).To(BeFalse())
	})
})
