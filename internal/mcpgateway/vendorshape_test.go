// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// fakeVendorKey has the shape of a GitHub personal access token: the vendor prefix and 36 characters. It is
// built at run time from two letters, so it is obviously fake and has low entropy (AGENTS.md), and the source
// holds no key-shaped literal.
var fakeVendorKey = "ghp_" + strings.Repeat("ab", 18)

// fakeHighEntropy is a high-entropy string of no vendor's shape (32 distinct characters): a generic token, a
// hash or an ID. The vendor shape check does not touch it.
const fakeHighEntropy = "Kq7ZvLm2XpR9wTy4NbCj8dFhGs3AeUx5"

// ADR 0091, amendment 2026-12-13: koinon-gateway masks a vendor credential shape of the pinned gitleaks set in
// every tool result, whether or not the gateway recorded a value.
var _ = Describe("CredentialScrub masks vendor credential shapes in a tool result", func() {
	var sc *mcpgateway.CredentialScrub
	BeforeEach(func() { sc = mcpgateway.NewCredentialScrub() })

	It("masks the shape in every field of a tool result, with no value recorded", func() {
		res := sc.Result("acme", &mcp.CallToolResult{
			Meta: mcp.Meta{"echo": fakeVendorKey},
			Content: []mcp.Content{
				&mcp.TextContent{Text: "token " + fakeVendorKey + " found"},
				&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "x:y", Blob: []byte("GH_TOKEN=" + fakeVendorKey + "\n")}},
			},
			StructuredContent: map[string]any{"token": fakeVendorKey},
		})
		raw, err := json.Marshal(res)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(raw)).NotTo(ContainSubstring(fakeVendorKey))
		Expect(res.IsError).To(BeFalse())
		Expect(res.Content[0].(*mcp.TextContent).Text).To(Equal("token [redacted:api-key] found"))
		Expect(res.Content[1].(*mcp.EmbeddedResource).Resource.Blob).To(Equal([]byte("GH_TOKEN=[redacted:api-key]\n")))
		Expect(res.StructuredContent).To(HaveKeyWithValue("token", "[redacted:api-key]"))
		Expect(res.Meta).To(HaveKeyWithValue("echo", "[redacted:api-key]"))
	})

	// Keys of three vendors in JSON text.
	keys := []struct{ name, key string }{
		{"npm", "npm_" + strings.Repeat("a", 36)},
		{"digitalocean", "dop_v1_" + strings.Repeat("ab", 32)},
		{"gcp", "AIza" + strings.Repeat("ab", 17) + "a"},
	}
	var keysWithAnEnd []TableEntry
	for _, k := range keys {
		keysWithAnEnd = append(keysWithAnEnd, Entry(k.name, k.key))
	}
	DescribeTable("masks a key inside JSON text in a text block",
		func(key string) {
			res := sc.Result("acme", &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"token":"` + key + `"}`}}})
			Expect(res.IsError).To(BeFalse())
			Expect(res.Content[0].(*mcp.TextContent).Text).To(Equal(`{"token":"[redacted:api-key]"}`))
		},
		keysWithAnEnd,
	)
	DescribeTable("masks a key inside JSON text in structured content",
		func(key string) {
			doc := `{"token":"` + key + `"}`
			res := sc.Result("acme", &mcp.CallToolResult{StructuredContent: map[string]any{"body": doc, "list": []any{"x", doc}}})
			Expect(res.IsError).To(BeFalse())
			Expect(res.StructuredContent).To(HaveKeyWithValue("body", `{"token":"[redacted:api-key]"}`))
			Expect(res.StructuredContent).To(HaveKeyWithValue("list", []any{"x", `{"token":"[redacted:api-key]"}`}))
		},
		keysWithAnEnd,
	)

	// The same keys in JSON text with escape sequences.
	var keysInEscapedJSON []TableEntry
	for _, k := range keys {
		key := k.key
		keysInEscapedJSON = append(keysInEscapedJSON,
			Entry(k.name+" after a line end in JSON text", `{"log":"line1\n`+key+`"}`, `{"log":"line1\n[redacted:api-key]"}`),
			Entry(k.name+" in JSON text in a string", `{"out":"{\"token\":\"`+key+`\"}"}`, `{"out":"{\"token\":\"[redacted:api-key]\"}"}`),
		)
	}
	DescribeTable("masks a key in JSON text with escape sequences in a text block, a resource and structured content",
		func(in, want string) {
			res := sc.Result("acme", &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: in},
					&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "x:y", Text: in}},
				},
				StructuredContent: map[string]any{"body": in},
			})
			Expect(res.IsError).To(BeFalse())
			Expect(res.Content[0].(*mcp.TextContent).Text).To(Equal(want))
			Expect(res.Content[1].(*mcp.EmbeddedResource).Resource.Text).To(Equal(want))
			Expect(res.StructuredContent).To(HaveKeyWithValue("body", want))
		},
		keysInEscapedJSON,
	)

	It("leaves the base64 of an image as it is, where a key shape can occur by chance", func() {
		// The base64 text of these bytes ends in "+AIza" and 35 characters: a gcp key shape before the closing
		// quote of the JSON string. The mask reads the image's bytes, not their base64.
		data, err := base64.StdEncoding.DecodeString("AAAA+AIza" + strings.Repeat("b", 35))
		Expect(err).NotTo(HaveOccurred())
		in := &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{MIMEType: "image/png", Data: data}}}
		res := sc.Result("acme", in)
		Expect(res.IsError).To(BeFalse())
		Expect(res.Content[0].(*mcp.ImageContent).Data).To(Equal(data))
	})

	It("fails closed on a result the mask cannot finish within its work budget", func() {
		// Vendor prefixes and nothing else: each try reads up to the longest match of its rule.
		res := sc.Result("acme", &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("glpat-", 1<<16)}}})
		Expect(res.IsError).To(BeTrue())
		Expect(res.Content).To(HaveLen(1))
		Expect(res.Content[0].(*mcp.TextContent).Text).To(ContainSubstring("koinon-gateway removed a credential"))
	})

	It("rewrites a result once: a second scrub of the masked result changes nothing", func() {
		once := sc.Result("acme", &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: fakeVendorKey}}})
		Expect(sc.Result("acme", once)).To(BeIdenticalTo(once))
	})

	It("leaves a generic high-entropy string and a result with no shape as they are", func() {
		in := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "id " + fakeHighEntropy + " sha 3fa9c07e5d1b82463fa9c07e5d1b8246"}}}
		Expect(sc.Result("acme", in)).To(BeIdenticalTo(in))
	})

	It("masks the shape and a recorded value in one pass", func() {
		sc.AddFor("acme", fakeToken)
		res := sc.Result("acme", &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: fakeToken + " " + fakeVendorKey}}})
		Expect(res.Content[0].(*mcp.TextContent).Text).To(Equal("[redacted:secret] [redacted:api-key]"))
	})

	// A recorded value that holds a vendor key is masked whole, as the gateway recorded it.
	Describe("a recorded value that holds a vendor key", func() {
		recorded := fakeVendorKey + ":" + fakeToken
		BeforeEach(func() { sc.AddFor("acme", recorded) })
		expectNoPart := func(s string) {
			GinkgoHelper()
			Expect(s).NotTo(ContainSubstring(fakeToken))
			Expect(s).NotTo(ContainSubstring("ghp_"))
			Expect(s).To(Equal("cred [redacted:secret] end"))
		}

		It("is masked whole in a text block", func() {
			res := sc.Result("acme", &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "cred " + recorded + " end"}}})
			Expect(res.IsError).To(BeFalse())
			expectNoPart(res.Content[0].(*mcp.TextContent).Text)
		})

		It("is masked whole in the text of an embedded resource", func() {
			res := sc.Result("acme", &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "x:y", Text: "cred " + recorded + " end"}},
			}})
			Expect(res.IsError).To(BeFalse())
			expectNoPart(res.Content[0].(*mcp.EmbeddedResource).Resource.Text)
		})
	})
})

// BenchmarkResultVendorShapes is the cost a tool result pays for the vendor shape mask, with no value recorded: a
// text result of 1 MiB and of 4 MiB (DefaultMaxResponseBytes, the most one upstream reply carries), with no key,
// with a key every 4 KiB, and the keyed text as structured content, which the mask reads in its decoded JSON form.
func BenchmarkResultVendorShapes(b *testing.B) {
	sc := mcpgateway.NewCredentialScrub()
	line := "The build of checkout-web passed in 41 s; see docs/release.md and commit 3fa9c07e5d1b8246. "
	for _, size := range []int{1 << 20, mcpgateway.DefaultMaxResponseBytes} {
		clean := strings.Repeat(line, size/len(line))
		keyed := strings.Repeat(strings.Repeat("y", 4000)+" "+fakeVendorKey+"\n", size/4042)
		for _, c := range []struct {
			name string
			res  func() *mcp.CallToolResult
		}{
			{"clean", func() *mcp.CallToolResult {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: clean}}}
			}},
			{"keys", func() *mcp.CallToolResult {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: keyed}}}
			}},
			{"structured", func() *mcp.CallToolResult {
				return &mcp.CallToolResult{StructuredContent: map[string]any{"body": keyed}}
			}},
		} {
			b.Run(fmt.Sprintf("%dMiB/%s", size>>20, c.name), func(b *testing.B) {
				b.SetBytes(int64(size))
				b.ReportAllocs()
				for b.Loop() {
					sc.Result("acme", c.res())
				}
			})
		}
	}
}
