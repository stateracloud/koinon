// SPDX-License-Identifier: Apache-2.0

package sinkcatalog_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
	"github.com/stateracloud/koinon/internal/sinkclass"
)

// minimal is a valid catalog of one entry; each spec below breaks one rule of it.
const minimal = `version: "2026-12-14.1"
servers:
  - id: demo
    title: Demo
    source: https://example.com/demo
    releases: [{version: "1.0.0", toolList: demo-1.0.0.json}]
    requires: {}
    upstream: {registry: npm, package: demo-mcp, command: demo-mcp, env: {DEMO_URL: "http://127.0.0.1:9"}}
    tools:
      - name: read_thing
        hashes: [` + "0000000000000000000000000000000000000000000000000000000000000001" + `]
        declaration: {sinkClass: none, derivation: fixed, addressArgs: [], resultUntrustedInput: false, resultPrivateData: true}
        tier: auto
`

var _ = Describe("the sink catalog (ADR 0092 amendment 2026-12-14, #1065)", func() {
	It("builds the catalog into the binary, and takes every reviewed hash from a recorded tool list", func() {
		c := sinkcatalog.Default()
		Expect(c.Servers).NotTo(BeEmpty())
		for _, s := range c.Servers {
			recorded := map[string][]string{}
			for _, r := range s.Releases {
				raw, err := sinkcatalog.ToolLists.ReadFile("toollists/" + r.ToolList)
				Expect(err).NotTo(HaveOccurred(), "%s %s", s.ID, r.ToolList)
				hashes, err := mcpservers.PinHashesOfToolList(raw)
				Expect(err).NotTo(HaveOccurred(), "%s %s", s.ID, r.ToolList)
				for name, h := range hashes {
					recorded[name] = append(recorded[name], h)
				}
			}
			for _, t := range s.Tools {
				for _, h := range t.Hashes {
					Expect(recorded[t.Name]).To(ContainElement(h), "%s/%s: a reviewed hash that no recorded list has", s.ID, t.Name)
				}
			}
		}
	})

	It("matches a tool only by a name the entry lists and a hash it reviewed", func() {
		e, ok := sinkcatalog.Default().Entry("prometheus-mcp-server")
		Expect(ok).To(BeTrue())
		q := e.Tools[0]
		_, ok = e.Match(q.Name, q.Hashes[0])
		Expect(ok).To(BeTrue())
		_, ok = e.Match(q.Name, strings.Repeat("0", 64))
		Expect(ok).To(BeFalse(), "a hash nobody reviewed")
		_, ok = e.Match("post_message", q.Hashes[0])
		Expect(ok).To(BeFalse(), "a name the entry does not list")
		_, ok = sinkcatalog.Default().Entry("no-such-entry")
		Expect(ok).To(BeFalse())
	})

	It("reads a valid entry and its declaration", func() {
		c, err := sinkcatalog.Parse([]byte(minimal))
		Expect(err).NotTo(HaveOccurred())
		t := c.Servers[0].Tools[0]
		Expect(t.Declaration.Class).To(Equal(sinkclass.None))
		Expect(*t.Declaration.ResultPrivateData).To(BeTrue())
		Expect(c.Servers[0].Allows("https://anything.example.com/mcp")).To(BeTrue(), "no required URL")
	})

	DescribeTable("refuses an entry that breaks a rule",
		func(from, to, want string) {
			bad := strings.Replace(minimal, from, to, 1)
			Expect(bad).NotTo(Equal(minimal))
			_, err := sinkcatalog.Parse([]byte(bad))
			Expect(err).To(MatchError(ContainSubstring(want)))
		},
		Entry("the auto tier on an external-high tool", "sinkClass: none", "sinkClass: external-high", "auto tier"),
		Entry("the auto tier on a code-host tool", "sinkClass: none, derivation: fixed, addressArgs: []", "sinkClass: none, derivation: code_host, addressArgs: [owner, repo]", "auto tier"),
		Entry("a tier the catalog may not set", "tier: auto", "tier: never", "ask or auto"),
		Entry("a result leg left to the server", ", resultUntrustedInput: false", "", "both result legs"),
		Entry("a hash that is not a pin hash", "0000000000000000000000000000000000000000000000000000000000000001", "abc", "64 lower-case hex"),
		Entry("a tool with no reviewed hash", "hashes: [0000000000000000000000000000000000000000000000000000000000000001]", "hashes: []", "reviewed hash"),
		Entry("an invalid declaration", "derivation: fixed", "derivation: guess", "derivation must be"),
		Entry("a field the format does not have", "tier: auto", "tier: auto\n        readOnlyHint: true", "readOnlyHint"),
		Entry("an entry with no recorded tool list", "releases: [{version: \"1.0.0\", toolList: demo-1.0.0.json}]", "releases: []", "recorded tool list"),
		Entry("a version that is not dated", `version: "2026-12-14.1"`, `version: "latest"`, "version"),
		Entry("no upstream recipe (#1929)", "    upstream: {registry: npm, package: demo-mcp, command: demo-mcp, env: {DEMO_URL: \"http://127.0.0.1:9\"}}\n", "", "registry"),
		Entry("an upstream registry the check cannot ask", "registry: npm", "registry: github", "npm or pypi"),
		Entry("an upstream package name with a version or an option in it", "package: demo-mcp", "package: \"demo-mcp@1.0.0 --yes\"", "npm package name"),
		Entry("an upstream command with a path in it", "command: demo-mcp", "command: ../bin/sh", "command name"),
		Entry("an upstream env name that is not a plain name", "DEMO_URL:", "\"LD_PRELOAD x\":", "env"),
		Entry("an upstream env that changes how the runner starts code", "DEMO_URL:", "NODE_OPTIONS:", "changes how the runner"),
		Entry("an upstream env name that starts with PYTHON", "DEMO_URL:", "PYTHONPATH:", "changes how the runner"),
		Entry("an upstream env name that starts with NODE", "DEMO_URL:", "NODEOPTIONS:", "changes how the runner"),
		Entry("an upstream env name that starts with PATH", "DEMO_URL:", "PATHEXT:", "changes how the runner"),
		Entry("an upstream env name that starts with UV", "DEMO_URL:", "UVCACHE:", "changes how the runner"),
	)

	It("applies an entry that requires a URL only to a server at that URL", func() {
		c, err := sinkcatalog.Parse([]byte(strings.Replace(minimal, "requires: {}", "requires: {urls: [\"https://mcp.example.com/readonly\"]}", 1)))
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Servers[0].Allows("https://mcp.example.com/readonly")).To(BeTrue())
		Expect(c.Servers[0].Allows("https://mcp.example.com/")).To(BeFalse())
	})
})
