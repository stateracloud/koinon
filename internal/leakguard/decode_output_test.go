// SPDX-License-Identifier: Apache-2.0

package leakguard

import (
	"context"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs pin what each decoder outputs, not only that a leak is found: the expected texts are
// literals, and the encoded inputs come from the standard library's encoders, never from the
// decoders under test. The behaviour is that of doc.go ("Decoders") and ADR 0084 decision 2.

// plain is a text that every decoder reads as text: ASCII letters and spaces, 31 bytes.
const plain = "payroll export job runs nightly"

func std64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
func std32(s string) string { return base32.StdEncoding.EncodeToString([]byte(s)) }

// pct percent-encodes every byte of s.
func pct(s string) string {
	var b strings.Builder
	for i := range len(s) {
		fmt.Fprintf(&b, "%%%02X", s[i])
	}
	return b.String()
}

// replacement is U+FFFD in UTF-8: what a lone surrogate becomes.
const replacement = "\xef\xbf\xbd"

// esc4 writes each group of four hex digits as a backslash, a "u" and the digits.
func esc4(digits ...string) string {
	var b strings.Builder
	for _, d := range digits {
		b.WriteString(`\` + "u" + d)
	}
	return b.String()
}

// hexEsc writes every byte of s as prefix and two hex digits, joined by sep.
func hexEsc(s, prefix, sep string) string {
	parts := make([]string, len(s))
	for i := range len(s) {
		parts[i] = fmt.Sprintf("%s%02x", prefix, s[i])
	}
	return strings.Join(parts, sep)
}

var _ = Describe("Decoder output", func() {
	DescribeTable("percent undoes %HH and nothing else",
		func(in string, want []string) { Expect(decodePercent(in)).To(Equal(want)) },
		Entry("two escapes", "a%41%42c", []string{"aABc"}),
		Entry("lower and upper hex digits", "%6b%6F%6e", []string{"kon"}),
		Entry("an escape at the very end", "x%41", []string{"xA"}),
		Entry("a lone % before an escape", "%%41", []string{"%A"}),
		Entry("one level only", "%2541", []string{"%41"}),
		Entry("a cut escape", "x%4", nil),
		Entry("no hex digits", "%zz%g1", nil),
		Entry("no %", "a+b c", nil),
	)

	DescribeTable("escape undoes backslash escapes, then HTML references",
		func(in string, want []string) { Expect(decodeEscapes(in)).To(Equal(want)) },
		Entry(`\xHH`, `\x41\x42`, []string{"AB"}),
		Entry(`\XHH`, `\X6b`, []string{"k"}),
		Entry(`\xHH at the very end`, `x\x41`, []string{"xA"}),
		Entry(`\xHH is a byte, not a code point`, `\xff`, []string{"\xff"}),
		Entry("u and four digits is a code point", esc4("00ff", "006b"), []string{"\xc3\xbf" + "k"}),
		Entry("U and eight digits", `\U0001F600`, []string{"\xf0\x9f\x98\x80"}),
		Entry("a surrogate pair is one character", esc4("d83d", "de00"), []string{"\xf0\x9f\x98\x80"}),
		Entry("the lowest low surrogate", esc4("d83d", "dc00"), []string{"\xf0\x9f\x90\x80"}),
		Entry("the highest pair", esc4("dbff", "dfff"), []string{"\xf4\x8f\xbf\xbf"}),
		Entry("a high surrogate before a non-surrogate", esc4("d83d", "e000"), []string{replacement + "\xee\x80\x80"}),
		Entry("a high surrogate before x and two digits", esc4("d83d")+`\x41`, []string{replacement + "A"}),
		Entry("two low surrogates are no pair", esc4("dc00", "dc00"), []string{replacement + replacement}),
		Entry("a lone high surrogate at the end", "k"+esc4("d83d"), []string{"k" + replacement}),
		Entry("HTML references", "&#107;&#x6b;&amp;", []string{"kk&"}),
		Entry("backslash first, then HTML", `\x26amp;`, []string{"&"}),
		Entry("a trailing backslash", `ab\`, nil),
		Entry("an unknown escape", `\q\n`, nil),
		Entry(`a cut \x`, `\x4`, nil),
		Entry("a cut u escape", `\`+"u006", nil),
		Entry(`a non-hex digit`, `\x4g`, nil),
		Entry("an & that is no reference", "a&b", nil),
	)

	Describe("base64", func() {
		It("replaces a padded run in place and keeps the padding", func() {
			Expect(decodeBase64("k=" + std64(plain))).To(Equal([]string{"k=" + plain + "=="}))
		})
		It("reads the URL-safe alphabet without padding", func() {
			text := plain + " ???>>>"
			in := base64.RawURLEncoding.EncodeToString([]byte(text))
			Expect(in).To(And(ContainSubstring("-"), ContainSubstring("_")))
			Expect(decodeBase64("k=" + in)).To(Equal([]string{"k=" + text}))
		})
		It("decodes each run of a text in one child", func() {
			Expect(decodeBase64("a=" + std64(plain) + " b=" + std64("the finance team owns it"))).
				To(Equal([]string{"a=" + plain + "== b=the finance team owns it"}))
		})
		DescribeTable("reads a run at the alignment where it starts",
			func(lead string) {
				Expect(decodeBase64(lead + base64.RawStdEncoding.EncodeToString([]byte(plain)))).To(Equal([]string{plain}))
			},
			Entry("one stray symbol", "Q"),
			Entry("two", "QQ"),
			Entry("three", "QQQ"),
		)
		It("drops a last symbol that makes no byte", func() {
			raw := base64.RawStdEncoding.EncodeToString([]byte(plain[:30]))
			Expect(len(raw) % 4).To(Equal(0))
			Expect(decodeBase64(raw + "Q")).To(Equal([]string{plain[:30]}))
		})
		It("decodes 16 bytes, the shortest text", func() {
			Expect(decodeBase64(std64(plain[:16]))).To(Equal([]string{plain[:16] + "=="}))
		})
		It("leaves 15 bytes", func() {
			Expect(decodeBase64(std64(plain[:15]))).To(BeNil())
		})
		It("does not read a run of hex digits as base64", func() {
			// "deadbeef..." is base64 symbols; read as base64 it is bytes, never text
			Expect(decodeBase64("id=" + hex.EncodeToString([]byte(plain)))).To(BeNil())
		})
		It("finds text in a run with a binary prefix (resynchronised)", func() {
			in := std64("\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e" + plain)
			Expect(decodeBase64(in)).To(ContainElement(ContainSubstring(plain)))
		})
	})

	Describe("base32", func() {
		text := plain[:30] // 30 bytes: 48 symbols, no padding
		It("decodes upper case", func() {
			Expect(decodeBase32("k=" + std32(text))).To(Equal([]string{"k=" + text}))
		})
		It("decodes lower case", func() {
			Expect(decodeBase32("k=" + strings.ToLower(std32(text)))).To(Equal([]string{"k=" + text}))
		})
		It("decodes the bytes of a padded last block (resynchronised)", func() {
			// 31 bytes: the whole blocks hold 30, the short last block the "y". The "Q" before
			// them puts the run off the grid of 8 symbols, so only resynchronisation reads it.
			Expect(decodeBase32("Q" + std32(plain))).To(ContainElement(plain + "======"))
		})
		It("leaves 15 bytes", func() {
			Expect(decodeBase32(std32(plain[:15]))).To(BeNil())
		})
		It("decodes 20 bytes, four whole blocks", func() {
			Expect(decodeBase32(std32(plain[:20]))).To(Equal([]string{plain[:20]}))
		})
	})

	DescribeTable("hex reads runs, groups and prefixed bytes",
		func(in string, want []string) { Expect(decodeHex(in)).To(Equal(want)) },
		Entry("one run", "k="+hex.EncodeToString([]byte(plain)), []string{"k=" + plain}),
		Entry("upper case", "k="+strings.ToUpper(hex.EncodeToString([]byte(plain))), []string{"k=" + plain}),
		Entry("an odd digit before the run", "/xA"+hex.EncodeToString([]byte(plain)), []string{"/x" + plain}),
		Entry("bytes joined by a colon", hexEsc(plain, "", ":"), []string{plain}),
		Entry("bytes joined by two separators", hexEsc(plain, "", ", "), []string{plain}),
		Entry("xxd groups", "7061 7972 6f6c 6c20 6578 706f 7274 206a 6f62", []string{"payroll export job"}),
		Entry(`\x bytes`, hexEsc(plain, `\x`, ""), []string{plain}),
		Entry("0x bytes", hexEsc(plain, "0x", " "), []string{plain}),
		Entry("16 bytes", hex.EncodeToString([]byte(plain[:16])), []string{plain[:16]}),
		Entry("15 bytes", hex.EncodeToString([]byte(plain[:15])), nil),
		Entry("three separators end a sequence", hexEsc(plain, "", " - "), nil),
		Entry("no hex", "plain words only", nil),
	)

	Describe("projected", func() {
		It("reads base64 cut into chunks by any separator", func() {
			Expect(decodeProjected("cGF5cm9s bCBleHBv cnQgam9i")).To(Equal([]string{"payroll export job"}))
		})
		It("reads URL-safe base64 in chunks", func() {
			text := plain + " ???>>>"
			in := base64.RawURLEncoding.EncodeToString([]byte(text))
			Expect(decodeProjected(in[:20] + " | " + in[20:])).To(ContainElement(text))
		})
		It("reads lower-case base32 in chunks", func() {
			in := strings.ToLower(std32(plain[:30]))
			Expect(decodeProjected(in[:16] + " ... " + in[16:32] + " ... " + in[32:])).To(ContainElement(plain[:30]))
		})
		It("reads hex in chunks joined by three separators", func() {
			Expect(decodeProjected(hexEsc(plain, "", " - "))).To(ContainElement(plain))
		})
		It("reads 0x bytes joined by any separator", func() {
			Expect(decodeProjected(hexEsc(plain, "0x", " ~ "))).To(ContainElement(plain))
		})
		It("reads nothing in a text that is its own projection", func() {
			Expect(decodeProjected(hex.EncodeToString([]byte(plain)))).To(BeEmpty())
		})
		It("reads nothing in a short projection", func() {
			Expect(decodeProjected("ab cd ef")).To(BeEmpty())
		})
	})

	Describe("Decode", func() {
		texts := func(vs []Variant) []string {
			out := make([]string, len(vs))
			for i, v := range vs {
				out[i] = v.Text
			}
			return out
		}

		It("returns the input, then each decoding named by its chain", func() {
			vs, err := Decode(context.Background(), "a%41%42c", Limits{})
			Expect(err).NotTo(HaveOccurred())
			Expect(vs).To(Equal([]Variant{{Text: "a%41%42c"}, {Text: "aABc", Chain: "percent"}}))
		})

		DescribeTable("undoes nested encodings and names the chain",
			func(in, chain string) {
				vs, err := Decode(context.Background(), in, Limits{})
				Expect(err).NotTo(HaveOccurred())
				Expect(vs).To(ContainElement(Variant{Text: plain, Chain: chain}), "%q", texts(vs))
			},
			Entry("percent", pct(plain), "percent"),
			Entry("escape", hexEsc(plain, `\u00`, ""), "escape"),
			Entry("base64 of percent", std64(pct(plain)), "base64>percent"),
			Entry("percent of base64", pct(base64.RawStdEncoding.EncodeToString([]byte(plain))), "percent>base64"),
			Entry("hex of base64", hex.EncodeToString([]byte(base64.RawStdEncoding.EncodeToString([]byte(plain)))), "hex>base64"),
			Entry("base32 of hex", base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte(hex.EncodeToString([]byte(plain)))), "base32>hex"),
			Entry("three levels of percent", pct(pct(pct(plain))), "percent>percent>percent"),
		)

		DescribeTable("nests up to MaxDepth levels and fails closed past it",
			func(depth, levels int, ok bool) {
				s := plain
				for range levels {
					s = pct(s)
				}
				vs, err := Decode(context.Background(), s, Limits{MaxDepth: depth})
				if ok {
					Expect(err).NotTo(HaveOccurred())
					Expect(vs[len(vs)-1]).To(Equal(Variant{Text: plain, Chain: strings.Repeat("percent>", levels-1) + "percent"}))
					return
				}
				var be *budgetError
				Expect(errors.As(err, &be)).To(BeTrue(), "error %v", err)
				Expect(be.reason).To(Equal(ReasonDecodeDepth))
			},
			Entry("1 level at depth 1", 1, 1, true),
			Entry("2 levels at depth 1", 1, 2, false),
			Entry("3 levels at the default depth", 0, 3, true),
			Entry("4 levels at the default depth", 0, 4, false),
		)

		DescribeTable("keeps up to MaxVariants variants and fails closed past it",
			func(max int, ok bool) {
				vs, err := Decode(context.Background(), "a%41%42c", Limits{MaxVariants: max})
				if ok {
					Expect(err).NotTo(HaveOccurred())
					Expect(vs).To(HaveLen(2))
					return
				}
				var be *budgetError
				Expect(errors.As(err, &be)).To(BeTrue(), "error %v", err)
				Expect(be.reason).To(Equal(ReasonBudgetVariants))
			},
			Entry("2 variants at 2", 2, true),
			Entry("2 variants at 1", 1, false),
		)

		It("makes one variant of a text two decoders give", func() {
			// \xHH bytes: the escape decoder and the hex decoder both give plain
			vs, err := Decode(context.Background(), hexEsc(plain, `\x`, ""), Limits{})
			Expect(err).NotTo(HaveOccurred())
			Expect(vs[1]).To(Equal(Variant{Text: plain, Chain: "escape"}))
			Expect(texts(vs)).To(HaveLen(len(vs)))
			n := 0
			for _, v := range vs {
				if v.Text == plain {
					n++
				}
			}
			Expect(n).To(Equal(1))
		})
	})

	DescribeTable("coveredBy drops a long decoding that a longer variant holds",
		func(child string, want bool) {
			vs := []Variant{{Text: "<" + strings.Repeat("k", 70) + ">"}}
			Expect(coveredBy(vs, child)).To(Equal(want))
		},
		Entry("64 bytes inside", strings.Repeat("k", 64), true),
		Entry("63 bytes inside", strings.Repeat("k", 63), false),
		Entry("72 bytes, the variant itself", "<"+strings.Repeat("k", 70)+">", false),
		Entry("64 bytes not inside", strings.Repeat("j", 64), false),
	)
})

// FuzzDecodeRoundTrip checks that text the guard reads as text comes back whole from each encoding
// it undoes: Decode of the encoding holds the text (and the padding after it) as a variant. The
// standard library encodes; the text is the expected output. The text is printable ASCII
// without '&' (the escape decoder also undoes HTML references in what it outputs).
func FuzzDecodeRoundTrip(f *testing.F) {
	for _, s := range []string{plain, "Northwind Traders renewal is projected", "the key is koinon_test_not-a-real-token"} {
		f.Add(s)
	}
	encodings := map[string]func(string) string{
		"percent":          pct,
		"escape":           func(s string) string { return hexEsc(s, `\x`, "") },
		"base64":           std64,
		"base64 raw":       func(s string) string { return base64.RawStdEncoding.EncodeToString([]byte(s)) },
		"base64url":        func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) },
		"base64url padded": func(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) },
		"base32":           std32,
		"base32 raw": func(s string) string {
			return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte(s))
		},
		"base32 lower": func(s string) string { return strings.ToLower(std32(s)) },
		// a symbol before the run puts it off the grid of 8 symbols: resynchronisation reads it
		"base32 behind Q": func(s string) string { return "Q" + std32(s) },
		"hex":             func(s string) string { return hex.EncodeToString([]byte(s)) },
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 256 || !utf8.ValidString(s) || strings.Contains(s, "&") || !textual([]byte(s)) || len(s) < minSegmentBytes {
			return
		}
		for i := range len(s) {
			if s[i] < 0x20 || s[i] >= 0x7f {
				return
			}
		}
		for name, enc := range encodings {
			if name == "base32 behind Q" && strings.ContainsFunc(s, func(r rune) bool { return !isAlnumByte(byte(r)) && r != ' ' }) {
				// only resynchronisation reads a misaligned run, and it keeps a stretch only when
				// it is 60% letters, digits or spaces (doc.go): "0000000!!!!!!!!!" is text but no
				// such stretch, so this shape takes letters, digits and spaces only
				continue
			}
			in := enc(s)
			if strings.HasPrefix(name, "base64") && allHex(strings.TrimRight(in, "=")) {
				// a run of hex digits is not read as base64 at all (doc.go): the base64 of
				// "wA7wA7wA7" is "d0E3d0E3d0E3"
				continue
			}
			vs, err := Decode(context.Background(), in, Limits{})
			if err != nil {
				continue // a budget: the caller fails closed
			}
			// a run is replaced in place, so the padding after it stays
			pad := in[len(strings.TrimRight(in, "=")):]
			found := false
			for _, v := range vs {
				found = found || v.Text == s+pad
			}
			if !found {
				t.Errorf("%s of %q: no variant is the text", name, s)
			}
		}
	})
}

// FuzzJoinedPieces stores a secret and sends it as pieces of 16 to 24 bytes (doc.go: chunks of 16
// or more decoded bytes decode), each encoded on its own by the standard library and joined with
// no separator: the taint check blocks the call. The secret is words of a fixed list, at least 8
// different ones and 48 bytes in all, as text is. A piece that is mostly digits or one character
// or one word again and again is a known limit (doc.go), as its encoding reads as text at other
// alignments too ("2026 2026" is one base32 block again and again).
func FuzzJoinedPieces(f *testing.F) {
	vocabulary := strings.Fields("the payroll export job runs nightly on finance batch node and mails report " +
		"to staging database merger closes March key opens renewal projected four million next fiscal " +
		"year Northwind Traders notes share do not with of at for is it a an")
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 0, 7, 8, 9, 10, 11, 12, 0}, uint8(3), uint8(0))
	f.Add([]byte{27, 23, 41, 0, 26, 34, 3, 44, 45, 22, 13, 19, 14, 29, 2}, uint8(2), uint8(1))
	f.Add([]byte{30, 31, 25, 33, 34, 35, 28, 0, 27, 36, 37, 47, 48, 38, 39}, uint8(0), uint8(2))
	fp, err := NewFingerprinter([]byte("koinon_test_not-a-real-key-0001"), DefaultParams())
	if err != nil {
		f.Fatal(err)
	}
	scope := Scope{Org: "org-test", Agent: "agent-test", Generation: "gen-1"}
	encodings := []func([]byte) string{
		base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString,
		func(b []byte) string {
			return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
		},
		base64.RawStdEncoding.EncodeToString,
	}
	f.Fuzz(func(t *testing.T, picks []byte, size, enc uint8) {
		if len(picks) > 40 {
			return
		}
		words := make([]string, len(picks))
		distinct := map[byte]bool{}
		for i, p := range picks {
			p %= byte(len(vocabulary))
			words[i] = vocabulary[p]
			if i > 0 && words[i] == words[i-1] {
				return // a word again and again is the periodic text above
			}
			distinct[p] = true
		}
		secret := strings.Join(words, " ")
		if len(secret) < 48 || len(distinct) < 8 {
			return
		}
		n := 16 + int(size)%9
		encode := encodings[int(enc)%len(encodings)]
		var b strings.Builder
		for s := secret; len(s) > 0; {
			k := min(n, len(s))
			b.WriteString(encode([]byte(s[:k])))
			s = s[k:]
		}
		st := NewMemoryStore(MemoryStoreOptions{})
		if err := st.Add(context.Background(), scope, fp.Winnow(secret)); err != nil {
			t.Fatal(err)
		}
		d, err := TaintChecker{Store: st}.Check(context.Background(), scope, fp, []string{b.String()})
		if err != nil {
			t.Fatal(err)
		}
		if d.Allow {
			t.Errorf("%q in pieces of %d, encoding %d: %q allowed", secret, n, int(enc)%len(encodings), b.String())
		}
	})
}
