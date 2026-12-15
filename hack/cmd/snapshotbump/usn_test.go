// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The seam is the --usn-dir directory: a checkout of canonical/ubuntu-security-notices, here the fixture
// of three small OSV records (hack/testdata/ubuntu-snapshot/usn) or a directory made in the spec.
var _ = Describe("the USN lookup", func() {
	const fixture = "../../testdata/ubuntu-snapshot/usn"

	idsOf := func(rows []usnRow, binary string) []string {
		var ids []string
		for _, r := range rows {
			if r.binary == binary {
				ids = append(ids, r.id)
			}
		}
		return ids
	}

	It("reads the Ubuntu:24.04:LTS records of the named binaries, with CVEs and the Ubuntu priority", func() {
		rows, state := usnLookup(fixture, []string{"git", "ca-certificates"})
		Expect(state).To(Equal("ok"))
		Expect(idsOf(rows, "git")).To(ContainElement("USN-9002-1"))
		Expect(idsOf(rows, "ca-certificates")).To(ContainElement("USN-9001-1"))
		for _, r := range rows {
			if r.id == "USN-9002-1" && r.binary == "git" {
				Expect(r.version).To(Equal("1:2.43.0-1ubuntu7.5"))
				Expect(r.cves).To(Equal("CVE-2099-0001"))
				Expect(r.priority).To(Equal("high"), "the CVSS entry is not an Ubuntu priority")
				Expect(r.published).To(Equal("2026-11-02T10:00:00Z"))
			}
		}
		Expect(idsOf(rows, "git-man")).To(BeEmpty(), "a binary that was not asked for")
	})

	It("takes the directory itself or the checkout above osv/usn", func() {
		a, sa := usnLookup(fixture, []string{"git"})
		b, sb := usnLookup(filepath.Join(fixture, "osv", "usn"), []string{"git"})
		Expect([]string{sa, sb}).To(Equal([]string{"ok", "ok"}))
		Expect(a).NotTo(BeEmpty())
		Expect(a).To(Equal(b))
	})

	It("says skipped when no directory is given", func() {
		_, state := usnLookup("", []string{"git"})
		Expect(state).To(Equal("skipped: no --usn-dir given"))
	})

	It("says FAILED, never none, when the lookup cannot run", func() {
		dir := GinkgoT().TempDir()
		_, state := usnLookup(filepath.Join(dir, "nowhere"), []string{"git"})
		Expect(state).To(Equal("FAILED: " + filepath.Join(dir, "nowhere") + " has no osv/usn directory"))

		Expect(os.MkdirAll(filepath.Join(dir, "empty", "osv", "usn"), 0o755)).To(Succeed())
		_, state = usnLookup(filepath.Join(dir, "empty"), []string{"git"})
		Expect(state).To(HavePrefix("FAILED: no USN-*.json under "))

		Expect(os.MkdirAll(filepath.Join(dir, "bad", "osv", "usn"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "bad", "osv", "usn", "USN-1-1.json"), []byte("{not json"), 0o600)).To(Succeed())
		_, state = usnLookup(filepath.Join(dir, "bad"), []string{"git"})
		Expect(state).To(HavePrefix("FAILED: jq over "))
	})
})
