// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os/exec"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// The fake tree of run_test.go serves Packages.gz only. These specs serve Packages.xz, which Ubuntu lists first and
// which execDecompress reads with the real `xz -dc` (the standard library has no reader). They skip without xz unless
// KOINON_REQUIRE lists it (CI has it).
var _ = Describe("a Packages.xz index (real xz)", func() {
	BeforeEach(func() { testenv.Require(testenv.Binary("xz")) })

	// toXZ replaces every Packages.gz of the fake tree with a Packages.xz of the same text and lists it in the
	// InRelease. With keepGarbageGz the InRelease keeps a Packages.gz line too, for bytes that are not gzip but whose
	// hash is right: a run that read the .gz first would fail to decompress it.
	toXZ := func(h *harness, keepGarbageGz bool) {
		var keys []string
		for key := range h.repo.files {
			if strings.HasSuffix(key, "/Packages.gz") {
				keys = append(keys, key)
			}
		}
		for _, key := range keys {
			data := h.repo.files[key]
			zr, err := gzip.NewReader(bytes.NewReader(data))
			Expect(err).NotTo(HaveOccurred())
			text, err := io.ReadAll(zr)
			Expect(err).NotTo(HaveOccurred())
			c := exec.Command("xz", "-c")
			c.Stdin = bytes.NewReader(text)
			xzData, err := c.Output()
			Expect(err).NotTo(HaveOccurred())

			base := strings.TrimSuffix(key, ".gz")
			delete(h.repo.files, key)
			h.repo.files[base+".xz"] = xzData
			garbage := []byte("not gzip")
			if keepGarbageGz {
				h.repo.files[key] = garbage
			}
			dir := key[:strings.Index(key, "/dists/")+len("/dists/")]
			suite := strings.SplitN(key[len(dir):], "/", 2)[0]
			rel := strings.TrimPrefix(base, dir+suite+"/")
			irKey := dir + suite + "/InRelease"
			var out []string
			for _, l := range strings.Split(string(h.repo.files[irKey]), "\n") {
				if strings.HasSuffix(l, " "+rel+".gz") {
					out = append(out, fmt.Sprintf(" %s %d %s.xz", sum(xzData), len(xzData), rel))
					if keepGarbageGz {
						out = append(out, fmt.Sprintf(" %s %d %s.gz", sum(garbage), len(garbage), rel))
					}
					continue
				}
				out = append(out, l)
			}
			h.repo.files[irKey] = []byte(strings.Join(out, "\n"))
		}
	}

	baseline := func() (int, string) {
		h := newHarness()
		rc := h.runNoGPG("--check")
		return rc, h.out.String()
	}

	It("is read through xz, with the same result as the same indexes served as gzip", func() {
		wantRC, wantOut := baseline()
		h := newHarness()
		toXZ(h, false)
		Expect(h.runNoGPG("--check")).To(Equal(wantRC))
		Expect(h.out.String()).To(Equal(wantOut))
		Expect(strings.Join(h.repo.fetched, "\n")).To(ContainSubstring("/Packages.xz"))
		Expect(strings.Join(h.repo.fetched, "\n")).NotTo(ContainSubstring("/Packages.gz"))
	})

	It("is read before the .gz of the same index, which is never fetched", func() {
		wantRC, wantOut := baseline()
		h := newHarness()
		toXZ(h, true)
		Expect(h.runNoGPG("--check")).To(Equal(wantRC))
		Expect(h.out.String()).To(Equal(wantOut))
		Expect(strings.Join(h.repo.fetched, "\n")).NotTo(ContainSubstring("/Packages.gz"))
	})

	It("fails, and names the index, when the .xz is not valid xz but has the listed hash", func() {
		h := newHarness()
		toXZ(h, false)
		key := newSnap + "/dists/noble-security/main/binary-amd64/Packages.xz"
		bad := []byte("not xz data")
		h.repo.files[key] = bad
		ir := newSnap + "/dists/noble-security/InRelease"
		var out []string
		for _, l := range strings.Split(string(h.repo.files[ir]), "\n") {
			if strings.HasSuffix(l, " main/binary-amd64/Packages.xz") {
				l = fmt.Sprintf(" %s %d main/binary-amd64/Packages.xz", sum(bad), len(bad))
			}
			out = append(out, l)
		}
		h.repo.files[ir] = []byte(strings.Join(out, "\n"))
		Expect(h.runNoGPG("--check")).To(Equal(1))
		Expect(h.out.String()).To(ContainSubstring("xz -dc"))
	})
})
