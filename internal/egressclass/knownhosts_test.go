// SPDX-License-Identifier: Apache-2.0

package egressclass_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/egressclass"
)

var _ = Describe("the known-host list", func() {
	It("loads, and each entry is an exact name with a kind and a source", func() {
		hosts := egressclass.DefaultKnownHosts()
		Expect(hosts).NotTo(BeEmpty())
		for _, h := range hosts {
			Expect(egressclass.CheckKnownHost(h.Host)).To(Succeed())
			Expect(h.Source).NotTo(BeEmpty(), h.Host)
			Expect(h.Kind).NotTo(BeEmpty(), h.Host)
		}
	})

	DescribeTable("refuses a host that may not be on the list",
		func(host string) {
			Expect(egressclass.CheckKnownHost(host)).NotTo(Succeed())
		},
		Entry("a wildcard", "*.pypi.org"),
		Entry("all hosts", "*"),
		Entry("a public suffix", "co.uk"),
		Entry("pages of anybody", "github.io"),
		Entry("pages of anybody on a cloud", "pages.dev"),
		Entry("buckets of anybody", "s3.amazonaws.com"),
		Entry("a whole cloud domain", "amazonaws.com"),
		Entry("a host under a cloud domain of many owners", "my-bucket.s3.us-east-1.amazonaws.com"),
		Entry("buckets of anybody under a path", "storage.googleapis.com"),
		Entry("blobs of anybody", "blob.core.windows.net"),
		Entry("an address", "10.0.0.1"),
		Entry("a private zone", "registry.corp.internal"),
		Entry("a name without a dot", "localhost"),
		Entry("an upper case name", "PyPI.org"),
		Entry("an empty name", ""),
	)

	It("lets a platform admin add to the list", func() {
		hosts, err := egressclass.KnownHosts([]string{"registry.example.com", "pypi.org"}, nil)
		Expect(err).NotTo(HaveOccurred())
		names := hostNames(hosts)
		Expect(names).To(ContainElements("registry.example.com", "pypi.org", "github.com"))
		Expect(names).To(HaveLen(len(egressclass.DefaultKnownHosts()) + 1))
		for _, h := range hosts {
			if h.Host == "registry.example.com" {
				Expect(h.Source).To(Equal(egressclass.SourcePlatformAdmin))
			}
			if h.Host == "pypi.org" {
				Expect(h.Source).NotTo(Equal(egressclass.SourcePlatformAdmin), "the entry of the repository stays")
			}
		}
	})

	It("lets a platform admin replace the list", func() {
		hosts, err := egressclass.KnownHosts([]string{"ignored.example.com"}, []string{"b.example.com", "a.example.com"})
		Expect(err).NotTo(HaveOccurred())
		Expect(hostNames(hosts)).To(Equal([]string{"a.example.com", "b.example.com"}))
	})

	It("refuses a host of a platform admin that breaks a rule", func() {
		_, err := egressclass.KnownHosts([]string{"*.example.com"}, nil)
		Expect(err).To(MatchError(ContainSubstring("wildcard")))
		_, err = egressclass.KnownHosts(nil, []string{"github.io"})
		Expect(err).To(MatchError(ContainSubstring("public suffix")))
	})
})

func hostNames(hs []egressclass.KnownHost) []string {
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		out = append(out, h.Host)
	}
	return out
}
