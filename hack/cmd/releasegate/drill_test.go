// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/zip"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// six is the checks array with every required drill check passing once.
const six = `{"name":"signin","verdict":"pass"},{"name":"provider-key","verdict":"pass"},{"name":"schedule","verdict":"pass"},` +
	`{"name":"workflow-dead-executor","verdict":"pass"},{"name":"archive","verdict":"pass"},{"name":"browser-signin","verdict":"pass"}`

const topo = `"topology":{"profile":"kind","browserSignin":true}`

// The expected texts were recorded from the jq program (drill_verdict) of the bash release gate, deleted in
// #1695, for the same file; each was checked against it.
var _ = Describe("drillVerdict", func() {
	DescribeTable("judges a drill-result.json like the jq program of the deleted bash form",
		func(file string, final bool, want string, green bool) {
			msg, ok := drillVerdict([]byte(file), "c1", final)
			Expect(msg).To(Equal(want))
			Expect(ok).To(Equal(green))
		},
		Entry("a green result", `{"commit":"c1",`+topo+`,"verdict":"pass","checks":[`+six+`]}`, false,
			"known gaps: none", true),
		Entry("known gaps print their issue with tostring (a number issue too)",
			`{"commit":"c1",`+topo+`,"verdict":"pass","checks":[`+six+`,{"name":"hold","verdict":"known-gap","issue":"#516"}],"knownGaps":[{"name":"hold","issue":516},{"issue":"#9"}]}`, false,
			"known gaps: 516 hold, #9 ", true),
		Entry("a final tag names each known gap, ? for one with no issue",
			`{"commit":"c1",`+topo+`,"verdict":"pass","checks":[`+six+`,{"name":"hold","verdict":"known-gap","issue":"#516"},{"name":"other","verdict":"known-gap"}]}`, true,
			"a final tag allows no known gap: #516 hold, ? other", false),
		Entry("a commit that is not a string is printed as JSON", `{"commit":42,`+topo+`,"verdict":"pass","checks":[`+six+`]}`, false,
			"it is for commit 42, not c1", false),
		Entry("no commit is none", `{`+topo+`,"verdict":"pass","checks":[`+six+`]}`, false,
			"it is for commit none, not c1", false),
		Entry("no topology is profile none", `{"commit":"c1","verdict":"pass","checks":[`+six+`]}`, false,
			"its profile is none, not kind", false),
		Entry("a topology that is not an object cannot be read", `{"commit":"c1","topology":"kind","verdict":"pass","checks":[`+six+`]}`, false,
			"unreadable drill-result.json", false),
		Entry("no verdict", `{"commit":"c1",`+topo+`,"checks":[`+six+`]}`, false,
			"its verdict is none", false),
		Entry("an empty checks array", `{"commit":"c1",`+topo+`,"verdict":"pass","checks":[]}`, false,
			"it has no check", false),
		Entry("checks null", `{"commit":"c1",`+topo+`,"verdict":"pass","checks":null}`, false,
			"it has no check", false),
		Entry("a check with no verdict", `{"commit":"c1",`+topo+`,"verdict":"pass","checks":[`+six+`,{"name":"x"}]}`, false,
			"a check is neither pass nor known-gap", false),
		Entry("a required check twice, both pass", `{"commit":"c1",`+topo+`,"verdict":"pass","checks":[`+six+`,{"name":"archive","verdict":"pass"}]}`, false,
			"required checks not passing exactly once: archive", false),
		Entry("browserSignin must be the boolean true", `{"commit":"c1","topology":{"profile":"kind","browserSignin":"true"},"verdict":"pass","checks":[`+six+`]}`, false,
			"its topology has no browserSignin", false),
		Entry("an array is no result object", `[1]`, false, "not a drill-result.json object", false),
		Entry("two results in one file", `{"commit":"c1"} {"commit":"c1"}`, false, "not exactly one result in the file", false),
		Entry("an empty file", ``, false, "not exactly one result in the file", false),
		Entry("a file that is not JSON", `{"commit":`, false, "unreadable drill-result.json", false),
	)

	// Deliberate difference (#1693): jq treats an object like an array in length and map, so the bash form
	// judges this file green ("known gaps: none"). The Go form reads only an array.
	It("cannot read a checks member that is an object, even one with every required check passing", func() {
		obj := `{"a":{"name":"signin","verdict":"pass"},"b":{"name":"provider-key","verdict":"pass"},"c":{"name":"schedule","verdict":"pass"},` +
			`"d":{"name":"workflow-dead-executor","verdict":"pass"},"e":{"name":"archive","verdict":"pass"},"f":{"name":"browser-signin","verdict":"pass"}}`
		msg, ok := drillVerdict([]byte(`{"commit":"c1",`+topo+`,"verdict":"pass","checks":`+obj+`}`), "c1", false)
		Expect(msg).To(Equal("unreadable drill-result.json"))
		Expect(ok).To(BeFalse())
	})
})

var _ = Describe("drillResultFromZip", func() {
	write := func(files map[string]string) string {
		p := filepath.Join(GinkgoT().TempDir(), "a.zip")
		f, err := os.Create(p)
		Expect(err).NotTo(HaveOccurred())
		zw := zip.NewWriter(f)
		for _, name := range []string{"drill.log", "drill/drill-result.json", "other/drill-result.json"} {
			if body, ok := files[name]; ok {
				w, err := zw.Create(name)
				Expect(err).NotTo(HaveOccurred())
				_, err = w.Write([]byte(body))
				Expect(err).NotTo(HaveOccurred())
			}
		}
		Expect(zw.Close()).To(Succeed())
		Expect(f.Close()).To(Succeed())
		return p
	}

	It("finds drill-result.json in a directory of the zip, as unzip's '*drill-result.json' does", func() {
		b, ok := drillResultFromZip(write(map[string]string{"drill.log": "log", "drill/drill-result.json": "{}"}))
		Expect(ok).To(BeTrue())
		Expect(string(b)).To(Equal("{}"))
	})

	It("joins every match, so two results in one artifact are not one result", func() {
		b, ok := drillResultFromZip(write(map[string]string{"drill/drill-result.json": "{\"a\":1}\n", "other/drill-result.json": "{\"b\":2}\n"}))
		Expect(ok).To(BeTrue())
		Expect(string(b)).To(Equal("{\"a\":1}\n{\"b\":2}\n"))
	})

	It("reports a zip with no drill-result.json, and a file that is no zip", func() {
		_, ok := drillResultFromZip(write(map[string]string{"drill.log": "log"}))
		Expect(ok).To(BeFalse())
		p := filepath.Join(GinkgoT().TempDir(), "x.zip")
		Expect(os.WriteFile(p, []byte("not a zip"), 0o600)).To(Succeed())
		_, ok = drillResultFromZip(p)
		Expect(ok).To(BeFalse())
	})
})
