// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
)

func TestSinkcatalogTool(t *testing.T) {
	if mode := os.Getenv(fakeServerEnv); mode != "" {
		fakeServer(mode)
		os.Exit(0)
	}
	RegisterFailHandler(Fail)
	RunSpecs(t, "sinkcatalog")
}

var _ = Describe("the sink catalog hash tool (#1065)", func() {
	It("reports a reviewed hash that no recorded list has", func() {
		c := sinkcatalog.Default()
		c.Servers = append([]sinkcatalog.Server{}, c.Servers...)
		s := c.Servers[0]
		s.Tools = append([]sinkcatalog.Tool{}, s.Tools...)
		s.Tools[0].Hashes = []string{strings.Repeat("0", 64)}
		c.Servers[0] = s
		Expect(Check(c, readEmbedded)).To(MatchError(ContainSubstring("comes from no recorded list")))
	})

	It("tells an upstream change of a catalogued tool from a new tool the entry does not list", func() {
		e, ok := sinkcatalog.Default().Entry("mcp-searxng")
		Expect(ok).To(BeTrue())
		raw, err := readEmbedded("mcp-searxng-2.9.0.json")
		Expect(err).NotTo(HaveOccurred())
		hashes, err := mcpservers.PinHashesOfToolList(raw)
		Expect(err).NotTo(HaveOccurred())

		var out bytes.Buffer
		Expect(Diff(e, hashes, &out)).To(BeFalse(), "the recorded release: nothing to review")
		Expect(out.String()).To(ContainSubstring("unlisted  searxng_instance_info"))

		hashes["web_url_read"] = strings.Repeat("1", 64)
		out.Reset()
		Expect(Diff(e, hashes, &out)).To(BeTrue())
		Expect(out.String()).To(ContainSubstring("changed   web_url_read"))
	})

	It("prints the pin hash of each tool of a recorded list", func() {
		var stdout, stderr bytes.Buffer
		Expect(run([]string{"hash", "../../../internal/sinkcatalog/toollists/prometheus-mcp-server-1.6.2.json"}, &stdout, &stderr)).To(Equal(0), stderr.String())
		e, _ := sinkcatalog.Default().Entry("prometheus-mcp-server")
		for _, t := range e.Tools {
			Expect(stdout.String()).To(ContainSubstring(t.Name + " " + t.Hashes[0]))
		}
	})
})
